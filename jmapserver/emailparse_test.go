package jmapserver

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestEmailParse(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	download := func(blobID string) (int, string) {
		t.Helper()
		r := httptest.NewRequest("GET", "/download/"+accID+"/"+blobID+"/x", nil)
		r.Host = "mox.example"
		r.SetBasicAuth(testLoginAddress, password)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Code, w.Body.String()
	}

	attached := "From: <inner@mox.example>\r\nSubject: inner\r\nMessage-Id: <inner@mox.example>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/alternative; boundary=y\r\n\r\n--y\r\nContent-Type: text/plain\r\n\r\ninner text\r\n--y\r\nContent-Type: text/html\r\n\r\n<p>inner html</p>\r\n--y--\r\n"
	outer := "From: <outer@mox.example>\r\nSubject: outer\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: text/plain\r\n\r\nsee attached\r\n--x\r\nContent-Type: message/rfc822\r\n\r\n" + attached + "\r\n--x--\r\n"
	m := tdeliverMsg(t, acc, "Inbox", store.Message{}, outer)
	mblob := formatID(prefixBlob, m.ID)
	attBlob := mblob + "_2"

	var resp emailParseResponse
	parse := func(args string) emailParseResponse {
		t.Helper()
		tcall1(t, s, "Email/parse", `{"accountId": "`+accID+`", `+args+`}`, &resp)
		return resp
	}

	// Attached message, with default properties and text body values.
	parse(`"blobIds": ["` + attBlob + `"], "fetchTextBodyValues": true`)
	tcompare(t, resp.NotFound == nil && resp.NotParsable == nil, true)
	e := resp.Parsed[attBlob]
	tcompare(t, e["subject"], "inner")
	tcompare(t, e["from"], []any{map[string]any{"name": nil, "email": "inner@mox.example"}})
	tcompare(t, e["preview"], "inner text")
	tcompare(t, e["hasAttachment"], false)
	textBody := e["textBody"].([]any)[0].(map[string]any)
	tcompare(t, textBody["partId"], "1")
	textBlob := textBody["blobId"].(string)
	tcompare(t, textBlob, attBlob+"_1")
	tcompare(t, e["bodyValues"].(map[string]any)["1"].(map[string]any)["value"], "inner text")
	htmlBlob := e["htmlBody"].([]any)[0].(map[string]any)["blobId"].(string)
	// The id is always added, as for Email/get, but null for parsed emails.
	tcompare(t, e["id"], nil)

	// Parts of the attached message can be downloaded.
	code, body := download(textBlob)
	tcompare(t, code, http.StatusOK)
	tcompare(t, body, "inner text")
	code, body = download(htmlBlob)
	tcompare(t, code, http.StatusOK)
	tcompare(t, body, "<p>inner html</p>")
	code, _ = download(attBlob + "_3")
	tcompare(t, code, http.StatusNotFound)

	// Metadata properties are null, blobId and size are set.
	parse(`"blobIds": ["` + attBlob + `"], "properties": ["id", "blobId", "threadId", "mailboxIds", "keywords", "receivedAt", "size", "header:Subject:asText"]`)
	e = resp.Parsed[attBlob]
	for _, p := range []string{"id", "threadId", "mailboxIds", "keywords", "receivedAt"} {
		v, ok := e[p]
		if !ok || v != nil {
			t.Fatalf("property %q: got %v, %v, expected null", p, v, ok)
		}
	}
	tcompare(t, e["blobId"], attBlob)
	tcompare(t, e["size"], float64(len(attached))) // The crlf before the boundary is part of the boundary.
	tcompare(t, e["header:Subject:asText"], "inner")

	// Uploaded message, with downloadable attachment parts.
	upload := tupload(t, s, accID, "message/rfc822", strings.ReplaceAll(outer, "outer", "uploaded"))
	parse(`"blobIds": ["` + upload + `"], "properties": ["subject", "attachments"]`)
	e = resp.Parsed[upload]
	tcompare(t, e["subject"], "uploaded")
	upAtt := e["attachments"].([]any)[0].(map[string]any)["blobId"].(string)
	tcompare(t, upAtt, upload+"_2")
	code, body = download(upAtt)
	tcompare(t, code, http.StatusOK)
	tcompare(t, body, attached)
	// Message attached in the upload, and its parts.
	parse(`"blobIds": ["` + upAtt + `"], "properties": ["subject", "textBody"]`)
	e = resp.Parsed[upAtt]
	tcompare(t, e["subject"], "inner")
	code, body = download(e["textBody"].([]any)[0].(map[string]any)["blobId"].(string))
	tcompare(t, code, http.StatusOK)
	tcompare(t, body, "inner text")

	// Stored message, non-message parts, and unknown blobs.
	parse(`"blobIds": ["` + mblob + `", "` + mblob + `_1", "` + textBlob + `", "b999", "bogus", "` + mblob + `_9", "` + mblob + `"], "properties": ["subject"]`)
	tcompare(t, len(resp.Parsed), 1)
	tcompare(t, resp.Parsed[mblob]["subject"], "outer")
	tcompare(t, resp.NotParsable, []string{mblob + "_1", textBlob})
	tcompare(t, resp.NotFound, []string{"b999", "bogus", mblob + "_9"})

	// Attached message can be imported.
	var impResp emailImportResponse
	tcall1(t, s, "Email/import", `{"accountId": "`+accID+`", "emails": {"i": {"blobId": "`+upAtt+`", "mailboxIds": {"`+tmailboxID(t, acc, "Archive")+`": true}}}}`, &impResp)
	tcompare(t, impResp.NotCreated == nil, true)

	tcallErr(t, s, "Email/parse", `{"accountId": "`+accID+`", "blobIds": [], "properties": ["header:From:asDate"]}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Email/parse", `{"accountId": "`+accID+`", "blobIds": [], "properties": ["bogus"]}`, jmap.ErrorInvalidArguments)
}
