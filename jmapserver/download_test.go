package jmapserver

import (
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mjl-/mox/store"
)

func TestParseBlobID(t *testing.T) {
	good := map[string]blob{
		"b1":         {1, ""},
		"b12_1":      {12, "1"},
		"b12_1_2_10": {12, "1.2.10"},
	}
	for s, exp := range good {
		b, ok := parseBlobID(s)
		if !ok {
			t.Fatalf("blob id %q: not ok", s)
		}
		tcompare(t, b, exp)
		if exp.PartID != "" {
			tcompare(t, bodyPartBlobID(formatID(prefixBlob, b.MsgID), b.PartID), s)
		}
	}
	for _, s := range []string{"", "b", "b0", "b01", "x1", "b1_", "b1__1", "b1_0", "b1_01", "b1_a", "b1.1", "b1_1.1", "b1_1234567890"} {
		if _, ok := parseBlobID(s); ok {
			t.Fatalf("blob id %q: ok, expected invalid", s)
		}
	}
}

func TestDownload(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	hs := httptest.NewServer(s)
	defer hs.Close()

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()
	accID := accountID(acc.Name)

	msg := strings.ReplaceAll(`From: <other@mox.example>
Subject: download
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary=b

--b
Content-Type: text/plain

text
--b
Content-Type: application/octet-stream
Content-Transfer-Encoding: base64

aGVsbG8=
--b--
`, "\n", "\r\n")
	m := tdeliverMsg(t, acc, "Inbox", store.Message{}, msg)
	single := tdeliverMsg(t, acc, "Inbox", store.Message{}, "Subject: single\r\n\r\nbody\r\n")

	get := func(method, path, user string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, hs.URL+path, nil)
		tcheckf(t, err, "new request")
		req.SetBasicAuth(user, password)
		resp, err := http.DefaultClient.Do(req)
		tcheckf(t, err, "request")
		buf, err := io.ReadAll(resp.Body)
		tcheckf(t, err, "read body")
		err = resp.Body.Close()
		tcheckf(t, err, "close body")
		return resp, string(buf)
	}
	testOK := func(path, expBody, expType, expDisposition string) {
		t.Helper()
		resp, body := get("GET", path, "mjl@mox.example")
		tcompare(t, resp.StatusCode, http.StatusOK)
		tcompare(t, body, expBody)
		tcompare(t, resp.Header.Get("Content-Type"), expType)
		tcompare(t, resp.Header.Get("Content-Disposition"), expDisposition)
		tcompare(t, resp.Header.Get("Cache-Control"), "private, immutable, max-age=31536000")
		tcompare(t, resp.Header.Get("X-Content-Type-Options"), "nosniff")
	}
	testStatus := func(method, path string, expStatus int) {
		t.Helper()
		resp, _ := get(method, path, "mjl@mox.example")
		tcompare(t, resp.StatusCode, expStatus)
	}

	b := formatID(prefixBlob, m.ID)
	testOK("/download/"+accID+"/"+b+"/msg.eml?accept=message/rfc822", msg, "message/rfc822", `attachment; filename=msg.eml`)
	testOK("/download/"+accID+"/"+b+"_1/a.txt?accept=text%2Fplain%3Bcharset%3Dutf-8", "text", "text/plain; charset=utf-8", `attachment; filename=a.txt`)
	// Decoded base64. Name with encoded slash and space. No/bad accept gives octet-stream.
	testOK("/download/"+accID+"/"+b+"_2/a%2Fb%20c", "hello", "application/octet-stream", `attachment; filename="a/b c"`)
	testOK("/download/"+accID+"/"+b+"_2/x?accept=bogus", "hello", "application/octet-stream", `attachment; filename=x`)
	// Non-multipart message has part 1.
	testOK("/download/"+accID+"/"+formatID(prefixBlob, single.ID)+"_1/x", "body\r\n", "application/octet-stream", `attachment; filename=x`)

	resp, body := get("HEAD", "/download/"+accID+"/"+b+"/x", "mjl@mox.example")
	tcompare(t, resp.StatusCode, http.StatusOK)
	tcompare(t, body, "")
	tcompare(t, resp.ContentLength, int64(len(msg)))

	testStatus("POST", "/download/"+accID+"/"+b+"/x", http.StatusMethodNotAllowed)
	testStatus("GET", "/download/"+accID+"/"+b, http.StatusNotFound)          // Missing name.
	testStatus("GET", "/download/"+accID+"/"+b+"/x/y", http.StatusNotFound)   // Too many elements.
	testStatus("GET", "/download/abad/"+b+"/x", http.StatusNotFound)          // Other account.
	testStatus("GET", "/download/"+accID+"/b999/x", http.StatusNotFound)      // Unknown message.
	testStatus("GET", "/download/"+accID+"/"+b+"_3/x", http.StatusNotFound)   // Unknown part.
	testStatus("GET", "/download/"+accID+"/"+b+"_1_1/x", http.StatusNotFound) // Not multipart.
	testStatus("GET", "/download/"+accID+"/"+formatID(prefixBlob, single.ID)+"_2/x", http.StatusNotFound)
	testStatus("GET", "/download/"+accID+"/"+formatID(prefixEmail, m.ID)+"/x", http.StatusNotFound)

	// Deleted messages are not visible, so not downloadable.
	testXOps.MessageFlagsAdd(ctxbg, pkglog, acc, []int64{m.ID}, []string{`\Deleted`})
	testStatus("GET", "/download/"+accID+"/"+b+"/x", http.StatusNotFound)

	// Wrong password.
	resp, _ = get("GET", "/download/"+accID+"/"+b+"/x", "mjl@mox.example-bad")
	tcompare(t, resp.StatusCode, http.StatusUnauthorized)
}
