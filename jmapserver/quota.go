package jmapserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

// Mox has a single quota per account, on the total size of messages, if
// configured.
const quotaID = "messagesize"

var quotaProperties = []string{"id", "resourceType", "used", "hardLimit", "scope", "name", "types"}

// quotaState is the state of quotas: the used size and the limit, 0 if there is
// no limit. The state is formatted as "<used>-<limit>", so /changes can tell
// which properties changed without storing history.
type quotaState struct {
	used, limit int64
}

func (qs quotaState) String() string {
	return fmt.Sprintf("%d-%d", qs.used, qs.limit)
}

// parseQuotaState parses a state from a client. Only the canonical form is
// accepted.
func parseQuotaState(s string) (quotaState, bool) {
	a, b, ok := strings.Cut(s, "-")
	used, ok0 := parseState(a)
	limit, ok1 := parseState(b)
	qs := quotaState{int64(used), int64(limit)}
	return qs, ok && ok0 && ok1 && qs.String() == s
}

// xquotaState returns the current quota state. A change of the configured limit
// is only pushed to clients along with the next change of messages.
func xquotaState(tx *bstore.Tx, acc *store.Account) quotaState {
	du := store.DiskUsage{ID: 1}
	if err := tx.Get(&du); err != nil {
		panic(fmt.Errorf("get disk usage: %v", err))
	}
	return quotaState{du.MessageSize, acc.QuotaMessageSize()}
}

// quotas returns the quotas visible to the client: Quota objects must only be
// returned with types the client requested capabilities for. ../rfc/9425:203
func (ar *apiRequest) quotas(qs quotaState) []jmap.Quota {
	if qs.limit <= 0 || !ar.using[jmap.CapabilityMail] {
		return nil
	}
	return []jmap.Quota{{
		ID:           quotaID,
		ResourceType: "octets",
		Used:         qs.used,
		HardLimit:    qs.limit,
		Scope:        "account",
		Name:         ar.acc.Name,
		Types:        []string{"Email"},
	}}
}

// methodQuotaGet implements Quota/get. ../rfc/9425:244
func methodQuotaGet(ar *apiRequest, args json.RawMessage) any {
	var req jmap.GetRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	properties := xcheckProperties(req.Properties, quotaProperties)

	resp := jmap.GetResponse[map[string]json.RawMessage]{
		AccountID: ar.accountID,
		List:      []map[string]json.RawMessage{},
		NotFound:  []string{},
	}
	ar.xdbread(func(tx *bstore.Tx) {
		qs := xquotaState(tx, ar.acc)
		resp.State = qs.String()
		quotas := ar.quotas(qs)
		if req.IDs == nil {
			for _, q := range quotas {
				resp.List = append(resp.List, filterProperties(q, properties))
			}
			return
		}
		for _, id := range xgetIDs(req.IDs) {
			i := slices.IndexFunc(quotas, func(q jmap.Quota) bool { return q.ID == id })
			if i < 0 {
				resp.NotFound = append(resp.NotFound, id)
			} else {
				resp.List = append(resp.List, filterProperties(quotas[i], properties))
			}
		}
	})
	return resp
}

// methodQuotaChanges implements Quota/changes. The state has the used size and
// limit, so we can tell what changed. ../rfc/9425:250
func methodQuotaChanges(ar *apiRequest, args json.RawMessage) any {
	var req jmap.ChangesRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	old, ok := parseQuotaState(req.SinceState)
	if !ok {
		xmethodErrorf(jmap.ErrorCannotCalculateChanges, "unknown state")
	}

	resp := jmap.QuotaChangesResponse{
		ChangesResponse: jmap.ChangesResponse{
			AccountID: ar.accountID,
			OldState:  req.SinceState,
			Created:   []string{},
			Updated:   []string{},
			Destroyed: []string{},
		},
	}
	ar.xdbread(func(tx *bstore.Tx) {
		cur := xquotaState(tx, ar.acc)
		resp.NewState = cur.String()
		had, has := len(ar.quotas(old)) > 0, len(ar.quotas(cur)) > 0
		switch {
		case !had && has:
			resp.Created = []string{quotaID}
		case had && !has:
			resp.Destroyed = []string{quotaID}
		case had && has && old != cur:
			resp.Updated = []string{quotaID}
			if old.limit == cur.limit {
				// ../rfc/9425:254
				resp.UpdatedProperties = []string{"used"}
			}
		}
	})
	return resp
}

// quotaFilter is a FilterCondition for Quota/query. ../rfc/9425:278
type quotaFilter struct {
	Name         *string `json:"name"`
	Scope        *string `json:"scope"`
	ResourceType *string `json:"resourceType"`
	Type         *string `json:"type"`
}

func (f quotaFilter) match(q jmap.Quota) bool {
	return (f.Name == nil || strings.Contains(q.Name, *f.Name)) &&
		(f.Scope == nil || q.Scope == *f.Scope) &&
		(f.ResourceType == nil || q.ResourceType == *f.ResourceType) &&
		(f.Type == nil || slices.Contains(q.Types, *f.Type))
}

// xcheckQuotaQuery parses the filter and checks the sort. Filter operators are not
// supported, there is at most a single quota.
func xcheckQuotaQuery(filter json.RawMessage, sort []jmap.Comparator) quotaFilter {
	var f quotaFilter
	if len(filter) > 0 && !isNull(filter) {
		dec := json.NewDecoder(bytes.NewReader(filter))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&f); err != nil {
			xmethodErrorf(jmap.ErrorUnsupportedFilter, "parsing filter: %v", err)
		}
	}
	for _, c := range sort {
		// ../rfc/9425:302
		if c.Property != "name" && c.Property != "used" {
			xmethodErrorf(jmap.ErrorUnsupportedSort, "cannot sort on %q", c.Property)
		}
	}
	return f
}

// methodQuotaQuery implements Quota/query. ../rfc/9425:274
func methodQuotaQuery(ar *apiRequest, args json.RawMessage) any {
	var req jmap.QueryRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	filter := xcheckQuotaQuery(req.Filter, req.Sort)
	if req.Limit != nil && *req.Limit < 0 {
		xmethodErrorf(jmap.ErrorInvalidArguments, "limit must be >= 0")
	}

	resp := jmap.QueryResponse{AccountID: ar.accountID, IDs: []string{}}
	var quotas []jmap.Quota
	ar.xdbread(func(tx *bstore.Tx) {
		qs := xquotaState(tx, ar.acc)
		resp.QueryState = qs.String()
		quotas = ar.quotas(qs)
	})
	quotas = slices.DeleteFunc(quotas, func(q jmap.Quota) bool { return !filter.match(q) })

	total := int64(len(quotas))
	if req.CalculateTotal {
		resp.Total = &total
	}
	if req.Anchor != nil && (len(quotas) == 0 || *req.Anchor != quotas[0].ID) {
		xmethodErrorf(jmap.ErrorAnchorNotFound, "anchor not found in results")
	}
	// With at most one result, only a position of 0 (or an anchor at it) returns it.
	pos := req.Position
	if req.Anchor != nil {
		pos = req.AnchorOffset
	} else if pos < 0 {
		pos += total
	}
	resp.Position = max(pos, 0)
	if resp.Position < total && (req.Limit == nil || *req.Limit > 0) {
		resp.IDs = append(resp.IDs, quotas[resp.Position].ID)
	}
	return resp
}

// methodQuotaQueryChanges implements Quota/queryChanges. Clients have to query
// again. ../rfc/9425:309
func methodQuotaQueryChanges(ar *apiRequest, args json.RawMessage) any {
	var req jmap.QueryChangesRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	xcheckQuotaQuery(req.Filter, req.Sort)
	xmethodErrorf(jmap.ErrorCannotCalculateChanges, "changes to queries are not tracked, query again")
	return nil
}
