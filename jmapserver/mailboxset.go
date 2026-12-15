package jmapserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	"golang.org/x/text/unicode/norm"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/config"
	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

// MailboxSetRequest is the request for Mailbox/set, with an additional field.
// ../rfc/8621:847
type mailboxSetRequest struct {
	jmap.SetRequest
	OnDestroyRemoveEmails bool `json:"onDestroyRemoveEmails"`
}

// Properties of a mailbox only the server can set. They may be present in an
// update if they have the same value. ../rfc/8620:1932
var mailboxServerSetProperties = []string{"id", "totalEmails", "unreadEmails", "totalThreads", "unreadThreads", "myRights"}

// Roles that can be stored, as special-use flags. The "inbox" role is only for
// the Inbox, and cannot be changed.
var roleSpecialUse = map[string]func(su *store.SpecialUse) *bool{
	"archive": func(su *store.SpecialUse) *bool { return &su.Archive },
	"drafts":  func(su *store.SpecialUse) *bool { return &su.Draft },
	"junk":    func(su *store.SpecialUse) *bool { return &su.Junk },
	"sent":    func(su *store.SpecialUse) *bool { return &su.Sent },
	"trash":   func(su *store.SpecialUse) *bool { return &su.Trash },
}

// mailboxProps are the validated settable properties from a create or update.
type mailboxProps struct {
	hasName       bool
	name          string // Leaf name.
	hasParent     bool
	parent        *store.Mailbox // Nil for top-level.
	hasRole       bool
	role          string // Empty for null.
	hasSubscribed bool
	subscribed    bool
}

// setErrorf returns a SetError of type typ.
func setErrorf(typ string, props []string, format string, args ...any) *jmap.SetError {
	return &jmap.SetError{Type: typ, Properties: props, Description: fmt.Sprintf(format, args...)}
}

// xlookupMailbox returns a mailbox by JMAP id, which can be a reference to a
// creation id. Expunged mailboxes are not returned.
func (ar *apiRequest) xlookupMailbox(tx *bstore.Tx, id string) (store.Mailbox, bool) {
	rid, ok := ar.resolveID(id)
	if !ok {
		return store.Mailbox{}, false
	}
	mbID, ok := parseID(prefixMailbox, rid)
	if !ok {
		return store.Mailbox{}, false
	}
	mb := store.Mailbox{ID: mbID}
	if err := tx.Get(&mb); errors.Is(err, bstore.ErrAbsent) {
		return mb, false
	} else if err != nil {
		panic(fmt.Errorf("get mailbox: %v", err))
	}
	return mb, !mb.Expunged
}

// xparseMailboxProps parses the properties of a create (cur is nil) or an update
// (cur is the current mailbox).
func (ar *apiRequest) xparseMailboxProps(tx *bstore.Tx, props map[string]json.RawMessage, cur *jmap.Mailbox) (mailboxProps, *jmap.SetError) {
	var p mailboxProps
	for _, prop := range slices.Sorted(maps.Keys(props)) {
		v := props[prop]
		invalid := func(format string, args ...any) (mailboxProps, *jmap.SetError) {
			return mailboxProps{}, setErrorf(jmap.SetErrorInvalidProperties, []string{prop}, format, args...)
		}
		switch prop {
		case "name":
			if err := json.Unmarshal(v, &p.name); err != nil || isNull(v) {
				return invalid("name must be a string")
			}
			// Clients should send NFC already, we normalize instead of rejecting.
			p.name = norm.NFC.String(p.name)
			if p.name == "" {
				return invalid("name cannot be empty")
			} else if len(p.name) > maxSizeMailboxName {
				return invalid("name is longer than %d bytes", maxSizeMailboxName)
			} else if strings.Contains(p.name, "/") {
				// Slash is the hierarchy separator in mox. ../rfc/8621:496
				return invalid("name cannot contain a slash")
			}
			p.hasName = true
		case "parentId":
			p.hasParent = true
			if isNull(v) {
				break
			}
			var id string
			if err := json.Unmarshal(v, &id); err != nil {
				return invalid("parentId must be a string or null")
			}
			mb, ok := ar.xlookupMailbox(tx, id)
			if !ok {
				return invalid("parent mailbox not found")
			}
			p.parent = &mb
		case "role":
			p.hasRole = true
			if isNull(v) {
				break
			}
			if err := json.Unmarshal(v, &p.role); err != nil {
				return invalid("role must be a string or null")
			}
			if _, ok := roleSpecialUse[p.role]; !ok && p.role != "inbox" {
				return invalid("role %q not supported, only inbox, archive, drafts, junk, sent and trash", p.role)
			}
		case "sortOrder":
			var n int64
			if err := json.Unmarshal(v, &n); err != nil || n != 0 {
				return invalid("sortOrder is not stored, only 0 is allowed")
			}
		case "isSubscribed":
			if err := json.Unmarshal(v, &p.subscribed); err != nil || isNull(v) {
				return invalid("isSubscribed must be a boolean")
			}
			p.hasSubscribed = true
		default:
			if strings.Contains(prop, "/") {
				// No settable property is an object, so no deeper patches.
				return mailboxProps{}, setErrorf(jmap.SetErrorInvalidPatch, nil, "cannot patch %q", prop)
			}
			if !slices.Contains(mailboxServerSetProperties, prop) {
				return invalid("unknown property %q", prop)
			}
			if cur == nil {
				return invalid("property %q is set by the server", prop)
			}
			// Server-set properties may be present in an update if they are unchanged.
			// ../rfc/8620:1932
			curJSON := filterProperties(*cur, []string{prop})[prop]
			var a, b any
			if json.Unmarshal(v, &a) != nil || json.Unmarshal(curJSON, &b) != nil || !jsonEqual(a, b) {
				return invalid("property %q cannot be changed", prop)
			}
		}
	}
	if cur == nil && !p.hasName {
		return mailboxProps{}, setErrorf(jmap.SetErrorInvalidProperties, []string{"name"}, "name is required")
	}
	return p, nil
}

// jsonEqual compares values decoded from JSON.
func jsonEqual(a, b any) bool {
	ab, err1 := json.Marshal(a)
	bb, err2 := json.Marshal(b)
	return err1 == nil && err2 == nil && string(ab) == string(bb)
}

// xfullMailboxName returns the full mox mailbox name for a leaf name under parent.
func xfullMailboxName(parent *store.Mailbox, name string) (string, *jmap.SetError) {
	if parent != nil {
		name = parent.Name + "/" + name
	}
	nname, isInbox, err := config.CheckMailboxName(name, false)
	if isInbox {
		return "", setErrorf(jmap.SetErrorInvalidProperties, []string{"name"}, "name Inbox is reserved")
	} else if err != nil {
		return "", setErrorf(jmap.SetErrorInvalidProperties, []string{"name"}, "invalid name: %v", err)
	}
	return nname, nil
}

// xsetRole gives mailbox mb only the special-use flag for role (none for an empty
// role), and clears that flag on other mailboxes so roles stay unique, as JMAP
// requires. The caller must update mb. ../rfc/8621:519
func xsetRole(tx *bstore.Tx, mb *store.Mailbox, role string, modseq store.ModSeq) []store.Change {
	var changes []store.Change
	mb.SpecialUse = store.SpecialUse{}
	if fn, ok := roleSpecialUse[role]; ok {
		*fn(&mb.SpecialUse) = true

		q := bstore.QueryTx[store.Mailbox](tx)
		q.FilterNotEqual("ID", mb.ID)
		q.FilterEqual("Expunged", false)
		q.FilterFn(func(omb store.Mailbox) bool {
			return *fn(&omb.SpecialUse)
		})
		others, err := q.List()
		if err != nil {
			panic(fmt.Errorf("listing mailboxes with role: %v", err))
		}
		for _, omb := range others {
			*fn(&omb.SpecialUse) = false
			omb.ModSeq = modseq
			if err := tx.Update(&omb); err != nil {
				panic(fmt.Errorf("clearing special-use flag on other mailbox: %v", err))
			}
			changes = append(changes, omb.ChangeSpecialUse())
		}
	}
	mb.ModSeq = modseq
	changes = append(changes, mb.ChangeSpecialUse())
	return changes
}

// xsetSubscribed adds or removes the subscription for a mailbox. The modseq of
// the mailbox must be updated by the caller, so the JMAP state changes.
func xsetSubscribed(tx *bstore.Tx, acc *store.Account, name string, subscribe bool) []store.Change {
	if subscribe {
		changes, err := acc.SubscriptionEnsure(tx, name)
		if err != nil {
			panic(fmt.Errorf("adding subscription: %v", err))
		}
		return changes
	}
	err := tx.Delete(&store.Subscription{Name: name})
	if errors.Is(err, bstore.ErrAbsent) {
		return nil
	} else if err != nil {
		panic(fmt.Errorf("removing subscription: %v", err))
	}
	return []store.Change{store.ChangeRemoveSubscription{MailboxName: name}}
}

// createParentRef returns the creation id the parentId of a create refers to, if
// any.
func createParentRef(raw json.RawMessage) string {
	var v struct {
		ParentID *string `json:"parentId"`
	}
	if json.Unmarshal(raw, &v) != nil || v.ParentID == nil {
		return ""
	}
	cid, _ := strings.CutPrefix(*v.ParentID, "#")
	if cid == *v.ParentID {
		return ""
	}
	return cid
}

// createOrder returns the creation ids, ordered so parents referenced by
// creation id are created before their children. ../rfc/8620:1986
func createOrder(create map[string]json.RawMessage) []string {
	var order []string
	done := map[string]bool{}
	pending := slices.Sorted(maps.Keys(create))
	for len(pending) > 0 {
		var next []string
		for _, cid := range pending {
			if ref := createParentRef(create[cid]); ref != "" && create[ref] != nil && !done[ref] {
				next = append(next, cid)
				continue
			}
			order = append(order, cid)
			done[cid] = true
		}
		if len(next) == len(pending) {
			// Cycle, these will fail on their parent reference.
			return append(order, next...)
		}
		pending = next
	}
	return order
}

// methodMailboxSet implements Mailbox/set. ../rfc/8621:847
func methodMailboxSet(ar *apiRequest, args json.RawMessage) any {
	var req mailboxSetRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	xcheckSetSize(req.Create, req.Update, req.Destroy)

	resp := jmap.SetResponse{AccountID: ar.accountID}
	created := map[string]any{}
	notCreated := map[string]jmap.SetError{}
	updated := map[string]any{}
	notUpdated := map[string]jmap.SetError{}
	var destroyed []string
	notDestroyed := map[string]jmap.SetError{}

	var changes []store.Change
	ar.acc.WithWLock(func() {
		err := ar.acc.DB.Write(ar.ctx, func(tx *bstore.Tx) error {
			oldState := formatState(xmailboxState(tx))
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

			// Creates first, updates and destroys can reference them.
			for _, cid := range createOrder(req.Create) {
				var props map[string]json.RawMessage
				if err := json.Unmarshal(req.Create[cid], &props); err != nil || props == nil {
					notCreated[cid] = *setErrorf(jmap.SetErrorInvalidProperties, nil, "mailbox must be an object")
					continue
				}
				p, serr := ar.xparseMailboxProps(tx, props, nil)
				if serr != nil {
					notCreated[cid] = *serr
					continue
				}
				if p.role == "inbox" {
					notCreated[cid] = *setErrorf(jmap.SetErrorInvalidProperties, []string{"role"}, "only the Inbox has role inbox")
					continue
				}
				name, serr := xfullMailboxName(p.parent, p.name)
				if serr != nil {
					notCreated[cid] = *serr
					continue
				}
				var su store.SpecialUse
				if fn, ok := roleSpecialUse[p.role]; ok {
					*fn(&su) = true
				}
				// MailboxCreate takes the special-use flags away from other mailboxes and
				// subscribes.
				mb, l, _, exists, err := ar.acc.MailboxCreate(tx, name, su)
				if exists {
					// ../rfc/8621:495
					notCreated[cid] = *setErrorf(jmap.SetErrorInvalidProperties, []string{"name"}, "mailbox already exists")
					continue
				} else if err != nil {
					panic(fmt.Errorf("creating mailbox: %v", err))
				}
				changes = append(changes, l...)
				if p.hasSubscribed && !p.subscribed {
					changes = append(changes, xsetSubscribed(tx, ar.acc, mb.Name, false)...)
				}
				id := formatID(prefixMailbox, mb.ID)
				ar.createdIDs[cid] = id
				_, info := xmailboxInfo(tx)
				// Response has all properties, including server-set and default values.
				// ../rfc/8620:2037
				created[cid] = filterProperties(info.xjmapMailbox(tx, mb, true), mailboxProperties)
			}

			// Destroys are validated before updates, updates of destroyed mailboxes
			// fail. ../rfc/8620:1981
			destroyMailboxes := map[int64]string{}
			for _, id := range req.Destroy {
				mb, ok := ar.xlookupMailbox(tx, id)
				if !ok {
					notDestroyed[id] = jmap.SetError{Type: jmap.SetErrorNotFound}
				} else if mb.Name == "Inbox" {
					notDestroyed[id] = *setErrorf(jmap.SetErrorForbidden, nil, "Inbox cannot be removed")
				} else {
					destroyMailboxes[mb.ID] = id
				}
			}

			for _, id := range slices.Sorted(maps.Keys(req.Update)) {
				mb, ok := ar.xlookupMailbox(tx, id)
				if !ok {
					notUpdated[id] = jmap.SetError{Type: jmap.SetErrorNotFound}
					continue
				}
				if _, ok := destroyMailboxes[mb.ID]; ok {
					notUpdated[id] = jmap.SetError{Type: jmap.SetErrorWillDestroy}
					continue
				}
				_, info := xmailboxInfo(tx)
				// Thread counts require going through all messages, only needed when a client
				// sends back a whole object.
				_, hasTotal := req.Update[id]["totalThreads"]
				_, hasUnread := req.Update[id]["unreadThreads"]
				cur := info.xjmapMailbox(tx, mb, hasTotal || hasUnread)
				p, serr := ar.xparseMailboxProps(tx, req.Update[id], &cur)
				if serr != nil {
					notUpdated[id] = *serr
					continue
				}
				if serr := ar.xupdateMailbox(tx, mb, cur, p, xmodseq, &changes); serr != nil {
					notUpdated[id] = *serr
					continue
				}
				updated[id] = nil
			}

			// Destroy children before parents, by removing longest names first.
			var destroyList []store.Mailbox
			for mbID := range destroyMailboxes {
				mb := store.Mailbox{ID: mbID}
				if err := tx.Get(&mb); err != nil {
					panic(fmt.Errorf("get mailbox: %v", err))
				}
				destroyList = append(destroyList, mb)
			}
			slices.SortFunc(destroyList, func(a, b store.Mailbox) int {
				return len(b.Name) - len(a.Name)
			})
			for _, mb := range destroyList {
				id := destroyMailboxes[mb.ID]
				// Messages with \Deleted are not visible in JMAP, and not counted in Total.
				if mb.Total > 0 && !req.OnDestroyRemoveEmails {
					notDestroyed[id] = *setErrorf(jmap.SetErrorMailboxHasEmail, nil, "mailbox has emails")
					continue
				}
				l, hasChildren, err := ar.acc.MailboxDelete(ar.ctx, ar.log, tx, &mb)
				if hasChildren {
					notDestroyed[id] = *setErrorf(jmap.SetErrorMailboxHasChild, nil, "mailbox has child mailboxes")
					continue
				} else if err != nil {
					panic(fmt.Errorf("removing mailbox: %v", err))
				}
				changes = append(changes, l...)
				destroyed = append(destroyed, id)
			}

			resp.NewState = formatState(xmailboxState(tx))
			return nil
		})
		if err != nil {
			panic(fmt.Errorf("database write transaction: %w", err))
		}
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
	if len(notUpdated) > 0 {
		resp.NotUpdated = notUpdated
	}
	resp.Destroyed = destroyed
	if len(notDestroyed) > 0 {
		resp.NotDestroyed = notDestroyed
	}
	return resp
}

// xupdateMailbox applies validated properties to mailbox mb.
func (ar *apiRequest) xupdateMailbox(tx *bstore.Tx, mb store.Mailbox, cur jmap.Mailbox, p mailboxProps, xmodseq func() store.ModSeq, changes *[]store.Change) *jmap.SetError {
	isInbox := mb.Name == "Inbox"

	// Rename or move.
	parent := p.parent
	if !p.hasParent && mb.ParentID != 0 {
		parent = &store.Mailbox{ID: mb.ParentID}
		if err := tx.Get(parent); err != nil {
			panic(fmt.Errorf("get parent mailbox: %v", err))
		}
	}
	leaf := cur.Name
	if p.hasName {
		leaf = p.name
	}
	if parent != nil && (parent.ID == mb.ID || strings.HasPrefix(parent.Name, mb.Name+"/")) {
		// ../rfc/8621:513
		return setErrorf(jmap.SetErrorInvalidProperties, []string{"parentId"}, "mailbox cannot be moved into itself or its children")
	}
	var role string
	if cur.Role != nil {
		role = *cur.Role
	}
	if p.hasRole && p.role != role && (isInbox || p.role == "inbox") {
		return setErrorf(jmap.SetErrorInvalidProperties, []string{"role"}, "only the Inbox has role inbox, and it cannot be changed")
	}

	name := mb.Name
	if isInbox {
		if p.hasName && p.name != cur.Name || p.hasParent && p.parent != nil {
			return setErrorf(jmap.SetErrorForbidden, []string{"name", "parentId"}, "Inbox cannot be renamed or moved")
		}
	} else {
		var serr *jmap.SetError
		name, serr = xfullMailboxName(parent, leaf)
		if serr != nil {
			return serr
		}
	}
	if name != mb.Name {
		ms := xmodseq()
		l, _, exists, err := ar.acc.MailboxRename(tx, &mb, name, &ms)
		if exists {
			return setErrorf(jmap.SetErrorInvalidProperties, []string{"name"}, "mailbox already exists")
		} else if err != nil {
			panic(fmt.Errorf("renaming mailbox: %v", err))
		}
		*changes = append(*changes, l...)
		// In IMAP, subscriptions stay with the old name. In JMAP, isSubscribed is a
		// property of the mailbox, so we move subscriptions to the new names, also for
		// the renamed children.
		for _, c := range l {
			if rc, ok := c.(store.ChangeRenameMailbox); ok {
				if err := tx.Delete(&store.Subscription{Name: rc.OldName}); errors.Is(err, bstore.ErrAbsent) {
					continue
				} else if err != nil {
					panic(fmt.Errorf("removing subscription for old name: %v", err))
				}
				*changes = append(*changes, store.ChangeRemoveSubscription{MailboxName: rc.OldName, ListFlags: []string{`\NonExistent`}})
				*changes = append(*changes, xsetSubscribed(tx, ar.acc, rc.NewName, true)...)
			}
		}
		// Get the renamed mailbox.
		if err := tx.Get(&mb); err != nil {
			panic(fmt.Errorf("get renamed mailbox: %v", err))
		}
	}

	update := false
	if p.hasRole && p.role != role {
		*changes = append(*changes, xsetRole(tx, &mb, p.role, xmodseq())...)
		update = true
	}
	if p.hasSubscribed && p.subscribed != cur.IsSubscribed {
		*changes = append(*changes, xsetSubscribed(tx, ar.acc, mb.Name, p.subscribed)...)
		mb.ModSeq = xmodseq()
		update = true
	}
	if update {
		if err := tx.Update(&mb); err != nil {
			panic(fmt.Errorf("updating mailbox: %v", err))
		}
	}
	return nil
}
