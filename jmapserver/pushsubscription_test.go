package jmapserver

import (
	"crypto/aes"
	"crypto/cipher"
	"crypto/ecdh"
	"crypto/hkdf"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync"
	"testing"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

// testPushReceiver is a push service, receiving pushes for a client with
// encryption keys.
type testPushReceiver struct {
	t       *testing.T
	server  *httptest.Server
	private *ecdh.PrivateKey
	auth    []byte
	pushes  chan testPush

	sync.Mutex
	statuses []int // Next response status codes, default 201.
}

type testPush struct {
	header http.Header
	body   []byte // Decrypted.
}

func newTestPushReceiver(t *testing.T) *testPushReceiver {
	priv, err := ecdh.P256().GenerateKey(rand.Reader)
	tcheckf(t, err, "generate key")
	auth := make([]byte, 16)
	_, err = rand.Read(auth)
	tcheckf(t, err, "auth secret")
	r := &testPushReceiver{t: t, private: priv, auth: auth, pushes: make(chan testPush, 10)}
	r.server = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		buf, err := io.ReadAll(req.Body)
		if err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if req.Header.Get("Content-Encoding") == "aes128gcm" {
			buf = r.decrypt(buf)
		}
		r.pushes <- testPush{req.Header, buf}
		status := http.StatusCreated
		r.Lock()
		if len(r.statuses) > 0 {
			status = r.statuses[0]
			r.statuses = r.statuses[1:]
		}
		r.Unlock()
		w.WriteHeader(status)
	}))
	pushAllowPrivateIPs = true
	pushClient.Transport.(*http.Transport).TLSClientConfig = r.server.Client().Transport.(*http.Transport).TLSClientConfig
	return r
}

func (r *testPushReceiver) close() {
	r.server.Close()
	pushAllowPrivateIPs = false
	pushClient.Transport.(*http.Transport).TLSClientConfig = nil
}

// keys returns the keys with base64 padding, as Ltt.rs sends them.
func (r *testPushReceiver) keys() string {
	b64 := base64.URLEncoding.EncodeToString
	return `{"p256dh": "` + b64(r.private.PublicKey().Bytes()) + `", "auth": "` + b64(r.auth) + `"}`
}

// keysUnpadded returns the keys without base64 padding, as is common for web push.
func (r *testPushReceiver) keysUnpadded() string {
	b64 := base64.RawURLEncoding.EncodeToString
	return `{"p256dh": "` + b64(r.private.PublicKey().Bytes()) + `", "auth": "` + b64(r.auth) + `"}`
}

// decrypt decrypts a web push message, RFC 8291.
func (r *testPushReceiver) decrypt(buf []byte) []byte {
	t := r.t
	salt := buf[:16]
	rs := binary.BigEndian.Uint32(buf[16:20])
	idlen := int(buf[20])
	asPublicBuf := buf[21 : 21+idlen]
	ciphertext := buf[21+idlen:]
	if int(rs) < len(ciphertext) {
		t.Errorf("record size %d smaller than ciphertext %d", rs, len(ciphertext))
	}
	asPublic, err := ecdh.P256().NewPublicKey(asPublicBuf)
	tcheckf(t, err, "parse public key")
	secret, err := r.private.ECDH(asPublic)
	tcheckf(t, err, "ecdh")
	keyInfo := append([]byte("WebPush: info\x00"), r.private.PublicKey().Bytes()...)
	keyInfo = append(keyInfo, asPublicBuf...)
	ikm, err := hkdf.Key(sha256.New, secret, r.auth, string(keyInfo), 32)
	tcheckf(t, err, "hkdf")
	cek, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: aes128gcm\x00", 16)
	tcheckf(t, err, "hkdf")
	nonce, err := hkdf.Key(sha256.New, ikm, salt, "Content-Encoding: nonce\x00", 12)
	tcheckf(t, err, "hkdf")
	block, err := aes.NewCipher(cek)
	tcheckf(t, err, "aes")
	gcm, err := cipher.NewGCM(block)
	tcheckf(t, err, "gcm")
	plain, err := gcm.Open(nil, nonce, ciphertext, nil)
	tcheckf(t, err, "decrypt")
	if len(plain) == 0 || plain[len(plain)-1] != 2 {
		t.Fatalf("missing padding delimiter")
	}
	return plain[:len(plain)-1]
}

func (r *testPushReceiver) expectPush() testPush {
	r.t.Helper()
	select {
	case p := <-r.pushes:
		return p
	case <-time.After(5 * time.Second):
		r.t.Fatalf("timeout waiting for push")
	}
	panic("not reached")
}

func (r *testPushReceiver) expectNone() {
	r.t.Helper()
	select {
	case p := <-r.pushes:
		r.t.Fatalf("unexpected push %s", p.body)
	case <-time.After(100 * time.Millisecond):
	}
}

func TestPushSubscription(t *testing.T) {
	defer testSetup(t)()
	defer stopPushers()

	s := NewServer(100*1024, "/jmap/", false).(server)

	pushCreates.Lock()
	clear(pushCreates.times)
	pushCreates.Unlock()

	recv := newTestPushReceiver(t)
	defer recv.close()

	origDelays := pushVerificationDelays
	pushVerificationDelays = []time.Duration{0, 10 * time.Millisecond}
	defer func() {
		pushVerificationDelays = origDelays
	}()

	type setResp struct {
		Created      map[string]map[string]any `json:"created"`
		Updated      map[string]any            `json:"updated"`
		Destroyed    []string                  `json:"destroyed"`
		NotCreated   map[string]jmap.SetError  `json:"notCreated"`
		NotUpdated   map[string]jmap.SetError  `json:"notUpdated"`
		NotDestroyed map[string]jmap.SetError  `json:"notDestroyed"`
	}
	var sr setResp
	set := func(args string) setResp {
		t.Helper()
		tcall1(t, s, "PushSubscription/set", `{`+args+`}`, &sr)
		return sr
	}
	var gr struct {
		List     []map[string]any `json:"list"`
		NotFound []string         `json:"notFound"`
	}
	get := func(args string) []map[string]any {
		t.Helper()
		tcall1(t, s, "PushSubscription/get", `{`+args+`}`, &gr)
		return gr.List
	}

	// Like ntfy, the push service rejects the first verification push because the
	// device hasn't connected to the subscription yet. We retry.
	recv.Lock()
	recv.statuses = []int{http.StatusInsufficientStorage}
	recv.Unlock()

	now := time.Now()
	r := set(`"create": {"c1": {"deviceClientId": "phone1", "url": "` + recv.server.URL + `/push/abc", "keys": ` + recv.keys() + `, "types": ["Email", "EmailDelivery"]}}`)
	tcompare(t, r.NotCreated, map[string]jmap.SetError(nil))
	id := r.Created["c1"]["id"].(string)
	// No expires requested, so server sets it, and returns it.
	expires, err := time.Parse(time.RFC3339, r.Created["c1"]["expires"].(string))
	tcheckf(t, err, "parse expires")
	// The server's time is a bit later than now, but expires has second precision.
	if d := expires.Sub(now); d < pushSubscriptionMaxLifetime-time.Minute || d > pushSubscriptionMaxLifetime+time.Second {
		t.Fatalf("unexpected expires %v", expires)
	}

	// Verification push, encrypted. First attempt rejected, second accepted.
	recv.expectPush()
	p := recv.expectPush()
	tcompare(t, p.header.Get("Content-Encoding"), "aes128gcm")
	// Authenticated with the VAPID key from the session. ../rfc/9749:109
	checkVAPID(t, p.header.Get("Authorization"), recv.server.URL+"/push/abc", testVAPIDPublicKey(t))
	tcompare(t, p.header.Get("TTL") != "", true)
	var pv pushVerification
	err = json.Unmarshal(p.body, &pv)
	tcheckf(t, err, "parse push verification")
	tcompare(t, pv.Type, "PushVerification")
	tcompare(t, pv.PushSubscriptionID, id)
	tcompare(t, len(pv.VerificationCode) > 16, true)

	// Not verified yet, verification code not returned. Url and keys are never returned.
	tcompare(t, get(`"ids": null`), []map[string]any{{"id": id, "deviceClientId": "phone1", "verificationCode": nil, "expires": formatUTCDate(expires), "types": []any{"Email", "EmailDelivery"}}})
	tcompare(t, get(`"ids": ["`+id+`", "p999"], "properties": ["deviceClientId"]`), []map[string]any{{"id": id, "deviceClientId": "phone1"}})
	tcompare(t, gr.NotFound, []string{"p999"})
	tcallErr(t, s, "PushSubscription/get", `{"properties": ["url"]}`, jmap.ErrorForbidden)
	tcallErr(t, s, "PushSubscription/get", `{"properties": ["keys"]}`, jmap.ErrorForbidden)

	// Wrong verification code.
	r = set(`"update": {"` + id + `": {"verificationCode": "wrong"}}`)
	tcompare(t, r.NotUpdated[id].Type, jmap.SetErrorInvalidProperties)

	// Right code. Also shorten expiry, not changed by server, so null in updated.
	shorter := formatUTCDate(now.Add(48 * time.Hour))
	r = set(`"update": {"` + id + `": {"verificationCode": "` + pv.VerificationCode + `", "expires": "` + shorter + `"}}`)
	tcompare(t, r.Updated, map[string]any{id: nil})
	tcompare(t, get(`"ids": null, "properties": ["verificationCode", "expires"]`), []map[string]any{{"id": id, "verificationCode": pv.VerificationCode, "expires": shorter}})

	// Expires too far in the future is limited, and returned.
	r = set(`"update": {"` + id + `": {"expires": "` + formatUTCDate(now.Add(365*24*time.Hour)) + `"}}`)
	tcompare(t, r.Updated[id] != nil, true)

	// Immutable properties, unknown properties.
	r = set(`"update": {"` + id + `": {"url": "https://other.example/"}, "p999": {"types": null}}`)
	tcompare(t, r.NotUpdated[id].Type, jmap.SetErrorInvalidProperties)
	tcompare(t, r.NotUpdated["p999"].Type, jmap.SetErrorNotFound)
	r = set(`"update": {"` + id + `": {"bogus": true}}`)
	tcompare(t, r.NotUpdated[id].Type, jmap.SetErrorInvalidPatch)
	r = set(`"update": {"` + id + `": {"types": ["Bogus"]}}`)
	tcompare(t, r.NotUpdated[id].Type, jmap.SetErrorInvalidProperties)

	// Invalid creates.
	testCreateErr := func(sub, expType string) {
		t.Helper()
		rr := set(`"create": {"x": ` + sub + `}`)
		tcompare(t, rr.NotCreated["x"].Type, expType)
	}
	url := `"url": "` + recv.server.URL + `/"`
	testCreateErr(`{"url": "https://push.example/"}`, jmap.SetErrorInvalidProperties)                       // No deviceClientId.
	testCreateErr(`{"deviceClientId": "x", "url": "http://push.example/"}`, jmap.SetErrorInvalidProperties) // Not https.
	testCreateErr(`{"deviceClientId": "x", "url": "https:///x"}`, jmap.SetErrorInvalidProperties)           // No host.
	testCreateErr(`{"deviceClientId": "x", `+url+`, "keys": {"p256dh": "AAAA", "auth": "AAAA"}}`, jmap.SetErrorInvalidProperties)
	testCreateErr(`{"deviceClientId": "x", `+url+`, "verificationCode": "x"}`, jmap.SetErrorInvalidProperties)
	testCreateErr(`{"deviceClientId": "x", `+url+`, "types": ["Bogus"]}`, jmap.SetErrorInvalidProperties)
	testCreateErr(`{"deviceClientId": "x", `+url+`, "bogus": true}`, jmap.SetErrorInvalidProperties)
	testCreateErr(`{"deviceClientId": "x", `+url+`, "expires": "tomorrow"}`, jmap.SetErrorInvalidProperties)
	pushAllowPrivateIPs = false
	testCreateErr(`{"deviceClientId": "x", "url": "https://127.0.0.1/"}`, jmap.SetErrorInvalidProperties)
	pushAllowPrivateIPs = true
	recv.expectNone()

	// Another login address of the same account does not see the subscription.
	testLoginAddress = "møx@mox.example"
	tcompare(t, get(`"ids": null`), []map[string]any{})
	r = set(`"destroy": ["` + id + `"]`)
	tcompare(t, r.NotDestroyed[id].Type, jmap.SetErrorNotFound)
	testLoginAddress = "mjl@mox.example"

	// Limit on number of subscriptions. One exists, create 9 more, unencrypted.
	for range maxPushSubscriptions - 1 {
		r = set(`"create": {"c": {"deviceClientId": "d", ` + url + `}}`)
		tcompare(t, r.NotCreated, map[string]jmap.SetError(nil))
		p := recv.expectPush()
		tcompare(t, p.header.Get("Content-Type"), "application/json")
		tcompare(t, p.header.Get("Content-Encoding"), "")
	}
	r = set(`"create": {"c": {"deviceClientId": "d", ` + url + `}}`)
	tcompare(t, r.NotCreated["c"].Type, jmap.SetErrorOverQuota)

	// Destroy, with update for the same subscription.
	r = set(`"update": {"` + id + `": {"types": null}}, "destroy": ["` + id + `"]`)
	tcompare(t, r.Destroyed, []string{id})
	tcompare(t, r.NotUpdated[id].Type, jmap.SetErrorWillDestroy)
	tcompare(t, len(get(`"ids": null`)), maxPushSubscriptions-1)

	// A rejected verification, e.g. 403 for a bad VAPID token, is not retried.
	recv.Lock()
	recv.statuses = []int{http.StatusForbidden}
	recv.Unlock()
	r = set(`"create": {"c": {"deviceClientId": "d", ` + url + `}}`)
	tcompare(t, r.NotCreated, map[string]jmap.SetError(nil))
	recv.expectPush()
	recv.expectNone()
	set(`"destroy": ["` + r.Created["c"]["id"].(string) + `"]`)

	// Rate limit on creations.
	for _, sub := range get(`"ids": null`) {
		set(`"destroy": ["` + sub["id"].(string) + `"]`)
	}
	n := 0
	for {
		r = set(`"create": {"c": {"deviceClientId": "d", ` + url + `}}`)
		if r.NotCreated != nil {
			tcompare(t, r.NotCreated["c"].Type, jmap.SetErrorRateLimit)
			break
		}
		recv.expectPush()
		set(`"destroy": ["` + r.Created["c"]["id"].(string) + `"]`)
		n++
	}
	tcompare(t, n+maxPushSubscriptions+1, maxPushSubscriptionCreates)
}

func TestPublicIP(t *testing.T) {
	for s, exp := range map[string]bool{
		"1.1.1.1":          true,
		"2a00:1450::1":     true,
		"127.0.0.1":        false,
		"10.1.2.3":         false,
		"192.168.1.1":      false,
		"172.16.0.1":       false,
		"169.254.1.1":      false,
		"100.64.1.1":       false,
		"0.0.0.0":          false,
		"::1":              false,
		"::":               false,
		"fe80::1":          false,
		"fd00::1":          false,
		"::ffff:127.0.0.1": false,
		"::ffff:10.0.0.1":  false,
		"::ffff:8.8.8.8":   true,
		"224.0.0.1":        false,
		"255.255.255.255":  false,
		"2001:db8::1":      false,
	} {
		tcompare(t, publicIP(netip.MustParseAddr(s)), exp)
	}
	tcompare(t, strings.Contains(checkPushURL("https://10.0.0.1/").Error(), "non-public"), true)
}

func TestPusher(t *testing.T) {
	defer testSetup(t)()
	defer stopPushers()

	origCoalesce, origBackoff := pushCoalesce, pushBackoffMin
	pushCoalesce = 10 * time.Millisecond
	pushBackoffMin = 50 * time.Millisecond
	defer func() {
		pushCoalesce, pushBackoffMin = origCoalesce, origBackoff
	}()

	pushCreates.Lock()
	clear(pushCreates.times)
	pushCreates.Unlock()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	recv := newTestPushReceiver(t)
	defer recv.close()

	// Create and verify a subscription.
	subscribe := func(types string) string {
		t.Helper()
		var sr map[string]any
		tcall1(t, s, "PushSubscription/set", `{"create": {"c": {"deviceClientId": "d", "url": "`+recv.server.URL+`/", "keys": `+recv.keysUnpadded()+`, "types": `+types+`}}}`, &sr)
		id := sr["created"].(map[string]any)["c"].(map[string]any)["id"].(string)
		var pv pushVerification
		err := json.Unmarshal(recv.expectPush().body, &pv)
		tcheckf(t, err, "parse verification")
		tcall1(t, s, "PushSubscription/set", `{"update": {"`+id+`": {"verificationCode": "`+pv.VerificationCode+`"}}}`, &sr)
		return id
	}
	expectStateChange := func(expChanged map[string]string, expUrgency string) {
		t.Helper()
		p := recv.expectPush()
		var sc jmap.StateChange
		err := json.Unmarshal(p.body, &sc)
		tcheckf(t, err, "parse state change")
		tcompare(t, sc.Type, "StateChange")
		tcompare(t, sc.Changed, map[string]map[string]string{accID: expChanged})
		tcompare(t, p.header.Get("Urgency"), expUrgency)
		tcompare(t, p.header.Get("TTL"), "86400")
	}
	states := func() pushStates {
		t.Helper()
		var ps pushStates
		err := acc.DB.Read(ctxbg, func(tx *bstore.Tx) error {
			ps = xpushStates(tx, acc)
			return nil
		})
		tcheckf(t, err, "read states")
		return ps
	}

	id1 := subscribe(`["Email", "EmailDelivery"]`)
	recv.expectNone() // Verifying doesn't cause a push.

	// New message: Email and EmailDelivery change, high urgency.
	m := tdeliver(t, acc, "Inbox", store.Flags{})
	ps := states()
	expectStateChange(map[string]string{"Email": ps["Email"], "EmailDelivery": ps["EmailDelivery"]}, "high")
	recv.expectNone()

	// Flag change: only Email.
	testXOps.MessageFlagsAdd(ctxbg, pkglog, acc, []int64{m.ID}, []string{`\Seen`})
	ps = states()
	expectStateChange(map[string]string{"Email": ps["Email"]}, "normal")

	// Subscription without EmailDelivery, as many clients do, still gets new messages
	// with high urgency.
	idEmail := subscribe(`["Email", "Mailbox"]`)
	tdeliver(t, acc, "Inbox", store.Flags{})
	ps = states()
	expectStateChange(map[string]string{"Email": ps["Email"], "EmailDelivery": ps["EmailDelivery"]}, "high")
	expectStateChange(map[string]string{"Email": ps["Email"], "Mailbox": ps["Mailbox"]}, "high")
	recv.expectNone()
	testXOps.MessageFlagsClear(ctxbg, pkglog, acc, []int64{m.ID}, []string{`\Seen`})
	ps = states()
	expectStateChange(map[string]string{"Email": ps["Email"]}, "normal")
	expectStateChange(map[string]string{"Email": ps["Email"], "Mailbox": ps["Mailbox"]}, "normal")
	// Messages clients typically don't notify about are normal urgency: drafts,
	// messages in Junk/Sent/Drafts/Trash, and messages already read, e.g. a copy of a
	// sent message.
	for _, x := range []struct {
		mailbox string
		flags   store.Flags
	}{
		{"Drafts", store.Flags{Draft: true}},
		{"Inbox", store.Flags{Draft: true}},
		{"Junk", store.Flags{}},
		{"Sent", store.Flags{}},
		{"Inbox", store.Flags{Seen: true}},
	} {
		tdeliver(t, acc, x.mailbox, x.flags)
		ps = states()
		expectStateChange(map[string]string{"Email": ps["Email"], "EmailDelivery": ps["EmailDelivery"]}, "normal")
		expectStateChange(map[string]string{"Email": ps["Email"], "Mailbox": ps["Mailbox"]}, "normal")
		recv.expectNone()
	}
	var dr map[string]any
	tcall1(t, s, "PushSubscription/set", `{"destroy": ["`+idEmail+`"]}`, &dr)

	// Second subscription, for all types. Both get pushes.
	id2 := subscribe(`null`)
	tdeliver(t, acc, "Inbox", store.Flags{})
	ps = states()
	// Sent in order of subscription id.
	expectStateChange(map[string]string{"Email": ps["Email"], "EmailDelivery": ps["EmailDelivery"]}, "high")
	expectStateChange(map[string]string(ps), "high")
	recv.expectNone()

	// Push service says subscription 1 is gone. It is removed.
	recv.Lock()
	recv.statuses = []int{http.StatusGone}
	recv.Unlock()
	tdeliver(t, acc, "Inbox", store.Flags{})
	recv.expectPush() // For id1, gone.
	recv.expectPush() // For id2.
	var gr struct {
		List     []map[string]any `json:"list"`
		NotFound []string         `json:"notFound"`
	}
	tcall1(t, s, "PushSubscription/get", `{"ids": null, "properties": ["id"]}`, &gr)
	tcompare(t, gr.List, []map[string]any{{"id": id2}})
	_ = id1

	// Rate limited: retried after backoff, with the latest state.
	recv.Lock()
	recv.statuses = []int{http.StatusTooManyRequests}
	recv.Unlock()
	tdeliver(t, acc, "Inbox", store.Flags{})
	recv.expectPush() // 429.
	ps = states()
	p := recv.expectPush() // Retry after backoff.
	var sc jmap.StateChange
	err = json.Unmarshal(p.body, &sc)
	tcheckf(t, err, "parse state change")
	tcompare(t, sc.Changed[accID]["EmailDelivery"], ps["EmailDelivery"])
	recv.expectNone()

	// Password change revokes subscriptions.
	err = acc.SetPassword(pkglog, "newpassword1234")
	tcheckf(t, err, "set password")
	tdeliver(t, acc, "Inbox", store.Flags{})
	recv.expectNone()
	err = acc.DB.Read(ctxbg, func(tx *bstore.Tx) error {
		n, err := bstore.QueryTx[store.PushSubscription](tx).Count()
		tcompare(t, n, 0)
		return err
	})
	tcheckf(t, err, "count subscriptions")
}
