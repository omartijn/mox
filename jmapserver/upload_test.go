package jmapserver

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestUpload(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100, "/jmap/", false).(server)
	hs := httptest.NewServer(s)
	defer hs.Close()

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()
	accID := accountID(acc.Name)

	do := func(method, path, ctype, body string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(method, hs.URL+path, strings.NewReader(body))
		tcheckf(t, err, "new request")
		req.SetBasicAuth("mjl@mox.example", password)
		if ctype != "" {
			req.Header.Set("Content-Type", ctype)
		}
		resp, err := http.DefaultClient.Do(req)
		tcheckf(t, err, "request")
		buf, err := io.ReadAll(resp.Body)
		tcheckf(t, err, "read body")
		err = resp.Body.Close()
		tcheckf(t, err, "close body")
		return resp, string(buf)
	}

	type uploadResp struct {
		AccountID string `json:"accountId"`
		BlobID    string `json:"blobId"`
		Type      string `json:"type"`
		Size      int64  `json:"size"`
	}
	upload := func(ctype, body string) uploadResp {
		t.Helper()
		resp, buf := do("POST", "/upload/"+accID+"/", ctype, body)
		tcompare(t, resp.StatusCode, http.StatusCreated)
		var ur uploadResp
		err := json.Unmarshal([]byte(buf), &ur)
		tcheckf(t, err, "parse upload response")
		return ur
	}
	testProblem := func(method, path, body string, expStatus int, expLimit string) {
		t.Helper()
		resp, buf := do(method, path, "", body)
		tcompare(t, resp.StatusCode, expStatus)
		if expLimit != "" {
			var p jmap.ProblemDetails
			err := json.Unmarshal([]byte(buf), &p)
			tcheckf(t, err, "parse problem")
			tcompare(t, p.Limit, expLimit)
		}
	}

	ur := upload("text/plain; charset=utf-8", "hello")
	tcompare(t, ur.AccountID, accID)
	tcompare(t, ur.Type, "text/plain; charset=utf-8")
	tcompare(t, ur.Size, int64(5))
	tcompare(t, strings.HasPrefix(ur.BlobID, "u"), true)

	// Same content, same blob id.
	ur2 := upload("", "hello")
	tcompare(t, ur2.BlobID, ur.BlobID)
	tcompare(t, ur2.Type, "application/octet-stream")

	// Download.
	resp, buf := do("GET", "/download/"+accID+"/"+ur.BlobID+"/hello.txt?accept=text/plain", "", "")
	tcompare(t, resp.StatusCode, http.StatusOK)
	tcompare(t, buf, "hello")
	tcompare(t, resp.Header.Get("Content-Length"), "5")
	resp, _ = do("GET", "/download/"+accID+"/u00000000000000000000000000000000/x", "", "")
	tcompare(t, resp.StatusCode, http.StatusNotFound)

	// Errors.
	testProblem("GET", "/upload/"+accID+"/", "", http.StatusMethodNotAllowed, "")
	testProblem("POST", "/upload/a0/", "x", http.StatusNotFound, "")
	testProblem("POST", "/upload/"+accID+"/x", "x", http.StatusNotFound, "")
	testProblem("POST", "/upload/"+accID+"/", strings.Repeat("x", 101), http.StatusRequestEntityTooLarge, "maxSizeUpload")

	// Total size of uploads is limited to 1000 bytes. We are at or above it after
	// adding 10 uploads of 100 bytes.
	for i := range 10 {
		upload("", strings.Repeat(string(rune('a'+i)), 100))
	}
	testProblem("POST", "/upload/"+accID+"/", "x", http.StatusInsufficientStorage, "")

	// Expired uploads are removed.
	dir := uploadDir(acc)
	old := time.Now().Add(-uploadExpiration - time.Minute)
	entries, err := os.ReadDir(dir)
	tcheckf(t, err, "read upload dir")
	tcompare(t, len(entries), 11)
	for _, e := range entries {
		err := os.Chtimes(filepath.Join(dir, e.Name()), old, old)
		tcheckf(t, err, "chtimes")
	}
	upload("", "new")
	entries, err = os.ReadDir(dir)
	tcheckf(t, err, "read upload dir")
	tcompare(t, len(entries), 1)
	resp, _ = do("GET", "/download/"+accID+"/"+ur.BlobID+"/hello.txt", "", "")
	tcompare(t, resp.StatusCode, http.StatusNotFound)
}
