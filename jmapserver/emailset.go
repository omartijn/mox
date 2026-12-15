package jmapserver

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"slices"
	"strings"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
	"github.com/mjl-/mox/webops"
)

// xops for changing messages. Errors are internal errors, we validate requests
// before calling these functions.
var xops = webops.XOps{
	DBWrite: func(ctx context.Context, acc *store.Account, fn func(tx *bstore.Tx)) {
		err := acc.DB.Write(ctx, func(tx *bstore.Tx) error {
			fn(tx)
			return nil
		})
		if err != nil {
			panic(fmt.Errorf("database write transaction: %w", err))
		}
	},
	Checkf: func(ctx context.Context, err error, format string, args ...any) {
		if err != nil {
			panic(fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), err))
		}
	},
	Checkuserf: func(ctx context.Context, err error, format string, args ...any) {
		if err != nil {
			panic(fmt.Errorf("%s: %w", fmt.Sprintf(format, args...), err))
		}
	},
}

// Keywords that are flags in mox.
var keywordFlags = map[string]func(f *store.Flags) *bool{
	"$seen":      func(f *store.Flags) *bool { return &f.Seen },
	"$answered":  func(f *store.Flags) *bool { return &f.Answered },
	"$flagged":   func(f *store.Flags) *bool { return &f.Flagged },
	"$draft":     func(f *store.Flags) *bool { return &f.Draft },
	"$forwarded": func(f *store.Flags) *bool { return &f.Forwarded },
	"$junk":      func(f *store.Flags) *bool { return &f.Junk },
	"$notjunk":   func(f *store.Flags) *bool { return &f.Notjunk },
	"$phishing":  func(f *store.Flags) *bool { return &f.Phishing },
	"$mdnsent":   func(f *store.Flags) *bool { return &f.MDNSent },
}

// checkKeyword checks a keyword, which must already be lower case.
// ../rfc/8621:1379
func checkKeyword(kw string) error {
	if len(kw) > 255 {
		return errors.New("keyword too long")
	}
	if _, ok := keywordFlags[kw]; ok {
		return nil
	}
	return store.CheckKeyword(kw)
}

// parseKeywords checks keywords from a request, which must have true as value,
// returning them in lower case.
func parseKeywords(m map[string]bool) (map[string]bool, error) {
	kws := map[string]bool{}
	for kw, b := range m {
		if !b {
			return nil, errors.New("values in keywords must be true")
		}
		kw = strings.ToLower(kw)
		if err := checkKeyword(kw); err != nil {
			return nil, fmt.Errorf("invalid keyword %q: %v", kw, err)
		}
		kws[kw] = true
	}
	return kws, nil
}

// flagsKeywords returns the flags and other keywords for a set of keywords. The
// Deleted flag is kept from orig, it cannot be set through JMAP.
func flagsKeywords(orig store.Flags, kws map[string]bool) (store.Flags, []string) {
	flags := store.Flags{Deleted: orig.Deleted}
	var keywords []string
	for kw := range kws {
		if fn, ok := keywordFlags[kw]; ok {
			*fn(&flags) = true
		} else {
			keywords = append(keywords, kw)
		}
	}
	slices.Sort(keywords)
	return flags, keywords
}

// unescapePointer unescapes a JSON pointer reference token. ../rfc/6901:142
func unescapePointer(s string) string {
	return strings.ReplaceAll(strings.ReplaceAll(s, "~1", "/"), "~0", "~")
}

// resolveID returns the id, with a reference to a creation id ("#" prefix)
// resolved. ../rfc/8620:1986
func (ar *apiRequest) resolveID(id string) (string, bool) {
	if cid, ok := strings.CutPrefix(id, "#"); ok {
		rid, ok := ar.createdIDs[cid]
		return rid, ok
	}
	return id, true
}

// Properties of an email that cannot be changed.
var emailImmutableProperties = []string{"id", "blobId", "threadId", "size", "receivedAt", "headers", "messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt", "bodyStructure", "bodyValues", "textBody", "htmlBody", "attachments", "hasAttachment", "preview"}

// emailUpdate is a validated update to an email.
type emailUpdate struct {
	m         store.Message
	flags     store.Flags
	keywords  []string
	mailboxID int64
}

// xparseEmailPatch parses and validates a patch for a message. Returns a SetError
// for invalid patches.
func (ar *apiRequest) xparseEmailPatch(tx *bstore.Tx, m store.Message, patch map[string]json.RawMessage) (emailUpdate, *jmap.SetError) {
	setErr := func(typ string, props []string, format string, args ...any) (emailUpdate, *jmap.SetError) {
		return emailUpdate{}, &jmap.SetError{Type: typ, Properties: props, Description: fmt.Sprintf(format, args...)}
	}

	// Paths cannot be prefixes of each other. ../rfc/8620:1918
	paths := slices.Sorted(maps.Keys(patch))
	for i := 1; i < len(paths); i++ {
		if strings.HasPrefix(paths[i], paths[i-1]+"/") {
			return setErr(jmap.SetErrorInvalidPatch, nil, "patch path %q is prefix of %q", paths[i-1], paths[i])
		}
	}

	kws := emailKeywords(m)
	mailboxes := map[string]bool{formatID(prefixMailbox, m.MailboxID): true}

	for _, path := range paths {
		v := patch[path]
		prop, sub, hasSub := strings.Cut(path, "/")
		switch prop {
		case "keywords", "mailboxIds":
			target := kws
			if prop == "mailboxIds" {
				target = mailboxes
			}
			if !hasSub {
				var nm map[string]bool
				if err := json.Unmarshal(v, &nm); err != nil || nm == nil {
					return setErr(jmap.SetErrorInvalidProperties, []string{prop}, "%s must be an object", prop)
				}
				clear(target)
				for k, b := range nm {
					if !b {
						return setErr(jmap.SetErrorInvalidProperties, []string{prop}, "values in %s must be true", prop)
					}
					if prop == "keywords" {
						k = strings.ToLower(k)
					}
					target[k] = true
				}
				continue
			}
			if strings.Contains(sub, "/") {
				return setErr(jmap.SetErrorInvalidPatch, nil, "path %q too deep", path)
			}
			key := unescapePointer(sub)
			if prop == "keywords" {
				key = strings.ToLower(key)
			}
			if isTrue(v) {
				target[key] = true
			} else if isNull(v) {
				delete(target, key)
			} else {
				return setErr(jmap.SetErrorInvalidPatch, nil, "value for %q must be true or null", path)
			}
		default:
			if slices.Contains(emailImmutableProperties, prop) {
				// Immutable properties may be present if they have the same value. We don't
				// compare, clients don't send them in practice. ../rfc/8620:1932
				return setErr(jmap.SetErrorInvalidProperties, []string{prop}, "property %q cannot be changed", prop)
			}
			return setErr(jmap.SetErrorInvalidProperties, []string{prop}, "unknown property %q", prop)
		}
	}

	for kw := range kws {
		if err := checkKeyword(kw); err != nil {
			return setErr(jmap.SetErrorInvalidProperties, []string{"keywords"}, "invalid keyword %q: %v", kw, err)
		}
	}

	// In mox, a message is in exactly one mailbox. ../rfc/8621:2947
	if len(mailboxes) > 1 {
		return setErr(jmap.SetErrorTooManyMailboxes, []string{"mailboxIds"}, "message can only be in a single mailbox")
	} else if len(mailboxes) == 0 {
		return setErr(jmap.SetErrorInvalidProperties, []string{"mailboxIds"}, "message must be in a mailbox")
	}
	var mbID int64
	for id := range mailboxes {
		rid, ok := ar.resolveID(id)
		if ok {
			mbID, ok = parseID(prefixMailbox, rid)
		}
		if ok {
			mb := store.Mailbox{ID: mbID}
			err := tx.Get(&mb)
			if errors.Is(err, bstore.ErrAbsent) || err == nil && mb.Expunged {
				ok = false
			} else if err != nil {
				panic(fmt.Errorf("get mailbox: %v", err))
			}
		}
		if !ok {
			return setErr(jmap.SetErrorInvalidProperties, []string{"mailboxIds"}, "unknown mailbox %q", id)
		}
	}

	flags, keywords := flagsKeywords(m.Flags, kws)
	return emailUpdate{m, flags, keywords, mbID}, nil
}

// xapplyFlags sets the flags and keywords of a message, updating the mailbox
// counts and keywords.
func (ar *apiRequest) xapplyFlags(tx *bstore.Tx, u emailUpdate, modseq store.ModSeq) (store.Message, []store.Change) {
	m := u.m
	if m.Flags == u.flags && slices.Equal(m.Keywords, u.keywords) {
		return m, nil
	}

	mb := store.Mailbox{ID: m.MailboxID}
	err := tx.Get(&mb)
	if err != nil {
		panic(fmt.Errorf("get mailbox: %v", err))
	}
	origmb := mb

	mb.Sub(m.MailboxCounts())
	oflags := m.Flags
	m.Flags = u.flags
	m.Keywords = u.keywords
	mb.Add(m.MailboxCounts())
	mb.Keywords, _ = store.MergeKeywords(mb.Keywords, m.Keywords)
	mb.ModSeq = modseq
	m.ModSeq = modseq
	if err := tx.Update(&m); err != nil {
		panic(fmt.Errorf("update message: %v", err))
	}
	if err := tx.Update(&mb); err != nil {
		panic(fmt.Errorf("update mailbox: %v", err))
	}

	changes := []store.Change{m.ChangeFlags(oflags, mb)}
	if mb.MailboxCounts != origmb.MailboxCounts {
		changes = append(changes, mb.ChangeCounts())
	}
	if mb.KeywordsChanged(origmb) {
		changes = append(changes, mb.ChangeKeywords())
	}
	return m, changes
}

// methodEmailSet implements Email/set. ../rfc/8621:2816
func methodEmailSet(ar *apiRequest, args json.RawMessage) any {
	var req jmap.SetRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	xcheckSetSize(req.Create, req.Update, req.Destroy)

	resp := jmap.SetResponse{AccountID: ar.accountID}
	notCreated := map[string]jmap.SetError{}
	notUpdated := map[string]jmap.SetError{}
	notDestroyed := map[string]jmap.SetError{}
	updated := map[string]any{}
	var destroyed []string

	created := map[string]any{}

	// Compose messages to create before getting the lock and starting the
	// transaction.
	creates := map[string]*emailCreate{}
	defer func() {
		for _, ec := range creates {
			store.CloseRemoveTempFile(ar.log, ec.file, "composed message")
		}
	}()
	for _, cid := range slices.Sorted(maps.Keys(req.Create)) {
		ec, serr := ar.xcomposeEmail(req.Create[cid])
		if serr != nil {
			notCreated[cid] = *serr
		} else {
			creates[cid] = ec
		}
	}

	// Lookup a visible message.
	xmessage := func(tx *bstore.Tx, id string) (store.Message, bool) {
		rid, ok := ar.resolveID(id)
		if !ok {
			return store.Message{}, false
		}
		msgID, ok := parseID(prefixEmail, rid)
		if !ok {
			return store.Message{}, false
		}
		m := store.Message{ID: msgID}
		err := tx.Get(&m)
		if errors.Is(err, bstore.ErrAbsent) {
			return m, false
		} else if err != nil {
			panic(fmt.Errorf("get message: %v", err))
		}
		return m, messageVisible(m)
	}

	var changes []store.Change
	// Hard links for moved messages, to remove if the transaction fails.
	var cleanupIDs []int64
	defer func() {
		for _, id := range cleanupIDs {
			p := ar.acc.MessagePath(id)
			err := os.Remove(p)
			ar.log.Check(err, "removing message file after failure", slog.String("path", p))
		}
	}()
	ar.acc.WithWLock(func() {
		err := ar.acc.DB.Write(ar.ctx, func(tx *bstore.Tx) error {
			oldState := formatState(xemailState(tx))
			resp.OldState = &oldState
			// ../rfc/8620:1874
			if req.IfInState != nil && *req.IfInState != oldState {
				xmethodErrorf(jmap.ErrorStateMismatch, "state is %s", oldState)
			}

			var modseq store.ModSeq
			xmodseq := func() store.ModSeq {
				if modseq == 0 {
					var err error
					modseq, err = ar.acc.NextModSeq(tx)
					if err != nil {
						panic(fmt.Errorf("next modseq: %v", err))
					}
				}
				return modseq
			}

			// Creates first, updates and destroys can reference them. ../rfc/8620:1986
			for _, cid := range slices.Sorted(maps.Keys(creates)) {
				ec := creates[cid]
				m, l, serr := ar.xaddEmail(tx, ec, xmodseq())
				if serr != nil {
					notCreated[cid] = *serr
					continue
				}
				cleanupIDs = append(cleanupIDs, m.ID)
				changes = append(changes, l...)
				id := formatID(prefixEmail, m.ID)
				ar.createdIDs[cid] = id
				// ../rfc/8621:2928
				created[cid] = map[string]any{
					"id":       id,
					"blobId":   formatID(prefixBlob, m.ID),
					"threadId": formatID(prefixThread, m.ThreadID),
					"size":     m.Size,
				}
			}

			// Validate destroys first, so we can skip updates to destroyed messages.
			var destroyIDs []int64
			destroyMsgIDs := map[int64]bool{}
			for _, id := range req.Destroy {
				m, ok := xmessage(tx, id)
				if !ok {
					notDestroyed[id] = jmap.SetError{Type: jmap.SetErrorNotFound}
					continue
				}
				if destroyMsgIDs[m.ID] {
					continue
				}
				destroyMsgIDs[m.ID] = true
				destroyIDs = append(destroyIDs, m.ID)
				destroyed = append(destroyed, id)
			}

			// Updates, in sorted order to be deterministic.
			var retrain []store.Message
			moves := map[int64][]int64{} // Destination mailbox to message ids.
			for _, id := range slices.Sorted(maps.Keys(req.Update)) {
				m, ok := xmessage(tx, id)
				if !ok {
					notUpdated[id] = jmap.SetError{Type: jmap.SetErrorNotFound}
					continue
				}
				if destroyMsgIDs[m.ID] {
					// ../rfc/8620:1981
					notUpdated[id] = jmap.SetError{Type: jmap.SetErrorWillDestroy}
					continue
				}
				u, serr := ar.xparseEmailPatch(tx, m, req.Update[id])
				if serr != nil {
					notUpdated[id] = *serr
					continue
				}
				if u.flags != m.Flags || !slices.Equal(u.keywords, m.Keywords) {
					nm, l := ar.xapplyFlags(tx, u, xmodseq())
					changes = append(changes, l...)
					retrain = append(retrain, nm)
				}
				if u.mailboxID != m.MailboxID {
					moves[u.mailboxID] = append(moves[u.mailboxID], m.ID)
				}
				updated[id] = nil
			}

			if len(retrain) > 0 {
				err := ar.acc.RetrainMessages(ar.ctx, ar.log, tx, retrain)
				if err != nil {
					panic(fmt.Errorf("retraining messages: %v", err))
				}
			}

			for _, mbID := range slices.Sorted(maps.Keys(moves)) {
				mbDst := store.Mailbox{ID: mbID}
				if err := tx.Get(&mbDst); err != nil {
					panic(fmt.Errorf("get destination mailbox: %v", err))
				}
				ms := xmodseq()
				ids, l := xops.MessageMoveTx(ar.ctx, ar.log, ar.acc, tx, moves[mbID], mbDst, &ms, false)
				cleanupIDs = append(cleanupIDs, ids...)
				changes = append(changes, l...)
			}

			if len(destroyIDs) > 0 {
				ms := xmodseq()
				l := xops.MessageDeleteTx(ar.ctx, ar.log, tx, ar.acc, destroyIDs, &ms)
				changes = append(changes, l...)
			}

			resp.NewState = formatState(xemailState(tx))
			return nil
		})
		if err != nil {
			panic(fmt.Errorf("database write transaction: %w", err))
		}
		cleanupIDs = nil
		store.BroadcastChanges(ar.acc, changes)
	})

	if len(created) > 0 {
		resp.Created = created
	}
	if len(notCreated) > 0 {
		resp.NotCreated = notCreated
	}
	if len(updated) > 0 {
		resp.Updated = updated
	}
	resp.Destroyed = destroyed
	if len(notUpdated) > 0 {
		resp.NotUpdated = notUpdated
	}
	if len(notDestroyed) > 0 {
		resp.NotDestroyed = notDestroyed
	}
	return resp
}

// xaddEmail adds a composed message to its mailbox.
func (ar *apiRequest) xaddEmail(tx *bstore.Tx, ec *emailCreate, modseq store.ModSeq) (store.Message, []store.Change, *jmap.SetError) {
	setErr := func(typ string, props []string, format string, args ...any) (store.Message, []store.Change, *jmap.SetError) {
		return store.Message{}, nil, &jmap.SetError{Type: typ, Properties: props, Description: fmt.Sprintf(format, args...)}
	}

	// In mox, a message is in exactly one mailbox.
	var mbIDs []string
	for id, b := range ec.mailboxIDs {
		if !b {
			return setErr(jmap.SetErrorInvalidProperties, []string{"mailboxIds"}, "values in mailboxIds must be true")
		}
		mbIDs = append(mbIDs, id)
	}
	if len(mbIDs) > 1 {
		return setErr(jmap.SetErrorTooManyMailboxes, []string{"mailboxIds"}, "message can only be in a single mailbox")
	} else if len(mbIDs) == 0 {
		return setErr(jmap.SetErrorInvalidProperties, []string{"mailboxIds"}, "message must be in a mailbox")
	}
	var mb store.Mailbox
	rid, ok := ar.resolveID(mbIDs[0])
	if ok {
		mb.ID, ok = parseID(prefixMailbox, rid)
	}
	if ok {
		err := tx.Get(&mb)
		if errors.Is(err, bstore.ErrAbsent) || err == nil && mb.Expunged {
			ok = false
		} else if err != nil {
			panic(fmt.Errorf("get mailbox: %v", err))
		}
	}
	if !ok {
		return setErr(jmap.SetErrorInvalidProperties, []string{"mailboxIds"}, "unknown mailbox %q", mbIDs[0])
	}

	origmb := mb
	m := store.Message{
		MailboxID:     mb.ID,
		MailboxOrigID: mb.ID,
		CreateSeq:     modseq,
		ModSeq:        modseq,
		Received:      ec.received,
		Flags:         ec.flags,
		Keywords:      ec.keywords,
		Size:          ec.size,
	}
	err := ar.acc.MessageAdd(ar.log, tx, &mb, &m, ec.file, store.AddOpts{})
	if errors.Is(err, store.ErrOverQuota) {
		return setErr(jmap.SetErrorOverQuota, nil, "%v", err)
	} else if err != nil {
		panic(fmt.Errorf("adding message: %v", err))
	}
	if err := tx.Update(&mb); err != nil {
		panic(fmt.Errorf("updating mailbox: %v", err))
	}
	changes := []store.Change{m.ChangeAddUID(mb), mb.ChangeCounts()}
	if mb.KeywordsChanged(origmb) {
		changes = append(changes, mb.ChangeKeywords())
	}
	return m, changes, nil
}
