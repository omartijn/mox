package webpush

import (
	"bytes"
	"crypto/ecdh"
	"encoding/base64"
	"errors"
	"strings"
	"testing"
)

func b64(t *testing.T, s string) []byte {
	t.Helper()
	s = strings.Join(strings.Fields(s), "")
	buf, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		t.Fatalf("decoding base64 %q: %v", s, err)
	}
	return buf
}

// Example from RFC 8291, with intermediate values in appendix A.
// ../rfc/8291:399 ../rfc/8291:623
func TestEncrypt(t *testing.T) {
	plaintext := b64(t, "V2hlbiBJIGdyb3cgdXAsIEkgd2FudCB0byBiZSBhIHdhdGVybWVsb24")
	asPrivate, err := ecdh.P256().NewPrivateKey(b64(t, "yfWPiYE-n46HLnH0KqZOF1fJJU3MYrct3AELtAQ-oRw"))
	if err != nil {
		t.Fatalf("private key: %v", err)
	}
	if !bytes.Equal(asPrivate.PublicKey().Bytes(), b64(t, "BP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27mlmlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A8")) {
		t.Fatalf("public key mismatch")
	}
	uaPublic := b64(t, "BCVxsr7N_eNgVRqvHtD0zTZsEc6-VV-JvLexhqUzORcx aOzi6-AYWXvTBHm4bjyPjs7Vd8pZGH6SRpkNtoIAiw4")
	salt := b64(t, "DGv6ra1nlYgDCS1FRnbzlw")
	auth := b64(t, "BTBZMqHH6r4Tts7J_aSIgg")

	result, err := encrypt(plaintext, uaPublic, auth, asPrivate, salt)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	// The complete request body. ../rfc/8291:410
	exp := b64(t, `DGv6ra1nlYgDCS1FRnbzlwAAEABBBP4z9KsN6nGRTbVYI_c7VJSPQTBtkgcy27ml
	mlMoZIIgDll6e3vCYLocInmYWAmS6TlzAC8wEqKK6PBru3jl7A_yl95bQpu6cVPT
	pK4Mqgkf1CXztLVBSt2Ks3oZwbuwXPXLWyouBWLVWGNWQexSgSxsj_Qulcy4a-fN`)
	// The example request has "Content-Length: 145", but header (86), plaintext
	// (41), padding delimiter (1) and tag (16) are 144 bytes, as is the body.
	if len(exp) != 144 {
		t.Fatalf("expected 144 bytes, got %d", len(exp))
	}
	if !bytes.Equal(result, exp) {
		t.Fatalf("got %x\nexpected %x", result, exp)
	}

	// Random key and salt, so different output each time.
	r1, err := Encrypt(plaintext, uaPublic, auth)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	r2, err := Encrypt(plaintext, uaPublic, auth)
	if err != nil {
		t.Fatalf("encrypt: %v", err)
	}
	if len(r1) != len(exp) || bytes.Equal(r1, r2) {
		t.Fatalf("unexpected random encryption results")
	}

	if _, err := Encrypt(make([]byte, MaxPlaintext+1), uaPublic, auth); !errors.Is(err, ErrTooLarge) {
		t.Fatalf("got err %v, expected ErrTooLarge", err)
	}
	if r, err := Encrypt(make([]byte, MaxPlaintext), uaPublic, auth); err != nil || len(r) != 4096 {
		t.Fatalf("max size: err %v, len %d, expected 4096", err, len(r))
	}
	if _, err := Encrypt(plaintext, uaPublic[1:], auth); !errors.Is(err, ErrBadKey) {
		t.Fatalf("got err %v, expected ErrBadKey", err)
	}
	if _, err := Encrypt(plaintext, uaPublic, auth[1:]); !errors.Is(err, ErrBadKey) {
		t.Fatalf("got err %v, expected ErrBadKey", err)
	}
}
