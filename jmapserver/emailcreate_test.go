package jmapserver

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestEmailCreate(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(10*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	draftsID, inboxID := tmailboxID(t, acc, "Drafts"), tmailboxID(t, acc, "Inbox")

	upload := func(ctype, data string) string {
		t.Helper()
		r := httptest.NewRequest("POST", "/upload/"+accID+"/", strings.NewReader(data))
		r.Host = "mox.example"
		r.SetBasicAuth("mjl@mox.example", password)
		r.Header.Set("Content-Type", ctype)
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		tcompare(t, w.Code, http.StatusCreated)
		var ur struct{ BlobID string }
		err := json.Unmarshal(w.Body.Bytes(), &ur)
		tcheckf(t, err, "parse upload response")
		return ur.BlobID
	}

	type setResp struct {
		AccountID    string                    `json:"accountId"`
		OldState     *string                   `json:"oldState"`
		NewState     string                    `json:"newState"`
		Created      map[string]map[string]any `json:"created"`
		Updated      map[string]any            `json:"updated"`
		Destroyed    []string                  `json:"destroyed"`
		NotCreated   map[string]jmap.SetError  `json:"notCreated"`
		NotUpdated   map[string]jmap.SetError  `json:"notUpdated"`
		NotDestroyed map[string]jmap.SetError  `json:"notDestroyed"`
	}
	var sr setResp
	create := func(email string) map[string]any {
		t.Helper()
		tcall1(t, s, "Email/set", `{"accountId": "`+accID+`", "create": {"c1": `+email+`}}`, &sr)
		if sr.NotCreated != nil {
			t.Fatalf("not created: %#v", sr.NotCreated)
		}
		return sr.Created["c1"]
	}
	createErr := func(t *testing.T, email string, expType string) jmap.SetError {
		t.Helper()
		tcall1(t, s, "Email/set", `{"accountId": "`+accID+`", "create": {"c1": `+email+`}}`, &sr)
		tcompare(t, sr.NotCreated["c1"].Type, expType)
		return sr.NotCreated["c1"]
	}
	var gr jmap.GetResponse[map[string]any]
	get := func(id string, props string) map[string]any {
		t.Helper()
		tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+id+`"], "properties": `+props+`, "fetchAllBodyValues": true}`, &gr)
		tcompare(t, len(gr.List), 1)
		return gr.List[0]
	}
	rawMessage := func(id string) string {
		t.Helper()
		msgID, ok := parseID(prefixEmail, id)
		tcompare(t, ok, true)
		m := store.Message{ID: msgID}
		err := acc.DB.Get(ctxbg, &m)
		tcheckf(t, err, "get message")
		buf, err := io.ReadAll(acc.MessageReader(m))
		tcheckf(t, err, "read message")
		return string(buf)
	}
	mb := `"mailboxIds": {"` + draftsID + `": true}`

	// Simple draft, with text body.
	c := create(`{` + mb + `, "keywords": {"$draft": true, "$Seen": true, "custom": true},
		"from": [{"name": "Mox User", "email": "mjl@mox.example"}],
		"to": [{"name": "Göran Größe", "email": "other@example.org"}, {"name": null, "email": "x@example.org"}],
		"subject": "über Größe test",
		"inReplyTo": ["orig@example.org"], "references": ["root@example.org", "orig@example.org"],
		"header:X-Custom:asText": "custom value",
		"bodyValues": {"t": {"value": "hello\nwörld\n"}},
		"textBody": [{"partId": "t", "type": "text/plain"}]
	}`)
	id := c["id"].(string)
	tcompare(t, c["threadId"] != nil && c["blobId"] != nil && c["size"] != nil, true)
	e := get(id, `["mailboxIds", "keywords", "from", "to", "subject", "inReplyTo", "references", "messageId", "sentAt", "header:X-Custom:asText", "textBody", "htmlBody", "bodyValues", "size"]`)
	tcompare(t, e["mailboxIds"], map[string]any{draftsID: true})
	tcompare(t, e["keywords"], map[string]any{"$draft": true, "$seen": true, "custom": true})
	tcompare(t, e["from"], []any{map[string]any{"name": "Mox User", "email": "mjl@mox.example"}})
	tcompare(t, e["to"], []any{map[string]any{"name": "Göran Größe", "email": "other@example.org"}, map[string]any{"name": nil, "email": "x@example.org"}})
	tcompare(t, e["subject"], "über Größe test")
	tcompare(t, e["inReplyTo"], []any{"orig@example.org"})
	tcompare(t, e["references"], []any{"root@example.org", "orig@example.org"})
	tcompare(t, len(e["messageId"].([]any)), 1)
	tcompare(t, e["sentAt"] != nil, true)
	tcompare(t, e["header:X-Custom:asText"], "custom value")
	tcompare(t, e["size"], c["size"])
	textBody := e["textBody"].([]any)
	tcompare(t, len(textBody), 1)
	tcompare(t, e["htmlBody"], textBody) // Text used as html body.
	partID := textBody[0].(map[string]any)["partId"].(string)
	tcompare(t, e["bodyValues"].(map[string]any)[partID].(map[string]any)["value"], "hello\nwörld\n")
	raw := rawMessage(id)
	for _, s := range []string{"\r\nMIME-Version: 1.0\r\n", "\r\nX-Custom: custom value\r\n", "Content-Transfer-Encoding: quoted-printable\r\n", "charset=utf-8"} {
		if !strings.Contains(raw, s) {
			t.Fatalf("message does not contain %q:\n%s", s, raw)
		}
	}
	if !isASCII(raw) {
		t.Fatalf("message not ascii:\n%s", raw)
	}
	if !strings.HasPrefix(raw, "Date: ") {
		t.Fatalf("message does not start with date:\n%s", raw)
	}

	// Text and html, with attachments, inline image. Update of the created email in
	// the same call.
	img := upload("image/png", "png data")
	att := upload("application/pdf", strings.Repeat("pdf data ", 100))
	tcall1(t, s, "Email/set", `{"accountId": "`+accID+`", "create": {"c2": {`+mb+`,
		"subject": "with attachments",
		"bodyValues": {"t": {"value": "text"}, "h": {"value": "<img src=\"cid:img1\">"}},
		"textBody": [{"partId": "t"}],
		"htmlBody": [{"partId": "h", "type": "text/html"}],
		"attachments": [
			{"blobId": "`+img+`", "type": "image/png", "disposition": "inline", "cid": "img1", "name": "img.png"},
			{"blobId": "`+att+`", "type": "application/pdf", "name": "dökument.pdf"}
		]
	}}, "update": {"#c2": {"keywords/$flagged": true}}}`, &sr)
	tcompare(t, sr.NotCreated, map[string]jmap.SetError(nil))
	id2 := sr.Created["c2"]["id"].(string)
	tcompare(t, sr.Updated, map[string]any{"#c2": nil})
	e = get(id2, `["keywords", "bodyStructure", "attachments", "hasAttachment"]`)
	tcompare(t, e["keywords"], map[string]any{"$flagged": true})
	tcompare(t, e["hasAttachment"], true)
	var types func(bp map[string]any) string
	types = func(bp map[string]any) string {
		s := bp["type"].(string)
		if sub, ok := bp["subParts"].([]any); ok && len(sub) > 0 {
			var l []string
			for _, sp := range sub {
				l = append(l, types(sp.(map[string]any)))
			}
			s += "(" + strings.Join(l, " ") + ")"
		}
		return s
	}
	tcompare(t, types(e["bodyStructure"].(map[string]any)), "multipart/mixed(multipart/related(multipart/alternative(text/plain text/html) image/png) application/pdf)")
	atts := e["attachments"].([]any)
	tcompare(t, len(atts), 2)
	pdf := atts[1].(map[string]any)
	tcompare(t, pdf["name"], "dökument.pdf")
	tcompare(t, pdf["disposition"], "attachment")
	img0 := atts[0].(map[string]any)
	tcompare(t, img0["cid"], "img1")

	// Attachment blob can be downloaded with same content.
	r := httptest.NewRequest("GET", "/download/"+accID+"/"+pdf["blobId"].(string)+"/x.pdf", nil)
	r.Host = "mox.example"
	r.SetBasicAuth("mjl@mox.example", password)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	tcompare(t, w.Body.String(), strings.Repeat("pdf data ", 100))

	// Forward message part as attachment, from existing message blob, with
	// explicit body structure.
	c = create(`{` + mb + `,
		"subject": "fwd",
		"bodyValues": {"t": {"value": "see attached"}},
		"bodyStructure": {"type": "multipart/mixed", "subParts": [
			{"partId": "t", "type": "text/plain", "header:X-Part:asText": "x"},
			{"blobId": "` + formatID(prefixBlob, mustParseID(t, prefixEmail, id)) + `", "type": "message/rfc822", "name": "orig.eml", "disposition": "attachment"}
		]}
	}`)
	e = get(c["id"].(string), `["bodyStructure"]`)
	tcompare(t, types(e["bodyStructure"].(map[string]any)), "multipart/mixed(text/plain message/rfc822)")

	// Empty message.
	c = create(`{` + mb + `}`)
	raw = rawMessage(c["id"].(string))
	if !strings.Contains(raw, "Content-Type: text/plain; charset=us-ascii\r\n") {
		t.Fatalf("missing content-type for empty message:\n%s", raw)
	}

	// Errors.
	createErr(t, `{}`, jmap.SetErrorInvalidProperties)
	createErr(t, `{"mailboxIds": {"`+draftsID+`": true, "`+inboxID+`": true}}`, jmap.SetErrorTooManyMailboxes)
	createErr(t, `{"mailboxIds": {"m999": true}}`, jmap.SetErrorInvalidProperties)
	se := createErr(t, `{`+mb+`, "attachments": [{"blobId": "u00000000000000000000000000000000"}, {"blobId": "b999"}]}`, jmap.SetErrorBlobNotFound)
	tcompare(t, se.NotFound, []string{"b999", "u00000000000000000000000000000000"})
	for _, email := range []string{
		`{` + mb + `, "id": "e1"}`,
		`{` + mb + `, "bogus": 1}`,
		`{` + mb + `, "headers": []}`,
		`{` + mb + `, "from": [], "header:From:asAddresses": []}`,
		`{` + mb + `, "header:Content-Type": " text/plain"}`,
		`{` + mb + `, "header:Subject:asAddresses": []}`,
		`{` + mb + `, "subject": "a\r\nBcc: x@example.org"}`,
		`{` + mb + `, "header:X-Raw": " a\r\nBcc: x@example.org"}`,
		`{` + mb + `, "to": [{"email": "a@b> , <c@d"}]}`,
		`{` + mb + `, "messageId": ["a>b"]}`,
		`{` + mb + `, "sentAt": "yesterday"}`,
		`{` + mb + `, "receivedAt": "2024-01-01T00:00:00+01:00"}`,
		`{` + mb + `, "keywords": {"$seen": false}}`,
		`{` + mb + `, "keywords": {"a b": true}}`,
		`{` + mb + `, "textBody": [{"partId": "t"}]}`,
		`{` + mb + `, "bodyValues": {"t": {"value": "x"}}, "textBody": [{"partId": "t", "type": "text/html"}]}`,
		`{` + mb + `, "bodyValues": {"t": {"value": "x"}}, "htmlBody": [{"partId": "t"}]}`,
		`{` + mb + `, "bodyValues": {"t": {"value": "x", "isTruncated": true}}, "textBody": [{"partId": "t"}]}`,
		`{` + mb + `, "bodyValues": {"t": {"value": "x"}}, "textBody": [{"partId": "t", "charset": "utf-8"}]}`,
		`{` + mb + `, "bodyValues": {"t": {"value": "x"}}, "textBody": [{"partId": "t", "blobId": "` + img + `"}]}`,
		`{` + mb + `, "bodyValues": {"t": {"value": "x"}}, "textBody": [{"partId": "t", "header:Content-Transfer-Encoding": " 8bit"}]}`,
		`{` + mb + `, "bodyValues": {"t": {"value": "x"}}, "textBody": [{"partId": "t"}], "bodyStructure": {"partId": "t"}}`,
		`{` + mb + `, "bodyStructure": {"type": "multipart/mixed"}}`,
		`{` + mb + `, "bodyStructure": {"type": "text/plain", "blobId": "` + img + `", "subParts": []}}`,
		`{` + mb + `, "bodyStructure": {"blobId": "` + img + `", "type": "bad type"}}`,
		`{` + mb + `, "bodyStructure": {"blobId": "` + img + `", "cid": "<x>"}}`,
		`{` + mb + `, "subject": "x", "bodyStructure": {"blobId": "` + img + `", "header:Subject:asText": "y"}}`,
	} {
		t.Run(email, func(t *testing.T) {
			createErr(t, email, jmap.SetErrorInvalidProperties)
		})
	}
	createErr(t, `{`+mb+`, "bodyValues": {"t": {"value": "`+strings.Repeat("x", 10*1024)+`"}}, "textBody": [{"partId": "t"}]}`, jmap.SetErrorTooLarge)
}

func mustParseID(t *testing.T, prefix, s string) int64 {
	t.Helper()
	id, ok := parseID(prefix, s)
	if !ok {
		t.Fatalf("bad id %q", s)
	}
	return id
}

// Created messages must have CRLF line endings, and end with CRLF, as required
// for SMTP DATA when they are submitted.
func TestEmailCreateLineEndings(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(10*1024, "/jmap/", false).(server)
	accID := accountID("mjl")
	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()
	draftsID := tmailboxID(t, acc, "Drafts")

	upload := func(data string) string {
		t.Helper()
		r := httptest.NewRequest("POST", "/upload/"+accID+"/", strings.NewReader(data))
		r.Host = "mox.example"
		r.SetBasicAuth("mjl@mox.example", password)
		r.Header.Set("Content-Type", "message/rfc822")
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		tcompare(t, w.Code, http.StatusCreated)
		var ur struct{ BlobID string }
		err := json.Unmarshal(w.Body.Bytes(), &ur)
		tcheckf(t, err, "parse upload response")
		return ur.BlobID
	}
	create := func(body string) jmap.SetResponse {
		t.Helper()
		var r jmap.SetResponse
		tcall1(t, s, "Email/set", `{"accountId": "`+accID+`", "create": {"d": {"mailboxIds": {"`+draftsID+`": true},
			"from": [{"email": "mjl@mox.example"}], "subject": "test", `+body+`}}}`, &r)
		return r
	}
	message := func(r jmap.SetResponse) string {
		t.Helper()
		tcompare(t, r.NotCreated == nil, true)
		m := store.Message{ID: mustParseID(t, prefixEmail, r.Created["d"].(map[string]any)["id"].(string))}
		err := acc.DB.Get(ctxbg, &m)
		tcheckf(t, err, "get message")
		buf, err := io.ReadAll(acc.MessageReader(m))
		tcheckf(t, err, "read message")
		if hasBareCRLF(buf) || !strings.HasSuffix(string(buf), "\r\n") {
			t.Fatalf("message without crlf line endings: %q", buf)
		}
		return string(buf)
	}

	// Single-part message, text without trailing newline.
	msg := message(create(`"bodyValues": {"t": {"value": "no newline"}}, "textBody": [{"partId": "t"}]`))
	if !strings.HasSuffix(msg, "\r\n\r\nno newline\r\n") {
		t.Fatalf("message does not end with text and crlf: %q", msg)
	}

	// Attached message with bare newlines gets crlf.
	att := `"bodyValues": {"t": {"value": "see attached\n"}}, "textBody": [{"partId": "t"}], "attachments": [{"blobId": "%s", "type": "message/rfc822"}]`
	msg = message(create(strings.Replace(att, "%s", upload("Subject: lf\nFrom: x@example.org\n\nbody\n"), 1)))
	if !strings.Contains(msg, "Subject: lf\r\nFrom: x@example.org\r\n\r\nbody\r\n") {
		t.Fatalf("attached message without crlf: %q", msg)
	}

	// Attached message with bare carriage return is rejected.
	r := create(strings.Replace(att, "%s", upload("Subject: cr\r\n\r\na\rb\r\n"), 1))
	tcompare(t, r.NotCreated["d"].Type, jmap.SetErrorInvalidProperties)
}
