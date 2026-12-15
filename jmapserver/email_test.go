package jmapserver

import (
	"context"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
	"github.com/mjl-/mox/webops"
)

// testXOps for changing messages like webmail does, panicking on errors.
var testXOps = webops.XOps{
	DBWrite: func(ctx context.Context, acc *store.Account, fn func(tx *bstore.Tx)) {
		err := acc.DB.Write(ctx, func(tx *bstore.Tx) error {
			fn(tx)
			return nil
		})
		if err != nil {
			panic(err)
		}
	},
	Checkf: func(ctx context.Context, err error, format string, args ...any) {
		if err != nil {
			panic(fmt.Sprintf("%s: %v", fmt.Sprintf(format, args...), err))
		}
	},
	Checkuserf: func(ctx context.Context, err error, format string, args ...any) {
		if err != nil {
			panic(fmt.Sprintf("%s: %v", fmt.Sprintf(format, args...), err))
		}
	},
}

type testChanges struct {
	created, updated, destroyed []string
	newState                    string
	hasMore                     bool
}

// tchanges calls a /changes method and compares the result.
func tchanges(t *testing.T, s server, method, since string, maxChanges int, exp testChanges) {
	t.Helper()
	var resp jmap.ChangesResponse
	args := `{"accountId": "` + accountID("mjl") + `", "sinceState": "` + since + `"`
	if maxChanges > 0 {
		args += `, "maxChanges": ` + strconv.Itoa(maxChanges)
	}
	args += "}"
	tcall1(t, s, method, args, &resp)
	tcompare(t, resp.OldState, since)
	tcompare(t, resp.NewState, exp.newState)
	tcompare(t, resp.HasMoreChanges, exp.hasMore)
	sorted := func(l []string) []string {
		l = slices.Clone(l)
		slices.Sort(l)
		return nonNil(l)
	}
	tcompare(t, sorted(resp.Created), sorted(exp.created))
	tcompare(t, sorted(resp.Updated), sorted(exp.updated))
	tcompare(t, sorted(resp.Destroyed), sorted(exp.destroyed))
}

func TestEmail(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	emailState := func() string {
		t.Helper()
		var resp jmap.GetResponse[map[string]any]
		tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": []}`, &resp)
		return resp.State
	}
	threadState := func() string {
		t.Helper()
		var resp jmap.GetResponse[map[string]any]
		tcall1(t, s, "Thread/get", `{"accountId": "`+accID+`", "ids": []}`, &resp)
		return resp.State
	}

	state0 := emailState()
	tcompare(t, threadState(), state0)

	received := time.Date(2026, 12, 14, 10, 20, 30, 123, time.FixedZone("x", 3600))
	m1 := tdeliverMsg(t, acc, "Inbox", store.Message{Flags: store.Flags{Seen: true, Flagged: true}, Keywords: []string{"custom"}, Received: received},
		"From: <other@mox.example>\r\nSubject: hi\r\nMessage-Id: <m1@mox.example>\r\n\r\nhi\r\n")
	m2 := tdeliver(t, acc, "Inbox", store.Flags{})
	m3 := tdeliverMsg(t, acc, "Inbox", store.Message{},
		"From: <mjl@mox.example>\r\nSubject: Re: hi\r\nMessage-Id: <m3@mox.example>\r\nIn-Reply-To: <m1@mox.example>\r\n\r\nhello\r\n")
	e1, e2, e3 := formatID(prefixEmail, m1.ID), formatID(prefixEmail, m2.ID), formatID(prefixEmail, m3.ID)
	t1, t2 := formatID(prefixThread, m1.ID), formatID(prefixThread, m2.ID)
	tcompare(t, m3.ThreadID, m1.ID) // Reply is in same thread.
	inboxID := tmailboxID(t, acc, "Inbox")

	state1 := emailState()
	tchanges(t, s, "Email/changes", state0, 0, testChanges{created: []string{e1, e2, e3}, newState: state1})
	tchanges(t, s, "Thread/changes", state0, 0, testChanges{created: []string{t1, t2}, newState: state1})

	// Get with default properties.
	e1body := map[string]any{"partId": "1", "blobId": formatID(prefixBlob, m1.ID) + "_1", "size": float64(4), "name": nil, "type": "text/plain", "charset": "us-ascii", "disposition": nil, "cid": nil, "language": nil, "location": nil}
	var resp jmap.GetResponse[map[string]any]
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+e1+`", "e999", "x1"]}`, &resp)
	tcompare(t, resp.State, state1)
	tcompare(t, resp.NotFound, []string{"e999", "x1"})
	tcompare(t, resp.List, []map[string]any{{
		"id":            e1,
		"blobId":        formatID(prefixBlob, m1.ID),
		"threadId":      t1,
		"mailboxIds":    map[string]any{inboxID: true},
		"keywords":      map[string]any{"$seen": true, "$flagged": true, "custom": true},
		"size":          float64(m1.Size),
		"receivedAt":    "2026-12-14T09:20:30Z",
		"messageId":     []any{"m1@mox.example"},
		"inReplyTo":     nil,
		"references":    nil,
		"sender":        nil,
		"from":          []any{map[string]any{"name": nil, "email": "other@mox.example"}},
		"to":            nil,
		"cc":            nil,
		"bcc":           nil,
		"replyTo":       nil,
		"subject":       "hi",
		"sentAt":        nil,
		"hasAttachment": false,
		"preview":       "hi",
		"bodyValues":    map[string]any{},
		"textBody":      []any{e1body},
		"htmlBody":      []any{e1body},
		"attachments":   []any{},
	}})

	// Header properties.
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+e3+`"], "properties": ["headers", "inReplyTo", "header:subject", "header:X-Missing:all", "header:From:asGroupedAddresses:all"]}`, &resp)
	tcompare(t, resp.List, []map[string]any{{
		"id": e3,
		"headers": []any{
			map[string]any{"name": "From", "value": " <mjl@mox.example>"},
			map[string]any{"name": "Subject", "value": " Re: hi"},
			map[string]any{"name": "Message-Id", "value": " <m3@mox.example>"},
			map[string]any{"name": "In-Reply-To", "value": " <m1@mox.example>"},
		},
		"inReplyTo":            []any{"m1@mox.example"},
		"header:subject":       " Re: hi",
		"header:X-Missing:all": []any{},
		"header:From:asGroupedAddresses:all": []any{
			[]any{map[string]any{"name": nil, "addresses": []any{map[string]any{"name": nil, "email": "mjl@mox.example"}}}},
		},
	}})
	tcallErr(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": [], "properties": ["header:From:asText"]}`, jmap.ErrorInvalidArguments)

	// Specific properties.
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+e2+`"], "properties": ["keywords"]}`, &resp)
	tcompare(t, resp.List, []map[string]any{{"id": e2, "keywords": map[string]any{}}})

	// All emails, when there are not too many.
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": null, "properties": ["threadId"]}`, &resp)
	tcompare(t, resp.List, []map[string]any{{"id": e1, "threadId": t1}, {"id": e2, "threadId": t2}, {"id": e3, "threadId": t1}})

	tcallErr(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": [], "properties": ["bogus"]}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": [], "maxBodyValueBytes": -1}`, jmap.ErrorInvalidArguments)

	// Threads.
	var tresp jmap.GetResponse[jmap.Thread]
	tcall1(t, s, "Thread/get", `{"accountId": "`+accID+`", "ids": ["`+t1+`", "`+t2+`", "t999", "`+e1+`"]}`, &tresp)
	tcompare(t, tresp.State, state1)
	tcompare(t, tresp.List, []jmap.Thread{{ID: t1, EmailIDs: []string{e1, e3}}, {ID: t2, EmailIDs: []string{e2}}}) // m1 has oldest receivedAt.
	tcompare(t, tresp.NotFound, []string{"t999", e1})
	tcallErr(t, s, "Thread/get", `{"accountId": "`+accID+`", "ids": null}`, jmap.ErrorRequestTooLarge)

	// Flag change, email and thread updated.
	testXOps.MessageFlagsAdd(ctxbg, pkglog, acc, []int64{m2.ID}, []string{`\Seen`})
	state2 := emailState()
	tchanges(t, s, "Email/changes", state1, 0, testChanges{updated: []string{e2}, newState: state2})
	tchanges(t, s, "Thread/changes", state1, 0, testChanges{updated: []string{t2}, newState: state2})

	// Move, keeps id, updated. The expunged record for the old mailbox is not visible.
	testXOps.MessageMove(ctxbg, pkglog, acc, []int64{m3.ID}, "Archive", 0, false)
	state3 := emailState()
	tchanges(t, s, "Email/changes", state2, 0, testChanges{updated: []string{e3}, newState: state3})
	tchanges(t, s, "Email/changes", state0, 0, testChanges{created: []string{e1, e2, e3}, newState: state3})
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+e3+`"], "properties": ["mailboxIds"]}`, &resp)
	tcompare(t, resp.List, []map[string]any{{"id": e3, "mailboxIds": map[string]any{tmailboxID(t, acc, "Archive"): true}}})

	// \Deleted flag makes a message invisible, it is destroyed.
	testXOps.MessageFlagsAdd(ctxbg, pkglog, acc, []int64{m2.ID}, []string{`\Deleted`})
	state4 := emailState()
	tchanges(t, s, "Email/changes", state3, 0, testChanges{destroyed: []string{e2}, newState: state4})
	tchanges(t, s, "Thread/changes", state3, 0, testChanges{destroyed: []string{t2}, newState: state4})
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+e2+`"]}`, &resp)
	tcompare(t, resp.NotFound, []string{e2})
	tcall1(t, s, "Thread/get", `{"accountId": "`+accID+`", "ids": ["`+t2+`"]}`, &tresp)
	tcompare(t, tresp.NotFound, []string{t2})
	// Created and destroyed since state0, not in changes.
	tchanges(t, s, "Email/changes", state0, 0, testChanges{created: []string{e1, e3}, newState: state4})
	tchanges(t, s, "Thread/changes", state0, 0, testChanges{created: []string{t1}, newState: state4})

	// Remove message, thread is updated.
	testXOps.MessageDelete(ctxbg, pkglog, acc, []int64{m3.ID})
	state5 := emailState()
	tchanges(t, s, "Email/changes", state4, 0, testChanges{destroyed: []string{e3}, newState: state5})
	tchanges(t, s, "Thread/changes", state4, 0, testChanges{updated: []string{t1}, newState: state5})
	tcall1(t, s, "Thread/get", `{"accountId": "`+accID+`", "ids": ["`+t1+`"]}`, &tresp)
	tcompare(t, tresp.List, []jmap.Thread{{ID: t1, EmailIDs: []string{e1}}})

	// Intermediate states. Each message was delivered with its own modseq.
	tchanges(t, s, "Email/changes", state0, 1, testChanges{created: []string{e1}, newState: formatState(m1.ModSeq), hasMore: true})
	tchanges(t, s, "Thread/changes", state0, 1, testChanges{created: []string{t1}, newState: formatState(m1.ModSeq), hasMore: true})
	// m2-m3 created and destroyed, nothing left.
	tchanges(t, s, "Email/changes", formatState(m1.ModSeq), 1, testChanges{newState: state5})

	// Records that don't result in an id don't count for maxChanges.
	m4 := tdeliver(t, acc, "Inbox", store.Flags{})
	e4 := formatID(prefixEmail, m4.ID)
	state6 := emailState()
	tchanges(t, s, "Email/changes", state5, 0, testChanges{created: []string{e4}, newState: state6})
	tchanges(t, s, "Email/changes", formatState(m1.ModSeq), 1, testChanges{created: []string{e4}, newState: state6})
	tchanges(t, s, "Email/changes", state3, 1, testChanges{destroyed: []string{e2}, newState: state4, hasMore: true})
	tchanges(t, s, "Email/changes", state4, 1, testChanges{destroyed: []string{e3}, newState: state5, hasMore: true})
	tchanges(t, s, "Email/changes", state5, 1, testChanges{created: []string{e4}, newState: state6})
	tchanges(t, s, "Email/changes", state0, 1, testChanges{created: []string{e1}, newState: formatState(m1.ModSeq), hasMore: true})

	tcallErr(t, s, "Email/changes", `{"accountId": "`+accID+`", "sinceState": "999999"}`, jmap.ErrorCannotCalculateChanges)
	tcallErr(t, s, "Thread/changes", `{"accountId": "`+accID+`", "sinceState": "x"}`, jmap.ErrorCannotCalculateChanges)
}

func TestEmailBody(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	msg := strings.ReplaceAll(`From: <other@mox.example>
Subject: body
Message-Id: <body@mox.example>
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary=outer

--outer
Content-Type: multipart/alternative; boundary=alt

--alt
Content-Type: text/plain; charset=iso-8859-1
Content-Transfer-Encoding: quoted-printable

caf=E9 is <b>fine</b>
--alt
Content-Type: text/html; charset=utf-8
Content-Language: en, nl

<p>café <b>is</b> fine</p>
--alt--
--outer
Content-Type: application/pdf; name=doc.pdf
Content-Disposition: attachment; filename="doc.pdf"
Content-Transfer-Encoding: base64
Content-ID: <doc@mox.example>

aGVsbG8=
--outer
Content-Type: text/plain; charset=x-bogus

bogus
charset
--outer--
`, "\n", "\r\n")
	m := tdeliverMsg(t, acc, "Inbox", store.Message{}, msg)
	eid := formatID(prefixEmail, m.ID)
	blob := func(partID string) string { return bodyPartBlobID(formatID(prefixBlob, m.ID), partID) }

	var resp jmap.GetResponse[map[string]any]
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+eid+`"], "properties": ["bodyStructure", "textBody", "htmlBody", "attachments", "hasAttachment", "preview", "bodyValues"], "bodyProperties": ["partId", "blobId", "type", "name", "disposition", "cid", "language"], "fetchAllBodyValues": true, "maxBodyValueBytes": 9}`, &resp)

	part := func(partID, typ string, name, disp, cid, lang any) map[string]any {
		return map[string]any{"partId": partID, "blobId": blob(partID), "type": typ, "name": name, "disposition": disp, "cid": cid, "language": lang}
	}
	plain := part("1.1", "text/plain", nil, nil, nil, nil)
	html := part("1.2", "text/html", nil, nil, nil, []any{"en", "nl"})
	pdf := part("2", "application/pdf", "doc.pdf", "attachment", "doc@mox.example", nil)
	bogus := part("3", "text/plain", nil, nil, nil, nil)
	multi := func(typ string, subParts ...any) map[string]any {
		return map[string]any{"partId": nil, "blobId": nil, "type": typ, "name": nil, "disposition": nil, "cid": nil, "language": nil, "subParts": subParts}
	}
	tcompare(t, resp.List, []map[string]any{{
		"id":            eid,
		"bodyStructure": multi("multipart/mixed", multi("multipart/alternative", plain, html), pdf, bogus),
		"textBody":      []any{plain, bogus},
		"htmlBody":      []any{html, bogus},
		"attachments":   []any{pdf},
		"hasAttachment": true,
		"preview":       "café is <b>fine</b>",
		"bodyValues": map[string]any{
			// Truncated at 9 bytes, not in the middle of the é, or in an html tag.
			"1.1": map[string]any{"value": "café is ", "isEncodingProblem": false, "isTruncated": true},
			"1.2": map[string]any{"value": "<p>café ", "isEncodingProblem": false, "isTruncated": true},
			"3":   map[string]any{"value": "bogus\ncha", "isEncodingProblem": true, "isTruncated": true},
		},
	}})

	// Only text body values, untruncated, CRLF replaced with LF. The CRLF before a boundary is part of the
	// boundary.
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+eid+`"], "properties": ["bodyValues"], "fetchTextBodyValues": true}`, &resp)
	tcompare(t, resp.List, []map[string]any{{
		"id": eid,
		"bodyValues": map[string]any{
			"1.1": map[string]any{"value": "café is <b>fine</b>", "isEncodingProblem": false, "isTruncated": false},
			"3":   map[string]any{"value": "bogus\ncharset", "isEncodingProblem": true, "isTruncated": false},
		},
	}})

	// Header properties on parts.
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+eid+`"], "properties": ["attachments"], "bodyProperties": ["size", "header:Content-Transfer-Encoding:asText", "headers"]}`, &resp)
	tcompare(t, resp.List, []map[string]any{{
		"id": eid,
		"attachments": []any{map[string]any{
			"size": float64(5),
			"header:Content-Transfer-Encoding:asText": "base64",
			"headers": []any{
				map[string]any{"name": "Content-Type", "value": " application/pdf; name=doc.pdf"},
				map[string]any{"name": "Content-Disposition", "value": ` attachment; filename="doc.pdf"`},
				map[string]any{"name": "Content-Transfer-Encoding", "value": " base64"},
				map[string]any{"name": "Content-ID", "value": " <doc@mox.example>"},
			},
		}},
	}})

	tcallErr(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": [], "bodyProperties": ["bogus"]}`, jmap.ErrorInvalidArguments)
}

// Example from the RFC for determining textBody, htmlBody and attachments.
// ../rfc/8621:2303
func TestBodyLists(t *testing.T) {
	leaf := func(id, typ, disp string) *bodyPart {
		return &bodyPart{PartID: id, Type: typ, Disposition: disp}
	}
	multi := func(typ string, subParts ...*bodyPart) *bodyPart {
		return &bodyPart{Type: typ, SubParts: subParts}
	}
	root := multi("multipart/mixed",
		leaf("A", "text/plain", "inline"),
		multi("multipart/mixed",
			multi("multipart/alternative",
				multi("multipart/mixed",
					leaf("B", "text/plain", "inline"),
					leaf("C", "image/jpeg", "inline"),
					leaf("D", "text/plain", "inline"),
				),
				multi("multipart/related",
					leaf("E", "text/html", ""),
					leaf("F", "image/jpeg", ""),
				),
			),
			leaf("G", "image/jpeg", "attachment"),
			leaf("H", "application/x-excel", ""),
			leaf("J", "message/rfc822", ""),
		),
		leaf("K", "text/plain", "inline"),
	)
	ids := func(l []*bodyPart) string {
		var s string
		for _, bp := range l {
			s += bp.PartID
		}
		return s
	}
	textBody, htmlBody, attachments := bodyLists(root)
	tcompare(t, ids(textBody), "ABCDK")
	tcompare(t, ids(htmlBody), "AEK")
	tcompare(t, ids(attachments), "CFGHJ")
}
