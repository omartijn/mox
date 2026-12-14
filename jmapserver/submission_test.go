package jmapserver

import (
	"encoding/json"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/queue"
	"github.com/mjl-/mox/store"
)

func TestEmailSubmission(t *testing.T) {
	defer testSetup(t)()
	err := queue.Init()
	tcheckf(t, err, "queue init")
	defer queue.Shutdown()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")
	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	draftsID, sentID := tmailboxID(t, acc, "Drafts"), tmailboxID(t, acc, "Sent")
	identID := identityID("mjl@mox.example")
	a := `"accountId": "` + accID + `"`

	queued := func() []queue.Msg {
		t.Helper()
		l, err := queue.List(ctxbg, queue.Filter{}, queue.Sort{})
		tcheckf(t, err, "list queue")
		return l
	}
	queuedMessage := func(qm queue.Msg) string {
		t.Helper()
		r, err := queue.OpenMessage(ctxbg, qm.ID)
		tcheckf(t, err, "open queued message")
		defer r.Close()
		buf, err := io.ReadAll(r)
		tcheckf(t, err, "read queued message")
		return string(buf)
	}

	// Create draft and send it, moving the draft to Sent on success.
	draft := func(cid, from string) string {
		return `["Email/set", {` + a + `, "create": {"` + cid + `": {
			"mailboxIds": {"` + draftsID + `": true}, "keywords": {"$draft": true, "$seen": true},
			"from": [{"name": "Mox", "email": "` + from + `"}],
			"to": [{"email": "remote@example.org"}, {"email": "remote@example.org"}],
			"cc": [{"name": "Cc", "email": "cc@example.org"}],
			"bcc": [{"email": "hidden@example.org"}],
			"subject": "test",
			"bodyValues": {"t": {"value": "hi\n"}}, "textBody": [{"partId": "t"}]
		}}}, "0"]`
	}
	l := tcall(t, s, `[`+draft("d1", "mjl@mox.example")+`,
		["EmailSubmission/set", {`+a+`, "create": {"s1": {"identityId": "`+identID+`", "emailId": "#d1"}},
			"onSuccessUpdateEmail": {"#s1": {"mailboxIds/`+draftsID+`": null, "mailboxIds/`+sentID+`": true, "keywords/$draft": null}}}, "1"]
	]`)
	tcompare(t, len(l), 3)
	tcompare(t, l[1].Name, "EmailSubmission/set")
	tcompare(t, l[2].Name, "Email/set")
	tcompare(t, l[2].CallID, "1")
	var sr jmap.SetResponse
	err = json.Unmarshal(l[1].Arguments, &sr)
	tcheckf(t, err, "parse response")
	tcompare(t, sr.NotCreated, map[string]jmap.SetError(nil))
	sub := sr.Created["s1"].(map[string]any)
	tcompare(t, sub["undoStatus"], "final")
	tcompare(t, strings.HasPrefix(sub["id"].(string), "s"), true)
	var er jmap.SetResponse
	err = json.Unmarshal(l[2].Arguments, &er)
	tcheckf(t, err, "parse response")
	tcompare(t, len(er.Updated), 1)

	// Draft is now in Sent, without $draft.
	var emailID string
	for id := range er.Updated {
		emailID = id
	}
	var gr jmap.GetResponse[map[string]any]
	tcall1(t, s, "Email/get", `{`+a+`, "ids": ["`+emailID+`"], "properties": ["mailboxIds", "keywords"]}`, &gr)
	tcompare(t, gr.List[0]["mailboxIds"], map[string]any{sentID: true})
	tcompare(t, gr.List[0]["keywords"], map[string]any{"$seen": true})

	// Three recipients queued, deduplicated, message without bcc header.
	ql := queued()
	tcompare(t, len(ql), 3)
	var rcpts []string
	for _, qm := range ql {
		rcpts = append(rcpts, qm.Recipient().String())
		tcompare(t, qm.Sender().String(), "mjl@mox.example")
	}
	slices.Sort(rcpts)
	tcompare(t, rcpts, []string{"cc@example.org", "hidden@example.org", "remote@example.org"})
	msg := queuedMessage(ql[0])
	if strings.Contains(strings.ToLower(msg), "bcc:") || strings.Contains(msg, "hidden@") {
		t.Fatalf("bcc in sent message:\n%s", msg)
	}
	if !strings.Contains(msg, "Received: ") || !strings.Contains(msg, "Subject: test\r\n") {
		t.Fatalf("missing received or subject header:\n%s", msg)
	}

	// Explicit envelope, and destroy email on success.
	l = tcall(t, s, `[`+draft("d2", "mjl@mox.example")+`,
		["EmailSubmission/set", {`+a+`, "create": {"s1": {"identityId": "`+identID+`", "emailId": "#d2",
			"envelope": {"mailFrom": {"email": "mjl@mox.example", "parameters": null}, "rcptTo": [{"email": "other@example.org", "parameters": null}]}}},
			"onSuccessDestroyEmail": ["#s1"]}, "1"]
	]`)
	tcompare(t, len(l), 3)
	err = json.Unmarshal(l[2].Arguments, &er)
	tcheckf(t, err, "parse response")
	tcompare(t, len(er.Destroyed), 1)
	ql = queued()
	tcompare(t, len(ql), 4)
	tcompare(t, slices.ContainsFunc(ql, func(qm queue.Msg) bool { return qm.Recipient().String() == "other@example.org" }), true)

	// Errors.
	var draftID string
	createDraft := func(from string) string {
		t.Helper()
		dl := tcall(t, s, `[`+draft("d", from)+`]`)
		var r jmap.SetResponse
		err := json.Unmarshal(dl[0].Arguments, &r)
		tcheckf(t, err, "parse")
		return r.Created["d"].(map[string]any)["id"].(string)
	}
	draftID = createDraft("mjl@mox.example")
	submitErr := func(sub string, expType string) jmap.SetError {
		t.Helper()
		var r jmap.SetResponse
		tcall1(t, s, "EmailSubmission/set", `{`+a+`, "create": {"s": `+sub+`}}`, &r)
		tcompare(t, r.NotCreated["s"].Type, expType)
		return r.NotCreated["s"]
	}
	submitErr(`{"identityId": "ibogus", "emailId": "`+draftID+`"}`, jmap.SetErrorInvalidProperties)
	submitErr(`{"identityId": "`+identID+`", "emailId": "e999"}`, jmap.SetErrorInvalidProperties)
	submitErr(`{"identityId": "`+identID+`", "emailId": "`+draftID+`", "undoStatus": "final"}`, jmap.SetErrorInvalidProperties)
	submitErr(`{"identityId": "`+identID+`", "emailId": "`+draftID+`", "envelope": {"mailFrom": {"email": "mjl@mox.example", "parameters": {"REQUIRETLS": null}}, "rcptTo": [{"email": "x@example.org"}]}}`, jmap.SetErrorInvalidProperties)
	submitErr(`{"identityId": "`+identID+`", "emailId": "`+draftID+`", "envelope": {"mailFrom": {"email": "other@example.org"}, "rcptTo": [{"email": "x@example.org"}]}}`, jmap.SetErrorForbiddenMailFrom)
	submitErr(`{"identityId": "`+identID+`", "emailId": "`+draftID+`", "envelope": {"mailFrom": {"email": "mjl@mox.example"}, "rcptTo": []}}`, jmap.SetErrorNoRecipients)
	se := submitErr(`{"identityId": "`+identID+`", "emailId": "`+draftID+`", "envelope": {"mailFrom": {"email": "mjl@mox.example"}, "rcptTo": [{"email": "bad"}, {"email": "x@example.org"}]}}`, jmap.SetErrorInvalidRecipients)
	tcompare(t, se.InvalidRecipients, []string{"bad"})
	submitErr(`{"identityId": "`+identID+`", "emailId": "`+createDraft("other@example.org")+`"}`, jmap.SetErrorForbiddenFrom)
	// Alias that allows sending as alias address.
	l = tcall(t, s, `[["EmailSubmission/set", {`+a+`, "create": {"s": {"identityId": "`+identityID("list@mox.example")+`", "emailId": "`+createDraft("list@mox.example")+`"}}}, "0"]]`)
	err = json.Unmarshal(l[0].Arguments, &sr)
	tcheckf(t, err, "parse")
	tcompare(t, sr.NotCreated, map[string]jmap.SetError(nil))

	// Submissions are not kept.
	var sgr jmap.GetResponse[jmap.EmailSubmission]
	tcall1(t, s, "EmailSubmission/get", `{`+a+`, "ids": ["`+sub["id"].(string)+`"]}`, &sgr)
	tcompare(t, sgr.NotFound, []string{sub["id"].(string)})
	var qr jmap.QueryResponse
	tcall1(t, s, "EmailSubmission/query", `{`+a+`, "filter": {"operator": "AND", "conditions": [{"emailIds": ["`+emailID+`"]}, {"undoStatus": "final"}]}, "sort": [{"property": "sentAt"}]}`, &qr)
	tcompare(t, qr.IDs, []string{})
	tcallErr(t, s, "EmailSubmission/query", `{`+a+`, "filter": {"bogus": true}}`, jmap.ErrorUnsupportedFilter)
	tcallErr(t, s, "EmailSubmission/query", `{`+a+`, "sort": [{"property": "bogus"}]}`, jmap.ErrorUnsupportedSort)
	var cr jmap.ChangesResponse
	tcall1(t, s, "EmailSubmission/changes", `{`+a+`, "sinceState": "`+sgr.State+`"}`, &cr)
	tcompare(t, cr.Created, []string{})
	tcallErr(t, s, "EmailSubmission/changes", `{`+a+`, "sinceState": "1"}`, jmap.ErrorCannotCalculateChanges)
}

// Stored messages, e.g. from IMAP APPEND, may not have proper line endings. A
// missing CRLF at the end is added, messages with bare carriage returns cannot be
// sent with SMTP and are rejected.
func TestEmailSubmissionLineEndings(t *testing.T) {
	defer testSetup(t)()
	err := queue.Init()
	tcheckf(t, err, "queue init")
	defer queue.Shutdown()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")
	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	submit := func(msg string) jmap.SetResponse {
		t.Helper()
		m := tdeliverMsg(t, acc, "Drafts", store.Message{}, msg)
		var r jmap.SetResponse
		tcall1(t, s, "EmailSubmission/set", `{"accountId": "`+accID+`", "create": {"s": {"identityId": "`+identityID("mjl@mox.example")+`", "emailId": "`+formatID(prefixEmail, m.ID)+`"}}}`, &r)
		return r
	}

	r := submit("From: mjl@mox.example\r\nTo: remote@example.org\r\nSubject: test\r\n\r\nno newline")
	tcompare(t, r.NotCreated == nil, true)
	ql, err := queue.List(ctxbg, queue.Filter{}, queue.Sort{})
	tcheckf(t, err, "list queue")
	tcompare(t, len(ql), 1)
	qr, err := queue.OpenMessage(ctxbg, ql[0].ID)
	tcheckf(t, err, "open queued message")
	defer qr.Close()
	buf, err := io.ReadAll(qr)
	tcheckf(t, err, "read queued message")
	if !strings.HasSuffix(string(buf), "\r\n\r\nno newline\r\n") {
		t.Fatalf("queued message does not end with text and crlf: %q", buf)
	}

	r = submit("From: mjl@mox.example\r\nTo: remote@example.org\r\nSubject: test\r\n\r\na\rb\r\n")
	tcompare(t, r.NotCreated["s"].Type, jmap.SetErrorInvalidEmail)
	ql, err = queue.List(ctxbg, queue.Filter{}, queue.Sort{})
	tcheckf(t, err, "list queue")
	tcompare(t, len(ql), 1)
}
