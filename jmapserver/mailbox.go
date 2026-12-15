package jmapserver

import (
	"encoding/json"
	"fmt"
	"path"
	"slices"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

// Maximum size of mailbox names in bytes, announced in the mail capability. We
// enforce it for new names. ../rfc/8621:293
const maxSizeMailboxName = 255

var mailboxProperties = []string{"id", "name", "parentId", "role", "sortOrder", "totalEmails", "unreadEmails", "totalThreads", "unreadThreads", "myRights", "isSubscribed"}

// xmailboxState returns the current state for mailboxes: the highest modseq of
// all mailboxes, including expunged mailboxes. The modseq of a mailbox is at least
// the modseq of the latest change of a message in the mailbox, so changes in
// counts also change the state.
func xmailboxState(tx *bstore.Tx) store.ModSeq {
	mb, err := bstore.QueryTx[store.Mailbox](tx).SortDesc("ModSeq").Limit(1).Get()
	if err == bstore.ErrAbsent {
		return 0
	} else if err != nil {
		panic(fmt.Errorf("get mailbox with highest modseq: %v", err))
	}
	return mb.ModSeq
}

// mailboxRoles returns the JMAP role for mailbox ids. A mailbox can only have a
// single role, and a role can only be assigned to a single mailbox. With mox, a
// mailbox can have multiple special-use flags, and multiple mailboxes can have
// the same special-use flag. We assign roles in order of mailbox id, so older
// mailboxes win. ../rfc/8621:525
func mailboxRoles(mailboxes []store.Mailbox) map[int64]string {
	roles := map[int64]string{}
	assigned := map[string]bool{}
	for _, mb := range mailboxes {
		var l []string
		if mb.Name == "Inbox" {
			l = append(l, "inbox")
		}
		// Role names are the lower-case IMAP special-use attributes. ../rfc/8621:533
		su := mb.SpecialUse
		for _, x := range []struct {
			set  bool
			role string
		}{{su.Archive, "archive"}, {su.Draft, "drafts"}, {su.Junk, "junk"}, {su.Sent, "sent"}, {su.Trash, "trash"}} {
			if x.set {
				l = append(l, x.role)
			}
		}
		for _, role := range l {
			if !assigned[role] {
				assigned[role] = true
				roles[mb.ID] = role
				break
			}
		}
	}
	return roles
}

// xmailboxThreadCounts returns the number of threads with an email in the
// mailbox, and the number of those threads with an unread email in the mailbox.
// We use the simple definition of unread threads, not taking unread emails in
// other mailboxes or the trash into account. ../rfc/8621:583
//
// todo: keep thread counts with the mailbox, like the message counts, instead of
// calculating them on each request.
func xmailboxThreadCounts(tx *bstore.Tx, mailboxID int64) (total, unread int64) {
	threads := map[int64]bool{} // Thread id to whether it is unread.
	q := bstore.QueryTx[store.Message](tx)
	q.FilterNonzero(store.Message{MailboxID: mailboxID})
	q.FilterEqual("Expunged", false)
	q.FilterEqual("Deleted", false) // Messages with \Deleted are not visible in JMAP.
	err := q.ForEach(func(m store.Message) error {
		threads[m.ThreadID] = threads[m.ThreadID] || !m.Seen && !m.Draft
		return nil
	})
	if err != nil {
		panic(fmt.Errorf("listing messages for thread counts: %v", err))
	}
	for _, isUnread := range threads {
		total++
		if isUnread {
			unread++
		}
	}
	return
}

// mailboxInfo is account-wide information needed to represent mailboxes in JMAP.
type mailboxInfo struct {
	roles      map[int64]string
	subscribed map[string]bool
}

// xmailboxInfo returns all mailboxes, sorted by id, and the information needed to
// represent them in JMAP.
func xmailboxInfo(tx *bstore.Tx) ([]store.Mailbox, mailboxInfo) {
	// We need all mailboxes to determine roles.
	mailboxes, err := bstore.QueryTx[store.Mailbox](tx).FilterEqual("Expunged", false).SortAsc("ID").List()
	if err != nil {
		panic(fmt.Errorf("listing mailboxes: %v", err))
	}

	subscriptions, err := bstore.QueryTx[store.Subscription](tx).List()
	if err != nil {
		panic(fmt.Errorf("listing subscriptions: %v", err))
	}
	subscribed := map[string]bool{}
	for _, s := range subscriptions {
		subscribed[s.Name] = true
	}
	return mailboxes, mailboxInfo{mailboxRoles(mailboxes), subscribed}
}

// mailboxRights returns the rights for a mailbox. Personal account only, all
// rights, except that Inbox cannot be renamed or removed. ../rfc/8621:627
func mailboxRights(mb store.Mailbox) jmap.MailboxRights {
	return jmap.MailboxRights{
		MayReadItems:   true,
		MayAddItems:    true,
		MayRemoveItems: true,
		MaySetSeen:     true,
		MaySetKeywords: true,
		MayCreateChild: true,
		MayRename:      mb.Name != "Inbox",
		MayDelete:      mb.Name != "Inbox",
		MaySubmit:      true,
	}
}

// xjmapMailbox returns the JMAP representation of a mailbox. Thread counts are
// only calculated if threadCounts is set.
func (info mailboxInfo) xjmapMailbox(tx *bstore.Tx, mb store.Mailbox, threadCounts bool) jmap.Mailbox {
	jmb := jmap.Mailbox{
		ID:   formatID(prefixMailbox, mb.ID),
		Name: path.Base(mb.Name),
		// Sort order is not stored. Clients typically sort by role and name.
		SortOrder: 0,
		// todo: unreadEmails should also exclude messages with $draft. ../rfc/8621:567
		TotalEmails:  mb.Total,
		UnreadEmails: mb.Unread,
		MyRights:     mailboxRights(mb),
		IsSubscribed: info.subscribed[mb.Name],
	}
	if mb.ParentID != 0 {
		pid := formatID(prefixMailbox, mb.ParentID)
		jmb.ParentID = &pid
	}
	if role, ok := info.roles[mb.ID]; ok {
		jmb.Role = &role
	}
	if threadCounts {
		jmb.TotalThreads, jmb.UnreadThreads = xmailboxThreadCounts(tx, mb.ID)
	}
	return jmb
}

// methodMailboxGet implements Mailbox/get. ../rfc/8621:735
func methodMailboxGet(ar *apiRequest, args json.RawMessage) any {
	var req jmap.GetRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	properties := xcheckProperties(req.Properties, mailboxProperties)
	needThreadCounts := slices.Contains(properties, "totalThreads") || slices.Contains(properties, "unreadThreads")

	var ids []string
	if req.IDs != nil {
		ids = xgetIDs(req.IDs)
	}

	resp := jmap.GetResponse[map[string]json.RawMessage]{
		AccountID: ar.accountID,
		List:      []map[string]json.RawMessage{},
		NotFound:  []string{},
	}

	ar.xdbread(func(tx *bstore.Tx) {
		resp.State = formatState(xmailboxState(tx))

		mailboxes, info := xmailboxInfo(tx)
		if req.IDs == nil && len(mailboxes) > maxObjectsInGet {
			xmethodErrorf(jmap.ErrorRequestTooLarge, "too many mailboxes, max %d, request by id", maxObjectsInGet)
		}
		byID := map[int64]store.Mailbox{}
		for _, mb := range mailboxes {
			byID[mb.ID] = mb
		}

		var l []store.Mailbox
		if req.IDs == nil {
			l = mailboxes
		} else {
			for _, id := range ids {
				mbID, ok := parseID(prefixMailbox, id)
				if mb, found := byID[mbID]; ok && found {
					l = append(l, mb)
				} else {
					resp.NotFound = append(resp.NotFound, id)
				}
			}
		}

		for _, mb := range l {
			jmb := info.xjmapMailbox(tx, mb, needThreadCounts)
			resp.List = append(resp.List, filterProperties(jmb, properties))
		}
	})
	return resp
}

// methodMailboxChanges implements Mailbox/changes. ../rfc/8621:740
func methodMailboxChanges(ar *apiRequest, args json.RawMessage) any {
	req, since, limit := ar.xparseChangesRequest(args)

	var resp jmap.MailboxChangesResponse
	ar.xdbread(func(tx *bstore.Tx) {
		current := xmailboxState(tx)

		var records []changeRecord
		q := bstore.QueryTx[store.Mailbox](tx)
		q.FilterGreater("ModSeq", since)
		q.SortAsc("ModSeq")
		err := q.ForEach(func(mb store.Mailbox) error {
			records = append(records, changeRecord{mb.ID, mb.CreateSeq, mb.ModSeq, mb.Expunged})
			return nil
		})
		if err != nil {
			panic(fmt.Errorf("listing changed mailboxes: %v", err))
		}

		r := xcomputeChanges(tx, ar.acc, records, false, since, current, limit, prefixMailbox)
		resp = jmap.MailboxChangesResponse{
			ChangesResponse: jmap.ChangesResponse{
				AccountID:      ar.accountID,
				OldState:       req.SinceState,
				NewState:       formatState(r.NewState),
				HasMoreChanges: r.HasMoreChanges,
				Created:        r.Created,
				Updated:        r.Updated,
				Destroyed:      r.Destroyed,
			},
			// We don't track whether only counts changed, so null. ../rfc/8621:745
			UpdatedProperties: nil,
		}
	})
	return resp
}
