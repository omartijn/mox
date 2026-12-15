package jmapserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

const usingMail = `"using": ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:mail", "urn:ietf:params:jmap:submission", "urn:ietf:params:jmap:quota"]`

// tcall makes an API request with method calls (a JSON array) and capabilities
// core and mail, returning the method responses.
func tcall(t *testing.T, s server, methodCalls string) []jmap.Invocation {
	t.Helper()
	return tcallUsing(t, s, usingMail, methodCalls)
}

// Address used to log in for API calls in tests.
var testLoginAddress = "mjl@mox.example"

func tcallUsing(t *testing.T, s server, using, methodCalls string) []jmap.Invocation {
	t.Helper()
	body := `{` + using + `, "methodCalls": ` + methodCalls + `}`
	r := httptest.NewRequest("POST", "/api/", strings.NewReader(body))
	r.Host = "mox.example"
	r.SetBasicAuth(testLoginAddress, password)
	r.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	resp := w.Result()
	tcompare(t, resp.StatusCode, http.StatusOK)
	var jr jmap.Response
	err := json.NewDecoder(resp.Body).Decode(&jr)
	tcheckf(t, err, "decode response")
	return jr.MethodResponses
}

// tcall1 makes a single method call, and parses the response arguments into v.
func tcall1(t *testing.T, s server, method string, args string, v any) {
	t.Helper()
	l := tcall(t, s, `[["`+method+`", `+args+`, "c0"]]`)
	tcompare(t, len(l), 1)
	if l[0].Name != method {
		t.Fatalf("got response %q, expected %q: %s", l[0].Name, method, l[0].Arguments)
	}
	// Clear v, decoding into existing maps would merge.
	reflect.ValueOf(v).Elem().SetZero()
	dec := json.NewDecoder(bytes.NewReader(l[0].Arguments))
	dec.DisallowUnknownFields()
	err := dec.Decode(v)
	tcheckf(t, err, "parse response")
}

// tcallErr makes a single method call that must fail with an error of type expType.
func tcallErr(t *testing.T, s server, method string, args string, expType string) {
	t.Helper()
	l := tcall(t, s, `[["`+method+`", `+args+`, "c0"]]`)
	tcompare(t, len(l), 1)
	tcompare(t, l[0].Name, "error")
	var e jmap.MethodError
	err := json.Unmarshal(l[0].Arguments, &e)
	tcheckf(t, err, "parse error")
	tcompare(t, e.Type, expType)
}

// tupload uploads data as a blob, returning the blob id.
func tupload(t *testing.T, s server, accID, ctype, data string) string {
	t.Helper()
	r := httptest.NewRequest("POST", "/upload/"+accID+"/", strings.NewReader(data))
	r.Host = "mox.example"
	r.SetBasicAuth(testLoginAddress, password)
	r.Header.Set("Content-Type", ctype)
	w := httptest.NewRecorder()
	s.ServeHTTP(w, r)
	tcompare(t, w.Code, http.StatusCreated)
	var ur struct{ BlobID string }
	err := json.Unmarshal(w.Body.Bytes(), &ur)
	tcheckf(t, err, "parse upload response")
	return ur.BlobID
}

var tdeliverCount int

// tdeliver delivers a simple message to the mailbox, with a unique message-id.
func tdeliver(t *testing.T, acc *store.Account, mailbox string, flags store.Flags) store.Message {
	t.Helper()
	// Unique message-id, otherwise messages are in the same thread.
	tdeliverCount++
	msg := fmt.Sprintf("From: <other@mox.example>\r\nTo: <mjl@mox.example>\r\nSubject: test\r\nMessage-Id: <test%d@mox.example>\r\n\r\ntest\r\n", tdeliverCount)
	return tdeliverMsg(t, acc, mailbox, store.Message{Flags: flags}, msg)
}

// tdeliverMsg delivers msg to the mailbox, with fields from m.
func tdeliverMsg(t *testing.T, acc *store.Account, mailbox string, m store.Message, msg string) store.Message {
	t.Helper()
	acc.WithWLock(func() {
		msgFile, err := store.CreateMessageTemp(pkglog, "jmapserver-test")
		tcheckf(t, err, "create temp message")
		defer os.Remove(msgFile.Name())
		defer msgFile.Close()
		_, err = msgFile.Write([]byte(msg))
		tcheckf(t, err, "write message")
		m.Size = int64(len(msg))
		err = acc.DeliverMailbox(pkglog, mailbox, "", &m, msgFile)
		tcheckf(t, err, "deliver message")
	})
	return m
}

// tdbwrite runs fn in a write transaction with the account write lock held.
func tdbwrite(t *testing.T, acc *store.Account, fn func(tx *bstore.Tx)) {
	t.Helper()
	acc.WithWLock(func() {
		err := acc.DB.Write(ctxbg, func(tx *bstore.Tx) error {
			fn(tx)
			return nil
		})
		tcheckf(t, err, "write transaction")
	})
}

// tsetSeen marks a message as seen, updating the counts and modseq of the message
// and mailbox, like IMAP does.
func tsetSeen(t *testing.T, acc *store.Account, msgID int64) {
	t.Helper()
	tdbwrite(t, acc, func(tx *bstore.Tx) {
		m := store.Message{ID: msgID}
		err := tx.Get(&m)
		tcheckf(t, err, "get message")
		mb := store.Mailbox{ID: m.MailboxID}
		err = tx.Get(&mb)
		tcheckf(t, err, "get mailbox")
		modseq, err := acc.NextModSeq(tx)
		tcheckf(t, err, "next modseq")
		mb.Sub(m.MailboxCounts())
		m.Seen = true
		m.ModSeq = modseq
		mb.Add(m.MailboxCounts())
		mb.ModSeq = modseq
		err = tx.Update(&m)
		tcheckf(t, err, "update message")
		err = tx.Update(&mb)
		tcheckf(t, err, "update mailbox")
	})
}

func tmailboxID(t *testing.T, acc *store.Account, name string) string {
	t.Helper()
	var id string
	err := acc.DB.Read(ctxbg, func(tx *bstore.Tx) error {
		mb, err := acc.MailboxFind(tx, name)
		tcheckf(t, err, "find mailbox")
		if mb == nil {
			t.Fatalf("mailbox %q not found", name)
		}
		id = formatID(prefixMailbox, mb.ID)
		return nil
	})
	tcheckf(t, err, "read transaction")
	return id
}

func TestMailbox(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	getAll := func() (string, map[string]jmap.Mailbox) {
		t.Helper()
		var resp jmap.GetResponse[jmap.Mailbox]
		tcall1(t, s, "Mailbox/get", `{"accountId": "`+accID+`", "ids": null}`, &resp)
		tcompare(t, resp.AccountID, accID)
		tcompare(t, resp.NotFound, []string{})
		m := map[string]jmap.Mailbox{}
		for _, mb := range resp.List {
			m[mb.Name] = mb
		}
		return resp.State, m
	}

	type changes struct {
		created, updated, destroyed []string
		newState                    string
		hasMore                     bool
	}
	getChanges := func(since string, maxChanges int, exp changes) {
		t.Helper()
		var resp jmap.MailboxChangesResponse
		args := `{"accountId": "` + accID + `", "sinceState": "` + since + `"`
		if maxChanges > 0 {
			args += `, "maxChanges": ` + strconv.Itoa(maxChanges)
		}
		args += "}"
		tcall1(t, s, "Mailbox/changes", args, &resp)
		tcompare(t, resp.AccountID, accID)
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
		if resp.UpdatedProperties != nil {
			t.Fatalf("got updatedProperties %v, expected nil", resp.UpdatedProperties)
		}
	}

	// Initial mailboxes of a new account.
	state0, mailboxes := getAll()
	var names []string
	for name, mb := range mailboxes {
		names = append(names, name)
		if mb.ParentID != nil || mb.TotalEmails != 0 || mb.UnreadEmails != 0 || mb.TotalThreads != 0 || mb.UnreadThreads != 0 || !mb.IsSubscribed || !mb.MyRights.MayReadItems {
			t.Fatalf("unexpected mailbox %#v", mb)
		}
	}
	slices.Sort(names)
	tcompare(t, names, []string{"Archive", "Drafts", "Inbox", "Junk", "Sent", "Trash"})
	for name, role := range map[string]string{"Inbox": "inbox", "Archive": "archive", "Drafts": "drafts", "Junk": "junk", "Sent": "sent", "Trash": "trash"} {
		mb := mailboxes[name]
		if mb.Role == nil || *mb.Role != role {
			t.Fatalf("mailbox %q, got role %v, expected %q", name, mb.Role, role)
		}
	}
	tcompare(t, mailboxes["Inbox"].MyRights.MayDelete, false)
	tcompare(t, mailboxes["Trash"].MyRights.MayDelete, true)
	inboxID := tmailboxID(t, acc, "Inbox")
	tcompare(t, mailboxes["Inbox"].ID, inboxID)

	// No changes.
	getChanges(state0, 0, changes{newState: state0})

	// Selected properties, "id" is always included, and ids are deduplicated.
	var raw jmap.GetResponse[map[string]any]
	tcall1(t, s, "Mailbox/get", `{"accountId": "`+accID+`", "ids": ["`+inboxID+`", "`+inboxID+`", "m999", "x1", "m01", "m"], "properties": ["name"]}`, &raw)
	tcompare(t, raw.List, []map[string]any{{"id": inboxID, "name": "Inbox"}})
	tcompare(t, raw.NotFound, []string{"m999", "x1", "m01", "m"})
	tcompare(t, raw.State, state0)

	// Empty list of ids.
	tcall1(t, s, "Mailbox/get", `{"accountId": "`+accID+`", "ids": []}`, &raw)
	tcompare(t, raw.List, []map[string]any{})

	// Errors.
	tcallErr(t, s, "Mailbox/get", `{"accountId": "`+accID+`", "properties": ["bogus"]}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Mailbox/get", `{"accountId": "`+accID+`", "bogus": true}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Mailbox/get", `{"accountId": "`+accID+`", "ids": "`+inboxID+`"}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Mailbox/get", `{}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Mailbox/get", `{"accountId": "a1"}`, jmap.ErrorAccountNotFound)
	manyIDs, _ := json.Marshal(slices.Repeat([]string{"m1"}, maxObjectsInGet+1))
	tcallErr(t, s, "Mailbox/get", `{"accountId": "`+accID+`", "ids": `+string(manyIDs)+`}`, jmap.ErrorRequestTooLarge)
	tcallErr(t, s, "Mailbox/changes", `{"accountId": "`+accID+`", "sinceState": "`+state0+`", "maxChanges": 0}`, jmap.ErrorInvalidArguments)
	tcallErr(t, s, "Mailbox/changes", `{"accountId": "`+accID+`"}`, jmap.ErrorCannotCalculateChanges)
	tcallErr(t, s, "Mailbox/changes", `{"accountId": "`+accID+`", "sinceState": "bogus"}`, jmap.ErrorCannotCalculateChanges)
	tcallErr(t, s, "Mailbox/changes", `{"accountId": "`+accID+`", "sinceState": "0`+state0+`"}`, jmap.ErrorCannotCalculateChanges)
	tcallErr(t, s, "Mailbox/changes", `{"accountId": "`+accID+`", "sinceState": "999999"}`, jmap.ErrorCannotCalculateChanges) // Future state.

	// Mail methods need the mail capability.
	l := tcallUsing(t, s, `"using": ["urn:ietf:params:jmap:core"]`, `[["Mailbox/get", {"accountId": "`+accID+`"}, "c0"]]`)
	tcompare(t, l[0].Name, "error")

	// Create a/b. Parent "a" is created in the same transaction, with the same modseq.
	tdbwrite(t, acc, func(tx *bstore.Tx) {
		_, _, _, _, err := acc.MailboxCreate(tx, "a/b", store.SpecialUse{})
		tcheckf(t, err, "create mailbox")
	})
	aID := tmailboxID(t, acc, "a")
	abID := tmailboxID(t, acc, "a/b")
	state1, mailboxes := getAll()
	if state1 == state0 {
		t.Fatalf("state did not change after creating mailboxes")
	}
	tcompare(t, *mailboxes["b"].ParentID, aID)
	tcompare(t, mailboxes["a"].ParentID, (*string)(nil))
	tcompare(t, mailboxes["b"].Role, (*string)(nil))
	getChanges(state0, 0, changes{created: []string{aID, abID}, newState: state1})
	// Both created with the same modseq, cannot be split.
	tcallErr(t, s, "Mailbox/changes", `{"accountId": "`+accID+`", "sinceState": "`+state0+`", "maxChanges": 1}`, jmap.ErrorCannotCalculateChanges)

	// New mailbox with special-use trash. Mox moves the special-use flag, so the
	// role moves too, and the old trash mailbox is updated.
	trashID := tmailboxID(t, acc, "Trash")
	tdbwrite(t, acc, func(tx *bstore.Tx) {
		_, _, _, _, err := acc.MailboxCreate(tx, "Trash2", store.SpecialUse{Trash: true})
		tcheckf(t, err, "create mailbox")
	})
	trash2ID := tmailboxID(t, acc, "Trash2")
	state2, mailboxes := getAll()
	tcompare(t, *mailboxes["Trash2"].Role, "trash")
	tcompare(t, mailboxes["Trash"].Role, (*string)(nil))
	getChanges(state1, 0, changes{created: []string{trash2ID}, updated: []string{trashID}, newState: state2})

	// Intermediate states with maxChanges.
	getChanges(state0, 3, changes{created: []string{aID, abID}, newState: state1, hasMore: true})
	getChanges(state1, 3, changes{created: []string{trash2ID}, updated: []string{trashID}, newState: state2})

	// Deliver messages, counts change, mailbox is updated.
	m0 := tdeliver(t, acc, "a/b", store.Flags{})
	tdeliver(t, acc, "a/b", store.Flags{Seen: true})
	tdeliver(t, acc, "a/b", store.Flags{Deleted: true}) // Not visible in JMAP.
	state3, mailboxes := getAll()
	mb := mailboxes["b"]
	tcompare(t, []int64{mb.TotalEmails, mb.UnreadEmails, mb.TotalThreads, mb.UnreadThreads}, []int64{2, 1, 2, 1})
	getChanges(state2, 0, changes{updated: []string{abID}, newState: state3})

	// Mark as read, mailbox is updated.
	tsetSeen(t, acc, m0.ID)
	state4, mailboxes := getAll()
	mb = mailboxes["b"]
	tcompare(t, []int64{mb.TotalEmails, mb.UnreadEmails, mb.TotalThreads, mb.UnreadThreads}, []int64{2, 0, 2, 0})
	getChanges(state3, 0, changes{updated: []string{abID}, newState: state4})

	// Rename, keeps id.
	tdbwrite(t, acc, func(tx *bstore.Tx) {
		mb, err := acc.MailboxFind(tx, "Trash2")
		tcheckf(t, err, "find mailbox")
		var modseq store.ModSeq // Assigned by MailboxRename.
		_, _, _, err = acc.MailboxRename(tx, mb, "a/Trash3", &modseq)
		tcheckf(t, err, "rename mailbox")
	})
	state5, mailboxes := getAll()
	tcompare(t, mailboxes["Trash3"].ID, trash2ID)
	tcompare(t, *mailboxes["Trash3"].ParentID, aID)
	getChanges(state4, 0, changes{updated: []string{trash2ID}, newState: state5})

	// Delete mailbox with messages. Destroyed since state1. Since state0, it was
	// created and destroyed, so not returned at all.
	tdbwrite(t, acc, func(tx *bstore.Tx) {
		mb, err := acc.MailboxFind(tx, "a/b")
		tcheckf(t, err, "find mailbox")
		_, _, err = acc.MailboxDelete(ctxbg, pkglog, tx, mb)
		tcheckf(t, err, "delete mailbox")
	})
	state6, mailboxes := getAll()
	if _, ok := mailboxes["b"]; ok {
		t.Fatalf("deleted mailbox still present")
	}
	getChanges(state5, 0, changes{destroyed: []string{abID}, newState: state6})
	getChanges(state1, 0, changes{created: []string{trash2ID}, updated: []string{trashID}, destroyed: []string{abID}, newState: state6})
	getChanges(state0, 0, changes{created: []string{aID, trash2ID}, updated: []string{trashID}, newState: state6})

	// Get of deleted mailbox returns notFound.
	tcall1(t, s, "Mailbox/get", `{"accountId": "`+accID+`", "ids": ["`+abID+`"]}`, &raw)
	tcompare(t, raw.NotFound, []string{abID})

	// Back-reference from changes to get, as typically used by clients.
	l = tcall(t, s, `[
		["Mailbox/changes", {"accountId": "`+accID+`", "sinceState": "`+state4+`"}, "c0"],
		["Mailbox/get", {"accountId": "`+accID+`", "#ids": {"resultOf": "c0", "name": "Mailbox/changes", "path": "/updated"}, "properties": ["name"]}, "c1"]
	]`)
	tcompare(t, len(l), 2)
	tcompare(t, l[1].Name, "Mailbox/get")
	err = json.Unmarshal(l[1].Arguments, &raw)
	tcheckf(t, err, "parse get response")
	tcompare(t, raw.List, []map[string]any{{"id": trash2ID, "name": "Trash3"}})
}

func TestMailboxRoles(t *testing.T) {
	mailboxes := []store.Mailbox{
		{ID: 1, Name: "Inbox"},
		{ID: 2, Name: "Trash", SpecialUse: store.SpecialUse{Trash: true}},
		{ID: 3, Name: "Other", SpecialUse: store.SpecialUse{Trash: true, Junk: true}}, // Trash taken, gets junk.
		{ID: 4, Name: "Other2", SpecialUse: store.SpecialUse{Junk: true}},             // Junk taken.
	}
	tcompare(t, mailboxRoles(mailboxes), map[int64]string{1: "inbox", 2: "trash", 3: "junk"})
}

func TestIDsStates(t *testing.T) {
	tcompare(t, formatID(prefixMailbox, 12), "m12")
	for _, s := range []string{"m12", "m1"} {
		_, ok := parseID(prefixMailbox, s)
		tcompare(t, ok, true)
	}
	for _, s := range []string{"", "m", "m0", "m012", "x12", "m-1", "m+1", "m1a", "m99999999999999999999"} {
		_, ok := parseID(prefixMailbox, s)
		tcompare(t, ok, false)
	}
	tcompare(t, formatState(5), "5")
	for _, s := range []string{"", "01", "-1", "+1", "1a", "99999999999999999999"} {
		_, ok := parseState(s)
		tcompare(t, ok, false)
	}
	v, ok := parseState("0")
	tcompare(t, ok, true)
	tcompare(t, v, store.ModSeq(0))
}
