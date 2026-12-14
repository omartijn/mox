package jmapserver

import (
	"testing"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestEmailSet(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	m1 := tdeliver(t, acc, "Inbox", store.Flags{})
	m2 := tdeliver(t, acc, "Inbox", store.Flags{Flagged: true})
	m3 := tdeliver(t, acc, "Inbox", store.Flags{})
	e1, e2, e3 := formatID(prefixEmail, m1.ID), formatID(prefixEmail, m2.ID), formatID(prefixEmail, m3.ID)
	inboxID, archiveID, trashID := tmailboxID(t, acc, "Inbox"), tmailboxID(t, acc, "Archive"), tmailboxID(t, acc, "Trash")

	var resp jmap.SetResponse
	set := func(args string) jmap.SetResponse {
		t.Helper()
		tcall1(t, s, "Email/set", `{"accountId": "`+accID+`", `+args+`}`, &resp)
		return resp
	}
	var getResp jmap.GetResponse[map[string]any]
	get := func(id string) map[string]any {
		t.Helper()
		tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+id+`"], "properties": ["keywords", "mailboxIds"]}`, &getResp)
		tcompare(t, len(getResp.List), 1)
		return getResp.List[0]
	}
	mbcounts := func(name string) store.MailboxCounts {
		t.Helper()
		var mb *store.Mailbox
		err := acc.DB.Read(ctxbg, func(tx *bstore.Tx) error {
			var err error
			mb, err = acc.MailboxFind(tx, name)
			return err
		})
		tcheckf(t, err, "find mailbox")
		return mb.MailboxCounts
	}
	emailState := func() string {
		t.Helper()
		var resp jmap.GetResponse[map[string]any]
		tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": []}`, &resp)
		return resp.State
	}

	state0 := emailState()

	// Patch keywords: add $seen and a custom keyword, upper case is lowered.
	r := set(`"update": {"` + e1 + `": {"keywords/$seen": true, "keywords/Custom": true}}`)
	tcompare(t, *r.OldState, state0)
	tcompare(t, r.Updated, map[string]any{e1: nil})
	tcompare(t, r.NotUpdated, map[string]jmap.SetError(nil))
	tcompare(t, get(e1), map[string]any{"id": e1, "keywords": map[string]any{"$seen": true, "custom": true}, "mailboxIds": map[string]any{inboxID: true}})
	tcompare(t, mbcounts("Inbox"), store.MailboxCounts{Total: 3, Unread: 2, Unseen: 2, Size: m1.Size + m2.Size + m3.Size})
	state1 := r.NewState
	tcompare(t, state1 != state0, true)
	tchanges(t, s, "Email/changes", state0, 0, testChanges{updated: []string{e1}, newState: state1})

	// Remove a keyword with null, replace keywords of another message entirely.
	r = set(`"update": {"` + e1 + `": {"keywords/custom": null}, "` + e2 + `": {"keywords": {"$answered": true}}}`)
	tcompare(t, r.Updated, map[string]any{e1: nil, e2: nil})
	tcompare(t, get(e1)["keywords"], map[string]any{"$seen": true})
	tcompare(t, get(e2)["keywords"], map[string]any{"$answered": true}) // $flagged removed.

	// Removing a keyword that isn't present is a no-op, does not change state.
	stateBefore := r.NewState
	r = set(`"update": {"` + e3 + `": {"keywords/bogus": null}}`)
	tcompare(t, r.Updated, map[string]any{e3: nil})
	tcompare(t, r.NewState, stateBefore)

	// Move with patch: remove inbox, add archive.
	r = set(`"update": {"` + e1 + `": {"mailboxIds/` + inboxID + `": null, "mailboxIds/` + archiveID + `": true}}`)
	tcompare(t, r.Updated, map[string]any{e1: nil})
	tcompare(t, get(e1), map[string]any{"id": e1, "keywords": map[string]any{"$seen": true}, "mailboxIds": map[string]any{archiveID: true}})
	tcompare(t, mbcounts("Archive").Total, int64(1))
	tcompare(t, mbcounts("Inbox").Total, int64(2))
	stateMoved := r.NewState

	// Move with full value, and keyword change in the same update, atomically.
	set(`"update": {"` + e2 + `": {"mailboxIds": {"` + trashID + `": true}, "keywords/$seen": true}}`)
	tcompare(t, get(e2), map[string]any{"id": e2, "keywords": map[string]any{"$answered": true, "$seen": true}, "mailboxIds": map[string]any{trashID: true}})
	tcompare(t, mbcounts("Trash"), store.MailboxCounts{Total: 1, Size: m2.Size})

	// Moved messages are updated, not created/destroyed.
	tchanges(t, s, "Email/changes", stateMoved, 0, testChanges{updated: []string{e2}, newState: emailState()})

	// Errors for updates.
	r = set(`"update": {
		"e999": {"keywords/$seen": true},
		"` + e3 + `": {"mailboxIds": {"` + inboxID + `": true, "` + archiveID + `": true}}
	}`)
	tcompare(t, r.Updated, map[string]any(nil))
	tcompare(t, r.NotUpdated["e999"].Type, jmap.SetErrorNotFound)
	tcompare(t, r.NotUpdated[e3].Type, jmap.SetErrorTooManyMailboxes)
	testUpdateErr := func(patch, expType string) {
		t.Helper()
		rr := set(`"update": {"` + e3 + `": ` + patch + `}`)
		tcompare(t, rr.NotUpdated[e3].Type, expType)
	}
	testUpdateErr(`{"mailboxIds": {}}`, jmap.SetErrorInvalidProperties)
	testUpdateErr(`{"mailboxIds": {"m999": true}}`, jmap.SetErrorInvalidProperties)
	testUpdateErr(`{"mailboxIds/m999": true}`, jmap.SetErrorTooManyMailboxes)
	testUpdateErr(`{"keywords": {"a": false}}`, jmap.SetErrorInvalidProperties)
	testUpdateErr(`{"keywords": ["a"]}`, jmap.SetErrorInvalidProperties)
	testUpdateErr(`{"keywords/a(b": true}`, jmap.SetErrorInvalidProperties)
	testUpdateErr(`{"keywords/a": false}`, jmap.SetErrorInvalidPatch)
	testUpdateErr(`{"keywords/a/b": true}`, jmap.SetErrorInvalidPatch)
	testUpdateErr(`{"keywords": {}, "keywords/a": true}`, jmap.SetErrorInvalidPatch)
	testUpdateErr(`{"subject": "x"}`, jmap.SetErrorInvalidProperties)
	testUpdateErr(`{"bogus": "x"}`, jmap.SetErrorInvalidProperties)
	// Nothing changed by the failed updates.
	tcompare(t, get(e3), map[string]any{"id": e3, "keywords": map[string]any{}, "mailboxIds": map[string]any{inboxID: true}})

	// State mismatch.
	tcallErr(t, s, "Email/set", `{"accountId": "`+accID+`", "ifInState": "1", "update": {"`+e3+`": {"keywords/$seen": true}}}`, jmap.ErrorStateMismatch)
	tcompare(t, get(e3)["keywords"], map[string]any{})
	cur := emailState()
	r = set(`"ifInState": "` + cur + `", "update": {"` + e3 + `": {"keywords/$seen": true}}`)
	tcompare(t, r.Updated, map[string]any{e3: nil})

	// Destroy, with an update to the same message that is skipped.
	stateBeforeDestroy := r.NewState
	r = set(`"update": {"` + e1 + `": {"keywords/$flagged": true}}, "destroy": ["` + e1 + `", "e999"]`)
	tcompare(t, r.Destroyed, []string{e1})
	tcompare(t, r.NotUpdated[e1].Type, jmap.SetErrorWillDestroy)
	tcompare(t, r.NotDestroyed["e999"].Type, jmap.SetErrorNotFound)
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+e1+`"], "properties": ["id"]}`, &getResp)
	tcompare(t, getResp.NotFound, []string{e1})
	tcompare(t, mbcounts("Archive").Total, int64(0))
	tchanges(t, s, "Email/changes", stateBeforeDestroy, 0, testChanges{destroyed: []string{e1}, newState: r.NewState})

	// Create not yet implemented.
	r = set(`"create": {"c1": {}}`)
	tcompare(t, r.NotCreated["c1"].Type, jmap.SetErrorForbidden)

	// Too many objects.
	ids := `"e1"`
	for range maxObjectsInSet {
		ids += `, "e1"`
	}
	tcallErr(t, s, "Email/set", `{"accountId": "`+accID+`", "destroy": [`+ids+`]}`, jmap.ErrorRequestTooLarge)
}
