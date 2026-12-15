package jmapserver

import (
	"strings"
	"testing"
	"time"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestEmailImport(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	inboxID, archiveID := tmailboxID(t, acc, "Inbox"), tmailboxID(t, acc, "Archive")

	var resp emailImportResponse
	importEmails := func(args string) emailImportResponse {
		t.Helper()
		tcall1(t, s, "Email/import", `{"accountId": "`+accID+`", `+args+`}`, &resp)
		return resp
	}
	get := func(id string) map[string]any {
		t.Helper()
		var getResp jmap.GetResponse[map[string]any]
		tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+id+`"], "properties": ["subject", "mailboxIds", "keywords", "receivedAt", "size"]}`, &getResp)
		tcompare(t, len(getResp.List), 1)
		return getResp.List[0]
	}

	// Message with bare newlines, as is common for .eml files, and a Received header.
	msg := "Received: from a.example by b.example; Mon, 1 Jun 2026 10:00:00 +0200\nReceived: from older.example; Sun, 31 May 2026 10:00:00 +0200\nSubject: imported\nMessage-Id: <imp1@mox.example>\n\nbody\n"
	blob1 := tupload(t, s, accID, "message/rfc822", msg)

	importEmails(`"emails": {"a": {"blobId": "` + blob1 + `", "mailboxIds": {"` + archiveID + `": true}, "keywords": {"$Seen": true, "custom": true}}}`)
	tcompare(t, resp.NotCreated == nil, true)
	c := resp.Created["a"].(map[string]any)
	id := c["id"].(string)
	crlfSize := float64(len(strings.ReplaceAll(msg, "\n", "\r\n")))
	tcompare(t, c["size"], crlfSize)
	tcompare(t, c["blobId"] != blob1, true)
	e := get(id)
	tcompare(t, e["subject"], "imported")
	tcompare(t, e["mailboxIds"], map[string]any{archiveID: true})
	tcompare(t, e["keywords"], map[string]any{"$seen": true, "custom": true})
	tcompare(t, e["receivedAt"], "2026-06-01T08:00:00Z")
	tcompare(t, e["size"], crlfSize)

	// Explicit receivedAt, and without Received header the current time.
	blob2 := tupload(t, s, accID, "message/rfc822", "Subject: no received\r\n\r\nbody\r\n")
	state := resp.NewState
	importEmails(`"ifInState": "` + state + `", "emails": {"b": {"blobId": "` + blob2 + `", "mailboxIds": {"` + inboxID + `": true}, "receivedAt": "2020-01-02T03:04:05Z"}, "c": {"blobId": "` + blob2 + `", "mailboxIds": {"` + inboxID + `": true}}}`)
	tcompare(t, *resp.OldState, state)
	tcompare(t, resp.NotCreated == nil, true)
	tcompare(t, get(resp.Created["b"].(map[string]any)["id"].(string))["receivedAt"], "2020-01-02T03:04:05Z")
	received, err := time.Parse(time.RFC3339, get(resp.Created["c"].(map[string]any)["id"].(string))["receivedAt"].(string))
	tcheckf(t, err, "parse receivedAt")
	if time.Since(received) > time.Minute {
		t.Fatalf("receivedAt %v not close to now", received)
	}

	// Import an attached message, through the blob id of the attachment.
	outer := "Subject: outer\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: text/plain\r\n\r\nsee attached\r\n--x\r\nContent-Type: message/rfc822\r\n\r\nSubject: attached\r\nMessage-Id: <att@mox.example>\r\n\r\nattached body\r\n--x--\r\n"
	mouter := tdeliverMsg(t, acc, "Inbox", store.Message{}, outer)
	var getResp jmap.GetResponse[map[string]any]
	tcall1(t, s, "Email/get", `{"accountId": "`+accID+`", "ids": ["`+formatID(prefixEmail, mouter.ID)+`"], "properties": ["attachments"]}`, &getResp)
	attBlob := getResp.List[0]["attachments"].([]any)[0].(map[string]any)["blobId"].(string)
	importEmails(`"emails": {"d": {"blobId": "` + attBlob + `", "mailboxIds": {"` + inboxID + `": true}}}`)
	tcompare(t, resp.NotCreated == nil, true)
	tcompare(t, get(resp.Created["d"].(map[string]any)["id"].(string))["subject"], "attached")

	// Errors.
	empty := tupload(t, s, accID, "message/rfc822", "no header, just text")
	importEmails(`"emails": {
		"notfound": {"blobId": "u00000000000000000000000000000000", "mailboxIds": {"` + inboxID + `": true}},
		"nomailbox": {"blobId": "` + blob1 + `", "mailboxIds": {}},
		"badmailbox": {"blobId": "` + blob1 + `", "mailboxIds": {"m999": true}},
		"twomailboxes": {"blobId": "` + blob1 + `", "mailboxIds": {"` + inboxID + `": true, "` + archiveID + `": true}},
		"badkeyword": {"blobId": "` + blob1 + `", "mailboxIds": {"` + inboxID + `": true}, "keywords": {"$seen": false}},
		"baddate": {"blobId": "` + blob1 + `", "mailboxIds": {"` + inboxID + `": true}, "receivedAt": "2020-01-02T03:04:05+01:00"},
		"unknown": {"blobId": "` + blob1 + `", "mailboxIds": {"` + inboxID + `": true}, "bogus": 1},
		"invalid": {"blobId": "` + empty + `", "mailboxIds": {"` + inboxID + `": true}}
	}`)
	tcompare(t, resp.Created == nil, true)
	exp := map[string]string{
		"notfound":     jmap.SetErrorInvalidProperties,
		"nomailbox":    jmap.SetErrorInvalidProperties,
		"badmailbox":   jmap.SetErrorInvalidProperties,
		"twomailboxes": jmap.SetErrorTooManyMailboxes,
		"badkeyword":   jmap.SetErrorInvalidProperties,
		"baddate":      jmap.SetErrorInvalidProperties,
		"unknown":      jmap.SetErrorInvalidProperties,
		"invalid":      jmap.SetErrorInvalidEmail,
	}
	tcompare(t, len(resp.NotCreated), len(exp))
	for cid, typ := range exp {
		tcompare(t, resp.NotCreated[cid].Type, typ)
	}

	tcallErr(t, s, "Email/import", `{"accountId": "`+accID+`", "ifInState": "`+state+`", "emails": {}}`, jmap.ErrorStateMismatch)
}
