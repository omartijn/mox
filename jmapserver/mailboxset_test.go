package jmapserver

import (
	"slices"
	"testing"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestMailboxSet(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	var resp jmap.SetResponse
	set := func(args string) jmap.SetResponse {
		t.Helper()
		tcall1(t, s, "Mailbox/set", `{"accountId": "`+accID+`", `+args+`}`, &resp)
		return resp
	}
	// All mailboxes by name.
	mailboxes := func() (string, map[string]jmap.Mailbox) {
		t.Helper()
		var resp jmap.GetResponse[jmap.Mailbox]
		tcall1(t, s, "Mailbox/get", `{"accountId": "`+accID+`", "ids": null}`, &resp)
		byName := map[string]jmap.Mailbox{}
		for _, mb := range resp.List {
			name := mb.Name
			for p := mb.ParentID; p != nil; {
				var parent jmap.Mailbox
				for _, x := range resp.List {
					if x.ID == *p {
						parent = x
					}
				}
				name = parent.Name + "/" + name
				p = parent.ParentID
			}
			byName[name] = mb
		}
		return resp.State, byName
	}
	setErrType := func(m map[string]jmap.SetError, id, expType string) {
		t.Helper()
		e, ok := m[id]
		if !ok {
			t.Fatalf("no error for %q, errors %v", id, m)
		}
		tcompare(t, e.Type, expType)
	}
	role := func(mb jmap.Mailbox) string {
		if mb.Role == nil {
			return ""
		}
		return *mb.Role
	}

	state0, mbs := mailboxes()
	inboxID, trashID := mbs["Inbox"].ID, mbs["Trash"].ID

	// Create a mailbox, and a child that references it by creation id. The child's
	// creation id sorts first, so creates must be ordered by dependency.
	set(`"create": {"b": {"name": "Projects"}, "a": {"name": "Mox", "parentId": "#b", "isSubscribed": false}}`)
	tcompare(t, resp.NotCreated == nil, true)
	tcompare(t, *resp.OldState, state0)
	tcompare(t, resp.NewState != state0, true)
	projectsID := resp.Created["b"].(map[string]any)["id"].(string)
	moxID := resp.Created["a"].(map[string]any)["id"].(string)
	tcompare(t, resp.Created["b"].(map[string]any)["isSubscribed"], true)
	tcompare(t, resp.Created["a"].(map[string]any)["parentId"], projectsID)
	tcompare(t, resp.Created["a"].(map[string]any)["totalEmails"], 0.0)

	_, mbs = mailboxes()
	tcompare(t, mbs["Projects/Mox"].ID, moxID)
	tcompare(t, mbs["Projects/Mox"].IsSubscribed, false)
	tcompare(t, mbs["Projects"].IsSubscribed, true)

	// Creating with a role takes the role from the mailbox that had it.
	set(`"create": {"c": {"name": "Sent2", "role": "sent"}}`)
	sent2ID := resp.Created["c"].(map[string]any)["id"].(string)
	_, mbs = mailboxes()
	tcompare(t, role(mbs["Sent2"]), "sent")
	tcompare(t, role(mbs["Sent"]), "")

	// Invalid creates.
	set(`"create": {
		"slash": {"name": "a/b"},
		"empty": {"name": ""},
		"noname": {},
		"dup": {"name": "Projects"},
		"inbox": {"name": "inbox"},
		"roleinbox": {"name": "x", "role": "inbox"},
		"badrole": {"name": "x", "role": "flagged"},
		"serverset": {"name": "x", "totalEmails": 0},
		"sortorder": {"name": "x", "sortOrder": 1},
		"badparent": {"name": "x", "parentId": "m999"},
		"badref": {"name": "x", "parentId": "#nope"},
		"unknown": {"name": "x", "bogus": true},
		"notobject": "x"
	}`)
	tcompare(t, len(resp.NotCreated), 13)
	tcompare(t, resp.Created == nil, true)
	for _, cid := range []string{"slash", "empty", "noname", "dup", "inbox", "roleinbox", "badrole", "serverset", "sortorder", "badparent", "badref", "unknown", "notobject"} {
		setErrType(resp.NotCreated, cid, jmap.SetErrorInvalidProperties)
	}
	tcompare(t, resp.NotCreated["dup"].Properties, []string{"name"})

	// A mailbox with sortOrder 0 can be created.
	set(`"create": {"z": {"name": "Zero", "sortOrder": 0, "parentId": null}}`)
	zeroID := resp.Created["z"].(map[string]any)["id"].(string)

	// Rename and move under another parent, children move along.
	set(`"update": {"` + projectsID + `": {"name": "Work", "parentId": "` + zeroID + `"}}`)
	tcompare(t, resp.NotUpdated == nil, true)
	tcompare(t, len(resp.Updated), 1)
	_, mbs = mailboxes()
	tcompare(t, mbs["Zero/Work"].ID, projectsID)
	tcompare(t, mbs["Zero/Work/Mox"].ID, moxID)
	tcompare(t, mbs["Zero/Work"].IsSubscribed, true) // Subscription moves with rename.

	// Move back to the top level.
	set(`"update": {"` + projectsID + `": {"parentId": null}}`)
	_, mbs = mailboxes()
	tcompare(t, mbs["Work/Mox"].ID, moxID)

	// Set role, and subscription.
	set(`"update": {"` + zeroID + `": {"role": "trash", "isSubscribed": false}}`)
	tcompare(t, resp.NotUpdated == nil, true)
	_, mbs = mailboxes()
	tcompare(t, role(mbs["Zero"]), "trash")
	tcompare(t, role(mbs["Trash"]), "")
	tcompare(t, mbs["Zero"].IsSubscribed, false)

	// Clear role.
	set(`"update": {"` + zeroID + `": {"role": null}}`)
	_, mbs = mailboxes()
	tcompare(t, role(mbs["Zero"]), "")

	// Changing only the subscription changes the state, and the mailbox shows up as
	// updated.
	state1, _ := mailboxes()
	set(`"update": {"` + moxID + `": {"isSubscribed": true}}`)
	var chresp jmap.MailboxChangesResponse
	tcall1(t, s, "Mailbox/changes", `{"accountId": "`+accID+`", "sinceState": "`+state1+`"}`, &chresp)
	tcompare(t, chresp.Updated, []string{moxID})

	// A whole object can be sent back as patch, with unchanged server-set properties.
	set(`"update": {"` + moxID + `": {"id": "` + moxID + `", "totalEmails": 0, "unreadEmails": 0, "totalThreads": 0, "unreadThreads": 0, "sortOrder": 0, "myRights": {"mayReadItems": true, "mayAddItems": true, "mayRemoveItems": true, "maySetSeen": true, "maySetKeywords": true, "mayCreateChild": true, "mayRename": true, "mayDelete": true, "maySubmit": true}}}`)
	tcompare(t, resp.NotUpdated == nil, true)

	// Invalid updates.
	set(`"update": {
		"` + inboxID + `": {"name": "Other"},
		"` + projectsID + `": {"parentId": "` + moxID + `"},
		"` + moxID + `": {"name": "Sent2", "parentId": null},
		"` + sent2ID + `": {"totalEmails": 1},
		"` + zeroID + `": {"myRights/mayDelete": false},
		"` + trashID + `": {"role": "inbox"},
		"m999": {"name": "x"}
	}`)
	setErrType(resp.NotUpdated, inboxID, jmap.SetErrorForbidden)
	setErrType(resp.NotUpdated, projectsID, jmap.SetErrorInvalidProperties)
	setErrType(resp.NotUpdated, moxID, jmap.SetErrorInvalidProperties)
	setErrType(resp.NotUpdated, sent2ID, jmap.SetErrorInvalidProperties)
	setErrType(resp.NotUpdated, zeroID, jmap.SetErrorInvalidPatch)
	setErrType(resp.NotUpdated, trashID, jmap.SetErrorInvalidProperties)
	setErrType(resp.NotUpdated, "m999", jmap.SetErrorNotFound)
	tcompare(t, resp.Updated == nil, true)

	// Inbox can be subscribed to, and keeps its role.
	set(`"update": {"` + inboxID + `": {"isSubscribed": true, "role": "inbox"}}`)
	tcompare(t, resp.NotUpdated == nil, true)

	// Destroy errors.
	tdeliver(t, acc, "Work/Mox", store.Flags{})
	set(`"destroy": ["` + inboxID + `", "` + projectsID + `", "` + moxID + `", "m999"], "update": {"` + moxID + `": {"name": "x"}}`)
	setErrType(resp.NotDestroyed, inboxID, jmap.SetErrorForbidden)
	setErrType(resp.NotDestroyed, projectsID, jmap.SetErrorMailboxHasChild)
	setErrType(resp.NotDestroyed, moxID, jmap.SetErrorMailboxHasEmail)
	setErrType(resp.NotDestroyed, "m999", jmap.SetErrorNotFound)
	setErrType(resp.NotUpdated, moxID, jmap.SetErrorWillDestroy)
	tcompare(t, resp.Destroyed == nil, true)

	// Destroying a parent and its child, with emails.
	set(`"destroy": ["` + projectsID + `", "` + moxID + `"], "onDestroyRemoveEmails": true`)
	tcompare(t, resp.NotDestroyed == nil, true)
	// Order is not significant, children are removed first.
	tcompare(t, slices.Sorted(slices.Values(resp.Destroyed)), slices.Sorted(slices.Values([]string{projectsID, moxID})))
	_, mbs = mailboxes()
	_, ok := mbs["Work"]
	tcompare(t, ok, false)
	var emails jmap.QueryResponse
	tcall1(t, s, "Email/query", `{"accountId": "`+accID+`"}`, &emails)
	tcompare(t, emails.IDs, []string{})

	// Mismatching state.
	tcallErr(t, s, "Mailbox/set", `{"accountId": "`+accID+`", "ifInState": "`+state0+`", "destroy": ["`+zeroID+`"]}`, jmap.ErrorStateMismatch)

	// Mailboxes created and destroyed since a state are not in the changes.
	var chresp2 jmap.MailboxChangesResponse
	tcall1(t, s, "Mailbox/changes", `{"accountId": "`+accID+`", "sinceState": "`+state0+`"}`, &chresp2)
	tcompare(t, chresp2.Destroyed, []string{})
}
