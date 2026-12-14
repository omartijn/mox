// Package webpush encrypts messages for Web Push, RFC 8291.
//
// An application server (e.g. mox for JMAP push subscriptions) encrypts a push
// message with keys from the user agent (the receiving app), and sends it to the
// URL of the push service with an HTTP POST, as described in RFC 8030.
package webpush

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
)

// MaxPlaintext is the maximum size of a message that can be encrypted. Push
// services don't have to accept larger payloads. ../rfc/8291:369
const MaxPlaintext = 3993

// Record size in the content coding header. With a single record, it only needs
// to be larger than the encrypted message, we use the size push services must
// support. ../rfc/8291:354
const recordSize = 4096

var (
	ErrTooLarge = errors.New("message too large")
	ErrBadKey   = errors.New("bad key")
)

// Encrypt encrypts plaintext for a user agent with ECDH P-256 public key
// uaPublic (65 bytes, uncompressed point form) and authentication secret
// authSecret (16 bytes). The result is the request body for a push message with
// "Content-Encoding: aes128gcm". A new key pair and salt are generated for each
// message.
func Encrypt(plaintext, uaPublic, authSecret []byte) ([]byte, error) {
	asPrivate, err := ecdh.P256().GenerateKey(rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating key: %v", err)
	}
	salt := make([]byte, 16)
	if _, err := io.ReadFull(rand.Reader, salt); err != nil {
		return nil, fmt.Errorf("generating salt: %v", err)
	}
	return encrypt(plaintext, uaPublic, authSecret, asPrivate, salt)
}

func encrypt(plaintext, uaPublicBuf, authSecret []byte, asPrivate *ecdh.PrivateKey, salt []byte) ([]byte, error) {
	if len(plaintext) > MaxPlaintext {
		return nil, fmt.Errorf("%w: %d bytes, max %d", ErrTooLarge, len(plaintext), MaxPlaintext)
	}
	if len(authSecret) != 16 {
		return nil, fmt.Errorf("%w: authentication secret must be 16 bytes, got %d", ErrBadKey, len(authSecret))
	}
	uaPublic, err := ecdh.P256().NewPublicKey(uaPublicBuf)
	if err != nil {
		return nil, fmt.Errorf("%w: parsing user agent public key: %v", ErrBadKey, err)
	}
	ecdhSecret, err := asPrivate.ECDH(uaPublic)
	if err != nil {
		return nil, fmt.Errorf("%w: ecdh: %v", ErrBadKey, err)
	}
	asPublicBuf := asPrivate.PublicKey().Bytes()

	// Combine shared and authentication secret. ../rfc/8291:263
	keyInfo := append([]byte("WebPush: info\x00"), uaPublicBuf...)
	keyInfo = append(keyInfo, asPublicBuf...)
	ikm, err := hkdf.Key(sha256.New, ecdhSecret, authSecret, string(keyInfo), 32)
	if err != nil {
		return nil, fmt.Errorf("hkdf for ikm: %v", err)
	}

	// Content encryption key and nonce, from RFC 8188. ../rfc/8291:298
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	if err != nil {
		return nil, fmt.Errorf("hkdf for cek: %v", err)
	}
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	if err != nil {
		return nil, fmt.Errorf("hkdf for nonce: %v", err)
	}

	block, err := aes.NewCipher(cek)
	if err != nil {
		return nil, fmt.Errorf("aes: %v", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("gcm: %v", err)
	}

	// Header: salt, record size, key id length, key id (our public key).
	// ../rfc/8291:361
	buf := make([]byte, 0, 16+4+1+len(asPublicBuf)+len(plaintext)+1+gcm.Overhead())
	buf = append(buf, salt...)
	buf = binary.BigEndian.AppendUint32(buf, recordSize)
	buf = append(buf, byte(len(asPublicBuf)))
	buf = append(buf, asPublicBuf...)

	// Single record, with padding delimiter for the last record. ../rfc/8291:350
	record := append(append([]byte{}, plaintext...), 2)
	buf = gcm.Seal(buf, nonce, record, nil)
	return buf, nil
}
