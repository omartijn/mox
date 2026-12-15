package jmapserver

import (
	"strings"
	"testing"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestMailboxQuery(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	// Besides the default mailboxes Inbox, Archive, Drafts, Junk, Sent and Trash.
	var setResp jmap.SetResponse
	tcall1(t, s, "Mailbox/set", `{"accountId": "`+accID+`", "create": {
		"a": {"name": "a"},
		"B": {"name": "B"},
		"z": {"name": "z", "parentId": "#B"},
		"c": {"name": "c", "parentId": "#B", "isSubscribed": false},
		"x": {"name": "x", "parentId": "#a"}
	}}`, &setResp)
	tcompare(t, setResp.NotCreated == nil, true)
	bID := setResp.Created["B"].(map[string]any)["id"].(string)

	var getResp jmap.GetResponse[jmap.Mailbox]
	tcall1(t, s, "Mailbox/get", `{"accountId": "`+accID+`", "ids": null, "properties": ["name"]}`, &getResp)
	names := map[string]string{}
	for _, mb := range getResp.List {
		names[mb.ID] = mb.Name
	}

	var resp jmap.QueryResponse
	query := func(args string, expNames string) {
		t.Helper()
		tcall1(t, s, "Mailbox/query", `{"accountId": "`+accID+`"`+args+`}`, &resp)
		var l []string
		for _, id := range resp.IDs {
			l = append(l, names[id])
		}
		tcompare(t, strings.Join(l, " "), expNames)
	}

	const byName = `, "sort": [{"property": "name"}]`
	query(byName, "a Archive B c Drafts Inbox Junk Sent Trash x z")
	query(`, "sort": [{"property": "name", "isAscending": false}]`, "z x Trash Sent Junk Inbox Drafts c B Archive a")
	query(`, "sort": [{"property": "sortOrder"}, {"property": "name", "collation": "i;octet"}]`, "Archive B Drafts Inbox Junk Sent Trash a c x z")
	query(byName+`, "sortAsTree": true`, "a x Archive B c z Drafts Inbox Junk Sent Trash")

	query(byName+`, "filter": {"parentId": "`+bID+`"}`, "c z")
	query(byName+`, "filter": {"parentId": "m999"}`, "")
	query(byName+`, "filter": {"parentId": null, "hasAnyRole": false}`, "a B")
	query(byName+`, "filter": {"role": "trash"}`, "Trash")
	query(byName+`, "filter": {"role": null, "parentId": null}`, "a B")
	query(byName+`, "filter": {"hasAnyRole": true}`, "Archive Drafts Inbox Junk Sent Trash")
	query(byName+`, "filter": {"name": "AR"}`, "Archive")
	query(byName+`, "filter": {"isSubscribed": false}`, "c")
	query(byName+`, "filter": {"operator": "OR", "conditions": [{"name": "x"}, {"role": "inbox"}]}`, "Inbox x")

	// Children of a mailbox that doesn't match are excluded with filterAsTree.
	notB := `, "filter": {"operator": "NOT", "conditions": [{"name": "B", "parentId": null, "hasAnyRole": false}]}`
	query(byName+notB, "a Archive c Drafts Inbox Junk Sent Trash x z")
	query(byName+notB+`, "filterAsTree": true`, "a Archive Drafts Inbox Junk Sent Trash x")
	query(byName+notB+`, "filterAsTree": true, "sortAsTree": true`, "a x Archive Drafts Inbox Junk Sent Trash")

	// Windowing.
	query(byName+`, "position": 2, "limit": 2, "calculateTotal": true`, "B c")
	tcompare(t, resp.Position, int64(2))
	tcompare(t, *resp.Total, int64(11))
	query(byName+`, "anchor": "`+bID+`", "anchorOffset": -1, "limit": 2`, "Archive B")
	tcompare(t, resp.Position, int64(1))
	query(byName+`, "position": -2`, "x z")

	tcallErr(t, s, "Mailbox/query", `{"accountId": "`+accID+`", "sort": [{"property": "totalEmails"}]}`, jmap.ErrorUnsupportedSort)
	tcallErr(t, s, "Mailbox/query", `{"accountId": "`+accID+`", "filter": {"bogus": true}}`, jmap.ErrorUnsupportedFilter)
	tcallErr(t, s, "Mailbox/query", `{"accountId": "`+accID+`", "anchor": "m999"}`, jmap.ErrorAnchorNotFound)
	tcallErr(t, s, "Mailbox/queryChanges", `{"accountId": "`+accID+`", "sinceQueryState": "`+resp.QueryState+`"}`, jmap.ErrorCannotCalculateChanges)
}
