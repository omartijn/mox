package jmapserver

import (
	"fmt"
	"slices"
	"testing"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

// TestEmailQueryChanges simulates clients that keep query results cached and
// update them with Email/queryChanges, checking the updated results match a new
// Email/query after each change.
func TestEmailQueryChanges(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	inboxID, trashID := tmailboxID(t, acc, "Inbox"), tmailboxID(t, acc, "Trash")

	queries := []string{
		`"filter": {"inMailbox": "` + inboxID + `"}, "sort": [{"property": "receivedAt", "isAscending": false}]`,
		`"filter": {"inMailbox": "` + inboxID + `"}, "sort": [{"property": "receivedAt", "isAscending": false}], "collapseThreads": true`,
		`"filter": {"inMailbox": "` + inboxID + `", "notKeyword": "$seen"}, "sort": [{"property": "receivedAt"}]`,
		`"sort": [{"property": "someInThreadHaveKeyword", "keyword": "$flagged", "isAscending": false}, {"property": "receivedAt"}], "collapseThreads": true`,
		`"filter": {"operator": "NOT", "conditions": [{"inMailbox": "` + trashID + `"}]}, "sort": [{"property": "subject"}]`,
	}

	query := func(q string) jmap.QueryResponse {
		t.Helper()
		var resp jmap.QueryResponse
		tcall1(t, s, "Email/query", `{"accountId": "`+accID+`", `+q+`}`, &resp)
		return resp
	}

	type cached struct {
		ids   []string
		state string
	}
	caches := make([]cached, len(queries))
	for i, q := range queries {
		r := query(q)
		caches[i] = cached{r.IDs, r.QueryState}
	}

	// update applies query changes to the caches, and compares with fresh results.
	update := func(step string) {
		t.Helper()
		for i, q := range queries {
			c := &caches[i]
			var resp jmap.QueryChangesResponse
			tcall1(t, s, "Email/queryChanges", `{"accountId": "`+accID+`", "sinceQueryState": "`+c.state+`", "calculateTotal": true, `+q+`}`, &resp)
			tcompare(t, resp.OldQueryState, c.state)
			// Splice out removed ids, splice in added ids in order. ../rfc/8620:2714
			ids := slices.DeleteFunc(c.ids, func(id string) bool { return slices.Contains(resp.Removed, id) })
			for j, a := range resp.Added {
				if j > 0 && a.Index <= resp.Added[j-1].Index {
					t.Fatalf("%s, query %d: added not sorted by index: %v", step, i, resp.Added)
				}
				ids = slices.Insert(ids, int(a.Index), a.ID)
			}
			fresh := query(q)
			if !slices.Equal(ids, fresh.IDs) {
				t.Fatalf("%s, query %d: updated results %v, expected %v (removed %v, added %v)", step, i, ids, fresh.IDs, resp.Removed, resp.Added)
			}
			tcompare(t, *resp.Total, int64(len(fresh.IDs)))
			tcompare(t, resp.NewQueryState, fresh.QueryState)
			c.ids, c.state = ids, resp.NewQueryState
		}
	}

	deliver := func(mailbox, subject, extraHeader string) store.Message {
		t.Helper()
		tdeliverCount++
		msg := fmt.Sprintf("Subject: %s\r\nMessage-Id: <qc%d@mox.example>\r\n%s\r\nbody\r\n", subject, tdeliverCount, extraHeader)
		return tdeliverMsg(t, acc, mailbox, store.Message{}, msg)
	}
	id := func(m store.Message) string { return formatID(prefixEmail, m.ID) }

	// No changes.
	update("initial")

	m1 := deliver("Inbox", "a", "")
	m2 := deliver("Inbox", "Re: a", fmt.Sprintf("In-Reply-To: <qc%d@mox.example>\r\n", tdeliverCount))
	m3 := deliver("Inbox", "c", "")
	tcompare(t, m1.ThreadID, m2.ThreadID)
	update("deliveries")

	testXOps.MessageFlagsAdd(ctxbg, pkglog, acc, []int64{m1.ID}, []string{`\Seen`})
	update("seen")

	testXOps.MessageFlagsAdd(ctxbg, pkglog, acc, []int64{m2.ID}, []string{`\Flagged`})
	update("flagged in thread")

	testXOps.MessageMove(ctxbg, pkglog, acc, []int64{m2.ID}, "Archive", 0, false)
	update("move out")

	// A new message in another mailbox did not exist at the old state, so it is not
	// in removed.
	state := caches[0].state
	m4 := deliver("Archive", "d", "")
	update("delivery elsewhere")
	var resp jmap.QueryChangesResponse
	tcall1(t, s, "Email/queryChanges", `{"accountId": "`+accID+`", "sinceQueryState": "`+state+`", `+queries[0]+`}`, &resp)
	tcompare(t, resp.Removed, []string{})
	tcompare(t, resp.Added, []jmap.AddedItem{})

	testXOps.MessageMove(ctxbg, pkglog, acc, []int64{m2.ID, m4.ID}, "Inbox", 0, false)
	update("move in")

	testXOps.MessageDelete(ctxbg, pkglog, acc, []int64{m3.ID})
	update("delete")

	testXOps.MessageMove(ctxbg, pkglog, acc, []int64{m1.ID}, "Trash", 0, false)
	update("to trash")

	testXOps.MessageFlagsAdd(ctxbg, pkglog, acc, []int64{m4.ID}, []string{`\Deleted`})
	update("deleted flag")

	// Several changes at once.
	state = caches[0].state
	m5 := deliver("Inbox", "e", "")
	testXOps.MessageFlagsClear(ctxbg, pkglog, acc, []int64{m2.ID}, []string{`\Flagged`})
	update("multiple")

	// Too many changes, and errors.
	tcall1(t, s, "Email/queryChanges", `{"accountId": "`+accID+`", "sinceQueryState": "`+state+`", "maxChanges": 10, `+queries[0]+`}`, &resp)
	tcompare(t, slices.Contains(resp.Removed, id(m2)), true)
	tcompare(t, slices.ContainsFunc(resp.Added, func(a jmap.AddedItem) bool { return a.ID == id(m5) }), true)
	tcompare(t, resp.Total == nil, true)
	tcallErr(t, s, "Email/queryChanges", `{"accountId": "`+accID+`", "sinceQueryState": "`+state+`", "maxChanges": 1, `+queries[0]+`}`, jmap.ErrorTooManyChanges)
	tcallErr(t, s, "Email/queryChanges", `{"accountId": "`+accID+`", "sinceQueryState": "x"}`, jmap.ErrorCannotCalculateChanges)
	tcallErr(t, s, "Email/queryChanges", `{"accountId": "`+accID+`", "sinceQueryState": "999999"}`, jmap.ErrorCannotCalculateChanges)
}
