package jmapserver

import (
	"bytes"
	"cmp"
	"encoding/json"
	"slices"
	"strings"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

// mailboxFilter is a parsed filter for Mailbox/query, either an operator with
// conditions, or a single condition.
type mailboxFilter struct {
	Operator   string
	Conditions []*mailboxFilter
	Cond       *mailboxCondition
}

// mailboxCondition is a FilterCondition for Mailbox/query. Nil fields are
// absent. ../rfc/8621:780
type mailboxCondition struct {
	ParentID     json.RawMessage `json:"parentId"` // Id or null.
	Name         *string         `json:"name"`
	Role         json.RawMessage `json:"role"` // String or null.
	HasAnyRole   *bool           `json:"hasAnyRole"`
	IsSubscribed *bool           `json:"isSubscribed"`

	// Prepared from the fields above. A null value for a pointer field is the same
	// as absent, but not for parentId and role, so we keep the raw values.
	hasParentID bool
	parentID    int64 // 0 for top-level, -1 for unknown, matching nothing.
	hasRole     bool
	role        string // Empty for null.
	nameKey     string
}

// xparseMailboxFilter parses a filter. A null filter returns nil.
func xparseMailboxFilter(raw json.RawMessage, depth int) *mailboxFilter {
	if len(raw) == 0 || string(raw) == "null" {
		return nil
	}
	if depth > maxFilterDepth {
		xmethodErrorf(jmap.ErrorUnsupportedFilter, "filter nested too deeply, max %d", maxFilterDepth)
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		xmethodErrorf(jmap.ErrorInvalidArguments, "parsing filter: %v", err)
	}
	if _, ok := obj["operator"]; ok {
		var op struct {
			Operator   string            `json:"operator"`
			Conditions []json.RawMessage `json:"conditions"`
		}
		xparseArgs(raw, &op)
		switch op.Operator {
		case "AND", "OR", "NOT":
		default:
			xmethodErrorf(jmap.ErrorInvalidArguments, "unknown filter operator %q", op.Operator)
		}
		f := &mailboxFilter{Operator: op.Operator}
		for _, c := range op.Conditions {
			sub := xparseMailboxFilter(c, depth+1)
			if sub == nil {
				xmethodErrorf(jmap.ErrorInvalidArguments, "null filter condition")
			}
			f.Conditions = append(f.Conditions, sub)
		}
		return f
	}

	var c mailboxCondition
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		xmethodErrorf(jmap.ErrorUnsupportedFilter, "parsing filter condition: %v", err)
	}
	c.hasParentID = c.ParentID != nil
	if c.hasParentID && !isNull(c.ParentID) {
		var id string
		if err := json.Unmarshal(c.ParentID, &id); err != nil {
			xmethodErrorf(jmap.ErrorInvalidArguments, "parentId must be an id or null")
		}
		var ok bool
		if c.parentID, ok = parseID(prefixMailbox, id); !ok {
			c.parentID = -1
		}
	}
	c.hasRole = c.Role != nil
	if c.hasRole && !isNull(c.Role) {
		if err := json.Unmarshal(c.Role, &c.role); err != nil {
			xmethodErrorf(jmap.ErrorInvalidArguments, "role must be a string or null")
		}
	}
	if c.Name != nil {
		c.nameKey = collationKey("", *c.Name)
	}
	return &mailboxFilter{Cond: &c}
}

// match returns whether a mailbox matches the filter. A nil filter matches all.
func (f *mailboxFilter) match(mb store.Mailbox, role string, subscribed bool) bool {
	if f == nil {
		return true
	}
	if f.Cond != nil {
		c := f.Cond
		return (!c.hasParentID || mb.ParentID == c.parentID) &&
			(c.Name == nil || strings.Contains(collationKey("", mailboxLeafName(mb)), c.nameKey)) &&
			(!c.hasRole || role == c.role) &&
			(c.HasAnyRole == nil || (role != "") == *c.HasAnyRole) &&
			(c.IsSubscribed == nil || subscribed == *c.IsSubscribed)
	}
	switch f.Operator {
	case "AND":
		for _, sub := range f.Conditions {
			if !sub.match(mb, role, subscribed) {
				return false
			}
		}
		return true
	case "OR":
		for _, sub := range f.Conditions {
			if sub.match(mb, role, subscribed) {
				return true
			}
		}
		return false
	default: // NOT
		for _, sub := range f.Conditions {
			if sub.match(mb, role, subscribed) {
				return false
			}
		}
		return true
	}
}

// mailboxLeafName returns the name of a mailbox without its parents.
func mailboxLeafName(mb store.Mailbox) string {
	return mb.Name[strings.LastIndex(mb.Name, "/")+1:]
}

// xcheckMailboxSort checks the sort is supported. ../rfc/8621:820
func xcheckMailboxSort(sort []jmap.Comparator) {
	for _, c := range sort {
		if c.Property != "name" && c.Property != "sortOrder" {
			xmethodErrorf(jmap.ErrorUnsupportedSort, "cannot sort on %q", c.Property)
		}
		if c.Collation != "" && !slices.Contains(collationAlgorithms, c.Collation) {
			xmethodErrorf(jmap.ErrorUnsupportedSort, "unknown collation %q", c.Collation)
		}
	}
}

// compareMailboxes compares mailboxes with the sort comparators, and by id for
// equal keys.
func compareMailboxes(sort []jmap.Comparator, a, b store.Mailbox) int {
	for _, c := range sort {
		// sortOrder is always 0, it is not stored.
		if c.Property != "name" {
			continue
		}
		r := strings.Compare(collationKey(c.Collation, mailboxLeafName(a)), collationKey(c.Collation, mailboxLeafName(b)))
		if r != 0 {
			if c.IsAscending != nil && !*c.IsAscending {
				r = -r
			}
			return r
		}
	}
	// Stable order for equal keys. ../rfc/8620:2402
	return cmp.Compare(a.ID, b.ID)
}

// mailboxQueryRequest is the request for Mailbox/query, with additional fields.
// ../rfc/8621:752
type mailboxQueryRequest struct {
	jmap.QueryRequest
	SortAsTree   bool `json:"sortAsTree"`
	FilterAsTree bool `json:"filterAsTree"`
}

// methodMailboxQuery implements Mailbox/query. ../rfc/8621:752
func methodMailboxQuery(ar *apiRequest, args json.RawMessage) any {
	var req mailboxQueryRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	filter := xparseMailboxFilter(req.Filter, 0)
	xcheckMailboxSort(req.Sort)
	if req.Limit != nil && *req.Limit < 0 {
		xmethodErrorf(jmap.ErrorInvalidArguments, "limit must be >= 0")
	}

	resp := jmap.QueryResponse{AccountID: ar.accountID, IDs: []string{}}
	var ids []int64
	ar.xdbread(func(tx *bstore.Tx) {
		resp.QueryState = formatState(xmailboxState(tx))

		mailboxes, info := xmailboxInfo(tx)
		byID := map[int64]store.Mailbox{}
		children := map[int64][]store.Mailbox{} // Parent id, 0 for top-level.
		for _, mb := range mailboxes {
			byID[mb.ID] = mb
			children[mb.ParentID] = append(children[mb.ParentID], mb)
		}

		matches := map[int64]bool{}
		for _, mb := range mailboxes {
			matches[mb.ID] = filter.match(mb, info.roles[mb.ID], info.subscribed[mb.Name])
		}
		// With filterAsTree, a mailbox only matches if its ancestors match too.
		// ../rfc/8621:777
		included := func(mb store.Mailbox) bool {
			if !matches[mb.ID] {
				return false
			}
			for req.FilterAsTree && mb.ParentID != 0 {
				mb = byID[mb.ParentID]
				if !matches[mb.ID] {
					return false
				}
			}
			return true
		}

		compare := func(a, b store.Mailbox) int {
			return compareMailboxes(req.Sort, a, b)
		}
		if req.SortAsTree {
			// Walking the tree with each set of siblings sorted puts ancestors before
			// descendants, and orders unrelated mailboxes by their ancestors that are
			// siblings. ../rfc/8621:758
			var walk func(parentID int64)
			walk = func(parentID int64) {
				l := children[parentID]
				slices.SortFunc(l, compare)
				for _, mb := range l {
					if included(mb) {
						ids = append(ids, mb.ID)
					}
					walk(mb.ID)
				}
			}
			walk(0)
		} else {
			l := slices.DeleteFunc(slices.Clone(mailboxes), func(mb store.Mailbox) bool {
				return !included(mb)
			})
			slices.SortFunc(l, compare)
			for _, mb := range l {
				ids = append(ids, mb.ID)
			}
		}
	})
	xqueryWindow(req.QueryRequest, ids, prefixMailbox, &resp)
	return resp
}

// methodMailboxQueryChanges implements Mailbox/queryChanges. We don't keep the
// information needed to calculate changes to queries, clients will have to query
// again, which is cheap for mailboxes. ../rfc/8621:832
func methodMailboxQueryChanges(ar *apiRequest, args json.RawMessage) any {
	var req struct {
		jmap.QueryChangesRequest
		SortAsTree   bool `json:"sortAsTree"`
		FilterAsTree bool `json:"filterAsTree"`
	}
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	xparseMailboxFilter(req.Filter, 0)
	xcheckMailboxSort(req.Sort)
	xmethodErrorf(jmap.ErrorCannotCalculateChanges, "changes to queries are not tracked, query again")
	return nil
}
