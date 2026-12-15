package jmapserver

import (
	"encoding/json"
	"io"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/mox-"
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

	// Submissions are kept, with delivery status from the queue.
	subID := sub["id"].(string)
	var sgr jmap.GetResponse[jmap.EmailSubmission]
	tcall1(t, s, "EmailSubmission/get", `{`+a+`, "ids": ["`+subID+`", "s999"]}`, &sgr)
	tcompare(t, sgr.NotFound, []string{"s999"})
	tcompare(t, len(sgr.List), 1)
	sg := sgr.List[0]
	tcompare(t, sg.EmailID, emailID)
	tcompare(t, sg.IdentityID, identID)
	tcompare(t, sg.UndoStatus, "final")
	tcompare(t, sg.Envelope.MailFrom.Email, "mjl@mox.example")
	tcompare(t, len(sg.Envelope.RcptTo), 3)
	tcompare(t, len(sg.DeliveryStatus), 3)
	tcompare(t, sg.DeliveryStatus["hidden@example.org"], jmap.DeliveryStatus{SMTPReply: "250 2.0.0 queued for delivery", Delivered: "queued", Displayed: "unknown"})
	tcompare(t, sg.DSNBlobIDs, []string{})

	var qr jmap.QueryResponse
	tcall1(t, s, "EmailSubmission/query", `{`+a+`, "filter": {"operator": "AND", "conditions": [{"emailIds": ["`+emailID+`"]}, {"undoStatus": "final"}]}, "sort": [{"property": "sentAt"}]}`, &qr)
	tcompare(t, qr.IDs, []string{subID})
	tcall1(t, s, "EmailSubmission/query", `{`+a+`, "filter": {"undoStatus": "pending"}}`, &qr)
	tcompare(t, qr.IDs, []string{})
	tcall1(t, s, "EmailSubmission/query", `{`+a+`, "sort": [{"property": "sendAt", "isAscending": false}], "calculateTotal": true}`, &qr)
	tcompare(t, *qr.Total, int64(3))
	tcompare(t, qr.IDs[2], subID)
	tcallErr(t, s, "EmailSubmission/query", `{`+a+`, "filter": {"bogus": true}}`, jmap.ErrorUnsupportedFilter)
	tcallErr(t, s, "EmailSubmission/query", `{`+a+`, "sort": [{"property": "bogus"}]}`, jmap.ErrorUnsupportedSort)
	tcallErr(t, s, "EmailSubmission/queryChanges", `{`+a+`, "sinceQueryState": "`+qr.QueryState+`"}`, jmap.ErrorCannotCalculateChanges)

	var cr jmap.ChangesResponse
	tcall1(t, s, "EmailSubmission/changes", `{`+a+`, "sinceState": "`+sgr.State+`"}`, &cr)
	tcompare(t, cr.Created, []string{})
	tcallErr(t, s, "EmailSubmission/changes", `{`+a+`, "sinceState": "1"}`, jmap.ErrorCannotCalculateChanges)

	// Without retired messages in the queue (not kept by default), the status is
	// unknown after delivery. The state changes.
	n, err := queue.Drop(ctxbg, pkglog, queue.Filter{To: "hidden@example.org"})
	tcheckf(t, err, "drop from queue")
	tcompare(t, n, 2) // Also from the submission from the alias.
	tcall1(t, s, "EmailSubmission/get", `{`+a+`, "ids": ["`+subID+`"], "properties": ["deliveryStatus"]}`, &sgr)
	tcompare(t, sgr.List[0].DeliveryStatus["hidden@example.org"].Delivered, "unknown")
	tcallErr(t, s, "EmailSubmission/changes", `{`+a+`, "sinceState": "`+cr.NewState+`"}`, jmap.ErrorCannotCalculateChanges)

	// Submissions that were released can't be canceled. Other properties can't be changed.
	var ssr jmap.SetResponse
	tcall1(t, s, "EmailSubmission/set", `{`+a+`, "update": {"`+subID+`": {"undoStatus": "canceled"}, "s999": {"undoStatus": "canceled"}}}`, &ssr)
	tcompare(t, ssr.NotUpdated[subID].Type, jmap.SetErrorCannotUnsend)
	tcompare(t, ssr.NotUpdated["s999"].Type, jmap.SetErrorNotFound)
	tcall1(t, s, "EmailSubmission/set", `{`+a+`, "update": {"`+subID+`": {"emailId": "e999"}}}`, &ssr)
	tcompare(t, ssr.NotUpdated[subID].Type, jmap.SetErrorInvalidProperties)
	tcall1(t, s, "EmailSubmission/set", `{`+a+`, "update": {"`+subID+`": {"emailId": "`+emailID+`", "undoStatus": "final"}}}`, &ssr)
	tcompare(t, ssr.NotUpdated == nil, true)
	tcompare(t, ssr.OldState != nil && *ssr.OldState == ssr.NewState, true)
	tcallErr(t, s, "EmailSubmission/set", `{`+a+`, "ifInState": "bogus"}`, jmap.ErrorStateMismatch)

	// Destroying removes the submission, but not the delivery.
	nqueued := len(queued())
	tcall1(t, s, "EmailSubmission/set", `{`+a+`, "destroy": ["`+subID+`"]}`, &ssr)
	tcompare(t, ssr.Destroyed, []string{subID})
	tcall1(t, s, "EmailSubmission/get", `{`+a+`, "ids": ["`+subID+`"]}`, &sgr)
	tcompare(t, sgr.NotFound, []string{subID})
	tcompare(t, len(queued()), nqueued)
}

func TestEmailSubmissionDelayed(t *testing.T) {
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

	createDraft := func() string {
		t.Helper()
		var r jmap.SetResponse
		tcall1(t, s, "Email/set", `{`+a+`, "create": {"d": {"mailboxIds": {"`+draftsID+`": true}, "keywords": {"$draft": true},
			"from": [{"email": "mjl@mox.example"}], "to": [{"email": "remote@example.org"}], "subject": "delayed",
			"bodyValues": {"t": {"value": "hi\n"}}, "textBody": [{"partId": "t"}]}}}`, &r)
		return r.Created["d"].(map[string]any)["id"].(string)
	}
	submit := func(emailID, params string) jmap.SetResponse {
		t.Helper()
		// An implicit Email/set follows on success.
		l := tcall(t, s, `[["EmailSubmission/set", {`+a+`, "create": {"s": {"identityId": "`+identID+`", "emailId": "`+emailID+`",
			"envelope": {"mailFrom": {"email": "mjl@mox.example", "parameters": `+params+`}, "rcptTo": [{"email": "remote@example.org"}]}}},
			"onSuccessUpdateEmail": {"#s": {"mailboxIds/`+draftsID+`": null, "mailboxIds/`+sentID+`": true}}}, "0"]]`)
		var r jmap.SetResponse
		err := json.Unmarshal(l[0].Arguments, &r)
		tcheckf(t, err, "parse")
		return r
	}
	submitErr := func(params string) {
		t.Helper()
		r := submit(createDraft(), params)
		tcompare(t, r.NotCreated["s"].Type, jmap.SetErrorInvalidProperties)
	}

	// Not enabled by default.
	session, err := s.session(httptest.NewRequest("GET", "/jmap/", nil), acc, "mjl@mox.example")
	tcheckf(t, err, "session")
	subCaps := session.Accounts[accID].AccountCapabilities[jmap.CapabilitySubmission].(jmap.SubmissionCapabilities)
	tcompare(t, subCaps.MaxDelayedSend, int64(0))
	tcompare(t, subCaps.SubmissionExtensions, map[string][]string{})
	submitErr(`{"HOLDFOR": "30"}`)

	mox.Conf.Static.JMAPMaxDelayedSend = time.Minute
	defer func() { mox.Conf.Static.JMAPMaxDelayedSend = 0 }()
	session, err = s.session(httptest.NewRequest("GET", "/jmap/", nil), acc, "mjl@mox.example")
	tcheckf(t, err, "session")
	subCaps = session.Accounts[accID].AccountCapabilities[jmap.CapabilitySubmission].(jmap.SubmissionCapabilities)
	tcompare(t, subCaps.MaxDelayedSend, int64(60))
	tcompare(t, subCaps.SubmissionExtensions, map[string][]string{"FUTURERELEASE": {"60"}})

	submitErr(`{"HOLDFOR": "61"}`)
	submitErr(`{"HOLDFOR": "-1"}`)
	submitErr(`{"HOLDFOR": null}`)
	submitErr(`{"HOLDFOR": "30", "HOLDUNTIL": "` + time.Now().Add(time.Minute).UTC().Format(time.RFC3339) + `"}`)
	submitErr(`{"HOLDUNTIL": "` + time.Now().Add(-time.Minute).UTC().Format(time.RFC3339) + `"}`)
	submitErr(`{"REQUIRETLS": null}`)

	// Delayed submission is pending, and can be canceled.
	emailID := createDraft()
	r := submit(emailID, `{"HOLDFOR": "30"}`)
	tcompare(t, r.NotCreated == nil, true)
	created := r.Created["s"].(map[string]any)
	subID := created["id"].(string)
	tcompare(t, created["undoStatus"], "pending")
	sendAt, err := time.Parse(time.RFC3339, created["sendAt"].(string))
	tcheckf(t, err, "parse sendAt")
	if d := time.Until(sendAt); d < 25*time.Second || d > 31*time.Second {
		t.Fatalf("sendAt %v not 30s in future", sendAt)
	}
	ql, err := queue.List(ctxbg, queue.Filter{}, queue.Sort{})
	tcheckf(t, err, "list queue")
	tcompare(t, len(ql), 1)
	tcompare(t, ql[0].NextAttempt.Unix(), sendAt.Unix())
	tcompare(t, ql[0].FutureReleaseRequest, "for;30")

	var qr jmap.QueryResponse
	tcall1(t, s, "EmailSubmission/query", `{`+a+`, "filter": {"undoStatus": "pending"}}`, &qr)
	tcompare(t, qr.IDs, []string{subID})

	// Cancel, moving the email back to Drafts.
	l := tcall(t, s, `[["EmailSubmission/set", {`+a+`, "update": {"`+subID+`": {"undoStatus": "canceled"}},
		"onSuccessUpdateEmail": {"`+subID+`": {"mailboxIds/`+sentID+`": null, "mailboxIds/`+draftsID+`": true}}}, "0"]]`)
	tcompare(t, len(l), 2)
	var sr, er jmap.SetResponse
	err = json.Unmarshal(l[0].Arguments, &sr)
	tcheckf(t, err, "parse")
	tcompare(t, sr.NotUpdated == nil, true)
	tcompare(t, len(sr.Updated), 1)
	err = json.Unmarshal(l[1].Arguments, &er)
	tcheckf(t, err, "parse")
	tcompare(t, len(er.Updated), 1)
	var gr jmap.GetResponse[map[string]any]
	tcall1(t, s, "Email/get", `{`+a+`, "ids": ["`+emailID+`"], "properties": ["mailboxIds"]}`, &gr)
	tcompare(t, gr.List[0]["mailboxIds"], map[string]any{draftsID: true})

	ql, err = queue.List(ctxbg, queue.Filter{}, queue.Sort{})
	tcheckf(t, err, "list queue")
	tcompare(t, len(ql), 0)
	var sgr jmap.GetResponse[jmap.EmailSubmission]
	tcall1(t, s, "EmailSubmission/get", `{`+a+`, "ids": ["`+subID+`"]}`, &sgr)
	tcompare(t, sgr.List[0].UndoStatus, "canceled")
	tcompare(t, sgr.List[0].DeliveryStatus["remote@example.org"].Delivered, "no")
	tcompare(t, sgr.List[0].Envelope.MailFrom.Parameters, map[string]*string{"HOLDFOR": ptr("30")})

	// Once released from the queue, it's too late.
	r = submit(createDraft(), `{"HOLDUNTIL": "`+time.Now().Add(time.Minute).UTC().Format(time.RFC3339)+`"}`)
	subID = r.Created["s"].(map[string]any)["id"].(string)
	_, err = queue.NextAttemptSet(ctxbg, queue.Filter{}, time.Now().Add(-time.Second))
	tcheckf(t, err, "set next attempt")
	tcall1(t, s, "EmailSubmission/set", `{`+a+`, "update": {"`+subID+`": {"undoStatus": "canceled"}}}`, &sr)
	tcompare(t, sr.NotUpdated[subID].Type, jmap.SetErrorCannotUnsend)
	ql, err = queue.List(ctxbg, queue.Filter{}, queue.Sort{})
	tcheckf(t, err, "list queue")
	tcompare(t, len(ql), 1)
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
