package jmapserver

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mjl-/mox/mlog"
	"github.com/mjl-/mox/mox-"
)

// resetVAPID makes the next use of the VAPID key load or generate it again, for
// tests that start with a fresh data directory.
func resetVAPID() {
	vapid.Lock()
	defer vapid.Unlock()
	vapid.key = nil
	vapid.publicKey = nil
	vapid.err = nil
	vapid.loaded = false
}

// testVAPIDPublicKey returns the base64url-encoded VAPID public key, as
// advertised in the session.
func testVAPIDPublicKey(t *testing.T) string {
	t.Helper()
	_, pub := vapidKey(pkglog)
	if pub == nil {
		t.Fatalf("no vapid key")
	}
	return base64.RawURLEncoding.EncodeToString(pub)
}

// checkVAPID verifies the Authorization header of a push request like a push
// service would. ../rfc/8292:474
func checkVAPID(t *testing.T, authorization, pushURL, expectKey string) {
	t.Helper()

	params, ok := strings.CutPrefix(authorization, "vapid ")
	if !ok {
		t.Fatalf("authorization %q does not use vapid scheme", authorization)
	}
	var token, key string
	for _, p := range strings.Split(params, ",") {
		k, v, _ := strings.Cut(strings.TrimSpace(p), "=")
		switch k {
		case "t":
			token = v
		case "k":
			key = v
		}
	}
	tcompare(t, key, expectKey)

	pubBuf, err := base64.RawURLEncoding.DecodeString(key)
	tcheckf(t, err, "decode public key")
	pub, err := ecdsa.ParseUncompressedPublicKey(elliptic.P256(), pubBuf)
	tcheckf(t, err, "parse public key")

	parts := strings.Split(token, ".")
	if len(parts) != 3 {
		t.Fatalf("token %q does not have 3 parts", token)
	}
	sig, err := base64.RawURLEncoding.DecodeString(parts[2])
	tcheckf(t, err, "decode signature")
	tcompare(t, len(sig), 64)
	h := sha256.Sum256([]byte(parts[0] + "." + parts[1]))
	r, s := new(big.Int).SetBytes(sig[:32]), new(big.Int).SetBytes(sig[32:])
	if !ecdsa.Verify(pub, h[:], r, s) {
		t.Fatalf("bad vapid token signature")
	}

	var header map[string]string
	buf, err := base64.RawURLEncoding.DecodeString(parts[0])
	tcheckf(t, err, "decode header")
	err = json.Unmarshal(buf, &header)
	tcheckf(t, err, "parse header")
	tcompare(t, header, map[string]string{"typ": "JWT", "alg": "ES256"})

	var claims struct {
		Aud string `json:"aud"`
		Exp int64  `json:"exp"`
		Sub string `json:"sub"`
	}
	buf, err = base64.RawURLEncoding.DecodeString(parts[1])
	tcheckf(t, err, "decode claims")
	err = json.Unmarshal(buf, &claims)
	tcheckf(t, err, "parse claims")
	if !strings.HasPrefix(pushURL, claims.Aud+"/") || strings.Count(claims.Aud, "/") != 2 {
		t.Fatalf("aud %q is not the origin of push url %q", claims.Aud, pushURL)
	}
	exp := time.Unix(claims.Exp, 0)
	if d := time.Until(exp); d <= 0 || d > 24*time.Hour {
		t.Fatalf("bad exp %v, must be in the future and within 24 hours", exp)
	}
	tcompare(t, claims.Sub, "mailto:postmaster@mox.example")
}

func TestVAPIDKey(t *testing.T) {
	defer testSetup(t)()

	log := mlog.New("jmapserver", nil)
	path := mox.DataDirPath(vapidKeyPath)

	// Generated on first use and stored.
	key, pub := vapidKey(log)
	if key == nil || len(pub) != 65 || pub[0] != 4 {
		t.Fatalf("bad vapid key %v %x", key, pub)
	}
	_, err := os.Stat(path)
	tcheckf(t, err, "stat vapid key file")

	// Loaded from file after restart.
	resetVAPID()
	key2, pub2 := vapidKey(log)
	if !key.Equal(key2) || string(pub) != string(pub2) {
		t.Fatalf("vapid key not loaded from file")
	}

	// No temporary files left behind.
	files, err := os.ReadDir(filepath.Dir(path))
	tcheckf(t, err, "list vapid key dir")
	tcompare(t, len(files), 1)

	// Token is valid for a push URL.
	pushURL := "https://push.example:8443/push/abc?up=1"
	auth, err := vapidAuthorization(key, pub, pushURL, time.Now())
	tcheckf(t, err, "make vapid authorization")
	checkVAPID(t, auth, pushURL, base64.RawURLEncoding.EncodeToString(pub))

	// Bad key file: no vapid, but no failure either.
	err = os.WriteFile(path, []byte("bogus"), 0600)
	tcheckf(t, err, "write bogus key")
	resetVAPID()
	key, pub = vapidKey(log)
	if key != nil || pub != nil {
		t.Fatalf("got vapid key from bogus key file")
	}
}
