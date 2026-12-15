package jmapserver

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/mlog"
	"github.com/mjl-/mox/mox-"
	"github.com/mjl-/mox/store"
)

var ctxbg = context.Background()

func tcheckf(t *testing.T, err error, format string, args ...any) {
	t.Helper()
	if err != nil {
		t.Fatalf("%s: %s", fmt.Sprintf(format, args...), err)
	}
}

func tcompare(t *testing.T, got, expect any) {
	t.Helper()
	if !reflect.DeepEqual(got, expect) {
		t.Fatalf("got:\n%#v\nexpected:\n%#v", got, expect)
	}
}

const password = "test1234"

// testSetup initializes a fresh data directory, with password set for account
// "mjl". The returned function must be called to clean up.
func testSetup(t *testing.T) (cleanup func()) {
	t.Helper()

	mox.LimitersInit()
	os.RemoveAll("../testdata/jmapserver/data")
	resetVAPID()
	mox.Context = ctxbg
	mox.ConfigStaticPath = filepath.FromSlash("../testdata/jmapserver/mox.conf")
	mox.MustLoadConfig(true, false)
	err := store.Init(ctxbg)
	tcheckf(t, err, "store init")
	switchStop := store.Switchboard()

	log := mlog.New("jmapserver", nil)
	acc, err := store.OpenAccount(log, "mjl", false)
	tcheckf(t, err, "open account")
	err = acc.SetPassword(log, password)
	tcheckf(t, err, "set password")

	return func() {
		err := acc.Close()
		log.Check(err, "closing account")
		acc.WaitClosed()
		switchStop()
		err = store.Close()
		tcheckf(t, err, "store close")
	}
}

func TestSession(t *testing.T) {
	defer testSetup(t)()

	// Server expects the mount path to be stripped already, except the trailing slash.
	s := NewServer(100*1024, "/jmap/", false).(server)

	request := func(s server, method, path, username, password string, headers map[string]string) *http.Response {
		t.Helper()
		r := httptest.NewRequest(method, path, nil)
		r.Host = "mox.example"
		if username != "" {
			r.SetBasicAuth(username, password)
		}
		for k, v := range headers {
			r.Header.Set(k, v)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Result()
	}

	getSession := func(s server, username string, headers map[string]string) jmap.Session {
		t.Helper()
		resp := request(s, "GET", "/", username, password, headers)
		tcompare(t, resp.StatusCode, http.StatusOK)
		tcompare(t, resp.Header.Get("Content-Type"), "application/json; charset=utf-8")
		tcompare(t, resp.Header.Get("Cache-Control"), "no-cache, no-store, must-revalidate")
		var session jmap.Session
		err := json.NewDecoder(resp.Body).Decode(&session)
		tcheckf(t, err, "decode session")
		return session
	}

	// Missing, bad and disabled credentials.
	resp := request(s, "GET", "/", "", "", nil)
	tcompare(t, resp.StatusCode, http.StatusUnauthorized)
	tcompare(t, resp.Header.Get("WWW-Authenticate"), `Basic realm="jmap"`)
	resp = request(s, "GET", "/", "mjl@mox.example", "bogus", nil)
	tcompare(t, resp.StatusCode, http.StatusUnauthorized)
	resp = request(s, "GET", "/", "unknown@mox.example", password, nil)
	tcompare(t, resp.StatusCode, http.StatusUnauthorized)
	resp = request(s, "GET", "/", "disabled@mox.example", password, nil)
	tcompare(t, resp.StatusCode, http.StatusUnauthorized)

	// Only GET and HEAD for the session.
	resp = request(s, "POST", "/", "mjl@mox.example", password, nil)
	tcompare(t, resp.StatusCode, http.StatusMethodNotAllowed)
	resp = request(s, "HEAD", "/", "mjl@mox.example", password, nil)
	tcompare(t, resp.StatusCode, http.StatusOK)

	// Unknown paths. Also for endpoints not yet implemented.
	resp = request(s, "GET", "/bogus", "mjl@mox.example", password, nil)
	tcompare(t, resp.StatusCode, http.StatusNotFound)

	session := getSession(s, "mjl@mox.example", nil)
	expState := session.State
	if expState == "" {
		t.Fatalf("missing session state")
	}
	session.State = ""

	// Through JSON, so we compare with types as a client sees them.
	coreCaps := map[string]any{
		"maxSizeUpload":         float64(100 * 1024),
		"maxConcurrentUpload":   float64(maxConcurrentUpload),
		"maxSizeRequest":        float64(maxSizeRequest),
		"maxConcurrentRequests": float64(maxConcurrentRequests),
		"maxCallsInRequest":     float64(maxCallsInRequest),
		"maxObjectsInGet":       float64(maxObjectsInGet),
		"maxObjectsInSet":       float64(maxObjectsInSet),
		"collationAlgorithms":   []any{"i;unicode-casemap", "i;ascii-casemap", "i;octet"},
	}
	accID := "a6d6a6c" // hex of "mjl"
	expSession := jmap.Session{
		Capabilities: map[string]any{
			jmap.CapabilityCore:         coreCaps,
			jmap.CapabilityMail:         map[string]any{},
			jmap.CapabilitySubmission:   map[string]any{},
			jmap.CapabilityQuota:        map[string]any{},
			jmap.CapabilityWebPushVAPID: map[string]any{"applicationServerKey": testVAPIDPublicKey(t)},
		},
		Accounts: map[string]jmap.Account{
			accID: {
				Name:       "mjl@mox.example",
				IsPersonal: true,
				AccountCapabilities: map[string]any{
					jmap.CapabilityMail: map[string]any{
						"maxMailboxesPerEmail":       float64(1),
						"maxMailboxDepth":            nil,
						"maxSizeMailboxName":         float64(maxSizeMailboxName),
						"maxSizeAttachmentsPerEmail": float64(100 * 1024),
						"emailQuerySortOptions":      []any{"receivedAt", "size", "from", "to", "subject", "sentAt", "hasKeyword", "allInThreadHaveKeyword", "someInThreadHaveKeyword"},
						"mayCreateTopLevelMailbox":   true,
					},
					jmap.CapabilitySubmission: map[string]any{
						"maxDelayedSend":       float64(0),
						"submissionExtensions": map[string]any{},
					},
					jmap.CapabilityQuota: map[string]any{},
				},
			},
		},
		PrimaryAccounts: map[string]string{jmap.CapabilityMail: accID, jmap.CapabilitySubmission: accID, jmap.CapabilityQuota: accID},
		Username:        "mjl@mox.example",
		APIURL:          "http://mox.example/jmap/api/",
		DownloadURL:     "http://mox.example/jmap/download/{accountId}/{blobId}/{name}?accept={type}",
		UploadURL:       "http://mox.example/jmap/upload/{accountId}/",
		EventSourceURL:  "http://mox.example/jmap/eventsource/?types={types}&closeafter={closeafter}&ping={ping}",
	}
	tcompare(t, session, expSession)

	// State is stable.
	session = getSession(s, "mjl@mox.example", nil)
	tcompare(t, session.State, expState)

	// Different login address for same account, different username, and different state.
	session = getSession(s, "møx@mox.example", nil)
	tcompare(t, session.Username, "møx@mox.example")
	tcompare(t, session.Accounts[accID].Name, "møx@mox.example")
	if session.State == expState {
		t.Fatalf("session state did not change for different username")
	}

	// Reverse-proxied with https, URLs must use https.
	fs := NewServer(100*1024, "/jmap/", true).(server)
	session = getSession(fs, "mjl@mox.example", map[string]string{"X-Forwarded-Proto": "https", "X-Forwarded-For": "192.0.2.10"})
	tcompare(t, session.APIURL, "https://mox.example/jmap/api/")
	if session.State == expState {
		t.Fatalf("session state did not change for different urls")
	}

	// Without the forwarded setting, the header is ignored.
	session = getSession(s, "mjl@mox.example", map[string]string{"X-Forwarded-Proto": "https"})
	tcompare(t, session.APIURL, "http://mox.example/jmap/api/")
}

func TestAccountID(t *testing.T) {
	tcompare(t, accountID("mjl"), "a6d6a6c")
	tcompare(t, accountID("Mjl"), "a4d6a6c")
	tcompare(t, accountID("møx"), "a6dc3b878")
}
