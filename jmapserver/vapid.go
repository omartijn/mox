package jmapserver

// VAPID, Voluntary Application Server Identification for Web Push, RFC 8292,
// and its use with JMAP, RFC 9749.
//
// Some push services, like the web push service of Google Play Services
// (FCM), require push messages to be authenticated with VAPID. The client passes
// our public key to the push service when it gets its push URL. The push service
// only accepts messages for that URL that are signed with our private key.
//
// We have a single key pair for the whole server, generated on first use and
// stored in the data directory. We don't rotate the key. If the key file is
// removed, a new key is generated, the session state changes, and clients must
// recreate their push subscriptions. ../rfc/9749:120

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"log/slog"
	"net/url"
	"os"
	"path/filepath"
	"sync"
	"time"

	"github.com/mjl-/mox/mlog"
	"github.com/mjl-/mox/mox-"
)

// vapidKeyPath is the path of the VAPID key, relative to the data directory.
const vapidKeyPath = "jmap/vapid.pem"

// vapidTokenLifetime is how long a VAPID token is valid. Must be at most 24
// hours. ../rfc/8292:219
const vapidTokenLifetime = 12 * time.Hour

var vapid struct {
	sync.Mutex
	key       *ecdsa.PrivateKey
	publicKey []byte // Uncompressed point, as used in the session and in requests.
	err       error  // If set, loading or generating the key failed, we don't use VAPID.
	loaded    bool
}

// vapidKey returns the VAPID key and its public key in uncompressed form,
// loading or generating it on first use. If the key cannot be loaded or
// generated, nil is returned, and the error is logged once. We then don't use
// VAPID.
func vapidKey(log mlog.Log) (*ecdsa.PrivateKey, []byte) {
	vapid.Lock()
	defer vapid.Unlock()
	if !vapid.loaded {
		vapid.loaded = true
		vapid.key, vapid.err = loadOrGenerateVAPIDKey(log, mox.DataDirPath(vapidKeyPath))
		if vapid.err != nil {
			log.Errorx("vapid key not available, not using vapid for jmap web push", vapid.err)
		} else {
			pub, err := vapid.key.PublicKey.ECDH()
			if err != nil {
				vapid.key, vapid.err = nil, fmt.Errorf("vapid public key: %v", err)
				log.Errorx("vapid key not usable, not using vapid for jmap web push", vapid.err)
			} else {
				vapid.publicKey = pub.Bytes()
			}
		}
	}
	return vapid.key, vapid.publicKey
}

// loadOrGenerateVAPIDKey reads the PKCS#8 PEM-encoded P-256 key from path, or
// generates and writes a new key if the file doesn't exist.
func loadOrGenerateVAPIDKey(log mlog.Log, path string) (*ecdsa.PrivateKey, error) {
	buf, err := os.ReadFile(path)
	if err == nil {
		return parseVAPIDKey(buf)
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, fmt.Errorf("reading vapid key: %v", err)
	}

	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		return nil, fmt.Errorf("generating vapid key: %v", err)
	}
	der, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		return nil, fmt.Errorf("marshal vapid key: %v", err)
	}
	buf = pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: der})

	// Write to a temporary file and rename, so we never leave a partial key file.
	if err := os.MkdirAll(filepath.Dir(path), 0770); err != nil {
		return nil, fmt.Errorf("making directory for vapid key: %v", err)
	}
	f, err := os.CreateTemp(filepath.Dir(path), "vapid-*.pem.tmp")
	if err != nil {
		return nil, fmt.Errorf("creating temporary vapid key file: %v", err)
	}
	tmpPath := f.Name()
	defer func() {
		if tmpPath != "" {
			err := os.Remove(tmpPath)
			log.Check(err, "removing temporary vapid key file")
		}
	}()
	if _, err := f.Write(buf); err != nil {
		f.Close()
		return nil, fmt.Errorf("writing vapid key: %v", err)
	}
	if err := f.Sync(); err != nil {
		f.Close()
		return nil, fmt.Errorf("sync vapid key: %v", err)
	}
	if err := f.Close(); err != nil {
		return nil, fmt.Errorf("closing vapid key: %v", err)
	}
	// Don't overwrite a key another process may have written in the mean time.
	if err := os.Link(tmpPath, path); err != nil {
		if errors.Is(err, os.ErrExist) {
			buf, err := os.ReadFile(path)
			if err != nil {
				return nil, fmt.Errorf("reading vapid key: %v", err)
			}
			return parseVAPIDKey(buf)
		}
		return nil, fmt.Errorf("storing vapid key: %v", err)
	}
	log.Info("generated new vapid key for jmap web push", slog.String("path", path))
	return key, nil
}

func parseVAPIDKey(buf []byte) (*ecdsa.PrivateKey, error) {
	b, _ := pem.Decode(buf)
	if b == nil || b.Type != "PRIVATE KEY" {
		return nil, fmt.Errorf("vapid key file does not contain a pem-encoded private key")
	}
	k, err := x509.ParsePKCS8PrivateKey(b.Bytes)
	if err != nil {
		return nil, fmt.Errorf("parsing vapid key: %v", err)
	}
	key, ok := k.(*ecdsa.PrivateKey)
	if !ok || key.Curve != elliptic.P256() {
		return nil, fmt.Errorf("vapid key is not an ecdsa p-256 key")
	}
	return key, nil
}

// vapidAuthorization returns the value for the Authorization header of a push
// request to pushURL. ../rfc/8292:324
func vapidAuthorization(key *ecdsa.PrivateKey, publicKey []byte, pushURL string, now time.Time) (string, error) {
	u, err := url.Parse(pushURL)
	if err != nil {
		return "", fmt.Errorf("parsing push url: %v", err)
	}

	// ../rfc/8292:313
	header := map[string]string{"typ": "JWT", "alg": "ES256"}
	claims := map[string]any{
		// Origin of the push resource. ../rfc/8292:213
		"aud": u.Scheme + "://" + u.Host,
		// ../rfc/8292:219
		"exp": now.Add(vapidTokenLifetime).Unix(),
	}
	// Contact information for the push service operator. ../rfc/8292:248
	if host := mox.Conf.Static.HostnameDomain.ASCII; host != "" {
		claims["sub"] = "mailto:postmaster@" + host
	}

	b64 := base64.RawURLEncoding.EncodeToString
	headerBuf, err := json.Marshal(header)
	if err != nil {
		return "", err
	}
	claimsBuf, err := json.Marshal(claims)
	if err != nil {
		return "", err
	}
	signingInput := b64(headerBuf) + "." + b64(claimsBuf)

	// ES256: signature is r and s, each as 32 bytes big endian. ../rfc/8292:243
	h := sha256.Sum256([]byte(signingInput))
	r, s, err := ecdsa.Sign(rand.Reader, key, h[:])
	if err != nil {
		return "", fmt.Errorf("signing vapid token: %v", err)
	}
	sig := make([]byte, 64)
	r.FillBytes(sig[:32])
	s.FillBytes(sig[32:])

	// ../rfc/8292:292 ../rfc/8292:356
	return fmt.Sprintf("vapid t=%s.%s, k=%s", signingInput, b64(sig), b64(publicKey)), nil
}
