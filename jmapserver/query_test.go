package jmapserver

import (
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestSearchTerms(t *testing.T) {
	tcompare(t, searchTerms(`  Hello   "Big World" 'it\'s' "a \"q\" \\" x`), []string{"hello", "big world", "it's", `a "q" \`, "x"})
	tcompare(t, searchTerms(""), []string(nil))
	tcompare(t, searchTerms(`"unterminated phrase`), []string{"unterminated phrase"})
}

func TestEmailQuery(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	crlf := func(s string) string { return strings.ReplaceAll(s, "\n", "\r\n") }

	m1 := tdeliverMsg(t, acc, "Inbox", store.Message{Received: t0, Flags: store.Flags{Flagged: true}}, crlf(`From: Alice <alice@a.example>
To: Bob <bob@b.example>
Subject: Hello world
Date: Tue, 1 Dec 2026 09:00:00 +0000
Message-Id: <q1@a.example>

first
`))
	m2 := tdeliverMsg(t, acc, "Inbox", store.Message{Received: t0.Add(time.Hour), Flags: store.Flags{Seen: true}}, crlf(`From: Bob <bob@b.example>
To: Alice <alice@a.example>
Subject: Re: Hello world
Date: Tue, 1 Dec 2026 12:00:00 +0000
Message-Id: <q2@b.example>
In-Reply-To: <q1@a.example>

a zebra crossing
`))
	m3 := tdeliverMsg(t, acc, "Archive", store.Message{Received: t0.Add(2 * time.Hour)}, crlf(`From: carol@c.example
To: Zed <zed@z.example>
Cc: Dave <dave@d.example>
Subject: attachment
Date: Tue, 1 Dec 2026 08:00:00 +0000
Message-Id: <q3@c.example>
X-Custom: some value
MIME-Version: 1.0
Content-Type: multipart/mixed; boundary=b

--b
Content-Type: text/plain

see attached
--b
Content-Type: application/pdf
Content-Disposition: attachment; filename=x.pdf

pdf
--b--
`))
	m4 := tdeliverMsg(t, acc, "Inbox", store.Message{Received: t0.Add(3 * time.Hour)}, crlf("Subject: deleted\nMessage-Id: <q4@x.example>\n\nzebra\n"))
	testXOps.MessageFlagsAdd(ctxbg, pkglog, acc, []int64{m4.ID}, []string{`\Deleted`})

	e1, e2, e3 := formatID(prefixEmail, m1.ID), formatID(prefixEmail, m2.ID), formatID(prefixEmail, m3.ID)
	inboxID := tmailboxID(t, acc, "Inbox")
	tcompare(t, m2.ThreadID, m1.ID)

	var resp jmap.QueryResponse
	query := func(args string) jmap.QueryResponse {
		t.Helper()
		tcall1(t, s, "Email/query", `{"accountId": "`+accID+`", `+args+`}`, &resp)
		return resp
	}
	testIDs := func(args string, expIDs ...string) {
		t.Helper()
		r := query(args)
		if expIDs == nil {
			expIDs = []string{}
		}
		tcompare(t, r.IDs, expIDs)
	}
	asc := `"sort": [{"property": "receivedAt"}]`
	filter := func(f string) string {
		return `"filter": ` + f + `, ` + asc
	}

	// All visible, newest first, with total. Deleted message m4 not included.
	r := query(`"sort": [{"property": "receivedAt", "isAscending": false}], "calculateTotal": true`)
	tcompare(t, r.IDs, []string{e3, e2, e1})
	tcompare(t, *r.Total, int64(3))
	tcompare(t, r.Position, int64(0))
	tcompare(t, *r.Limit, int64(maxQueryLimit)) // We set the limit.
	tcompare(t, r.CanCalculateChanges, false)
	tcompare(t, r.QueryState != "", true)

	// Default order is by id.
	testIDs(`"filter": null`, e1, e2, e3)

	// Conditions.
	testIDs(filter(`{"inMailbox": "`+inboxID+`"}`), e1, e2)
	testIDs(filter(`{"inMailbox": "m999"}`))
	testIDs(filter(`{"inMailbox": "bogus"}`))
	testIDs(filter(`{"inMailboxOtherThan": ["`+inboxID+`"]}`), e3)
	testIDs(filter(`{"before": "2026-12-01T11:00:00Z"}`), e1)
	testIDs(filter(`{"after": "2026-12-01T11:00:00Z"}`), e2, e3)
	testIDs(filter(`{"minSize": `+strconv.FormatInt(m3.Size, 10)+`}`), e3)
	testIDs(filter(`{"maxSize": `+strconv.FormatInt(m3.Size, 10)+`}`), e1, e2)
	testIDs(filter(`{"hasKeyword": "$flagged"}`), e1)
	testIDs(filter(`{"notKeyword": "$seen"}`), e1, e3)
	testIDs(filter(`{"someInThreadHaveKeyword": "$FLAGGED"}`), e1, e2)
	testIDs(filter(`{"allInThreadHaveKeyword": "$seen"}`))
	testIDs(filter(`{"noneInThreadHaveKeyword": "$flagged"}`), e3)
	testIDs(filter(`{"hasAttachment": true}`), e3)
	testIDs(filter(`{"hasAttachment": false}`), e1, e2)
	testIDs(filter(`{"text": "ZEBRA"}`), e2)
	testIDs(filter(`{"text": "alice"}`), e1, e2) // In headers.
	testIDs(filter(`{"body": "zebra"}`), e2)
	testIDs(filter(`{"body": "alice"}`))
	testIDs(filter(`{"body": "\"zebra crossing\""}`), e2)
	testIDs(filter(`{"body": "\"crossing zebra\""}`))
	testIDs(filter(`{"body": "crossing zebra"}`), e2) // Separate terms.
	testIDs(filter(`{"subject": "hello"}`), e1, e2)
	testIDs(filter(`{"from": "alice"}`), e1)
	testIDs(filter(`{"from": "carol@c.example"}`), e3)
	testIDs(filter(`{"to": "zed"}`), e3)
	testIDs(filter(`{"cc": "dave"}`), e3)
	testIDs(filter(`{"bcc": "dave"}`))
	testIDs(filter(`{"header": ["x-custom"]}`), e3)
	testIDs(filter(`{"header": ["X-Custom", "VALUE"]}`), e3)
	testIDs(filter(`{"header": ["X-Custom", "nope"]}`))
	testIDs(filter(`{}`), e1, e2, e3)
	testIDs(filter(`{"inMailbox": "`+inboxID+`", "hasKeyword": "$seen"}`), e2)

	// Operators.
	testIDs(filter(`{"operator": "OR", "conditions": [{"from": "alice"}, {"from": "carol"}]}`), e1, e3)
	testIDs(filter(`{"operator": "AND", "conditions": [{"subject": "hello"}, {"from": "bob"}]}`), e2)
	testIDs(filter(`{"operator": "NOT", "conditions": [{"inMailbox": "`+inboxID+`"}]}`), e3)
	testIDs(filter(`{"operator": "AND", "conditions": []}`), e1, e2, e3)
	testIDs(filter(`{"operator": "OR", "conditions": []}`))

	// Sorting.
	testIDs(`"sort": [{"property": "subject"}]`, e3, e1, e2)                         // Base subject "hello world" for both e1 and e2, then by id.
	testIDs(`"sort": [{"property": "subject", "collation": "i;octet"}]`, e3, e1, e2) // Base subjects are lower case.
	testIDs(`"sort": [{"property": "from"}]`, e1, e2, e3)                            // Alice, Bob, carol@...
	testIDs(`"sort": [{"property": "to", "isAscending": false}]`, e3, e1, e2)        // Zed, then Bob and Alice.
	testIDs(`"sort": [{"property": "sentAt"}]`, e3, e1, e2)
	testIDs(`"sort": [{"property": "size", "isAscending": false}]`, e3, e2, e1)
	testIDs(`"sort": [{"property": "hasKeyword", "keyword": "$seen", "isAscending": false}]`, e2, e1, e3)
	testIDs(`"sort": [{"property": "someInThreadHaveKeyword", "keyword": "$seen", "isAscending": false}, {"property": "receivedAt", "isAscending": false}]`, e2, e1, e3)
	testIDs(`"sort": [{"property": "allInThreadHaveKeyword", "keyword": "$seen", "isAscending": false}]`, e1, e2, e3)

	// Collapsing threads keeps the first message of a thread in the list.
	testIDs(`"sort": [{"property": "receivedAt", "isAscending": false}], "collapseThreads": true`, e3, e2)

	// Windowing.
	r = query(asc + `, "position": 1, "limit": 1`)
	tcompare(t, r.IDs, []string{e2})
	tcompare(t, r.Position, int64(1))
	tcompare(t, r.Limit, (*int64)(nil))
	r = query(asc + `, "position": -1`)
	tcompare(t, r.IDs, []string{e3})
	tcompare(t, r.Position, int64(2))
	r = query(asc + `, "position": -10`)
	tcompare(t, r.IDs, []string{e1, e2, e3})
	tcompare(t, r.Position, int64(0))
	testIDs(asc + `, "position": 10`)
	r = query(asc + `, "anchor": "` + e2 + `", "anchorOffset": -1, "position": 2`)
	tcompare(t, r.IDs, []string{e1, e2, e3})
	tcompare(t, r.Position, int64(0))
	r = query(asc + `, "anchor": "` + e1 + `", "anchorOffset": -5`)
	tcompare(t, r.Position, int64(0))
	testIDs(asc + `, "anchor": "` + e3 + `", "anchorOffset": 1`)
	testIDs(asc + `, "limit": 0`)

	// Errors.
	tcallErr(t, s, "Email/query", `{"accountId": "`+accID+`", "anchor": "e999"}`, jmap.ErrorAnchorNotFound)
	tcallErr(t, s, "Email/query", `{"accountId": "`+accID+`", "limit": -1}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Email/query", `{"accountId": "`+accID+`", "sort": [{"property": "bogus"}]}`, jmap.ErrorUnsupportedSort)
	tcallErr(t, s, "Email/query", `{"accountId": "`+accID+`", "sort": [{"property": "subject", "collation": "bogus"}]}`, jmap.ErrorUnsupportedSort)
	tcallErr(t, s, "Email/query", `{"accountId": "`+accID+`", "sort": [{"property": "hasKeyword"}]}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Email/query", `{"accountId": "`+accID+`", "filter": {"bogus": true}}`, jmap.ErrorUnsupportedFilter)
	tcallErr(t, s, "Email/query", `{"accountId": "`+accID+`", "filter": {"operator": "XOR", "conditions": []}}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Email/query", `{"accountId": "`+accID+`", "filter": {"before": "yesterday"}}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Email/query", `{"accountId": "`+accID+`", "filter": {"header": []}}`, jmap.ErrorInvalidArguments)
	deep := strings.Repeat(`{"operator": "NOT", "conditions": [`, maxFilterDepth+2) + `{}` + strings.Repeat(`]}`, maxFilterDepth+2)
	tcallErr(t, s, "Email/query", `{"accountId": "`+accID+`", "filter": `+deep+`}`, jmap.ErrorUnsupportedFilter)
	tcallErr(t, s, "Email/queryChanges", `{"accountId": "`+accID+`", "sinceQueryState": "1"}`, jmap.ErrorCannotCalculateChanges)
}
