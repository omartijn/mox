package jmapserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"

	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/message"
	"github.com/mjl-/mox/store"
)

// Maximum number of ids returned by a query. Clients can page with position or
// anchor.
const maxQueryLimit = 1000

// Maximum nesting depth of filter operators.
const maxFilterDepth = 16

// Collations for sorting on strings. The first is the default. ../rfc/8620:2424
var collationAlgorithms = []string{"i;unicode-casemap", "i;ascii-casemap", "i;octet"}

// Properties that Email/query can sort on. ../rfc/8621:2708
var emailQuerySortOptions = []string{"receivedAt", "size", "from", "to", "subject", "sentAt", "hasKeyword", "allInThreadHaveKeyword", "someInThreadHaveKeyword"}

// emailFilter is either an operator with conditions, or a single condition.
type emailFilter struct {
	Operator   string // AND, OR, NOT. Empty for a condition.
	Conditions []*emailFilter
	Cond       *emailCondition
}

// emailCondition is a FilterCondition for Email/query. ../rfc/8621:2527
type emailCondition struct {
	InMailbox               *string   `json:"inMailbox"`
	InMailboxOtherThan      []string  `json:"inMailboxOtherThan"`
	Before                  *string   `json:"before"`
	After                   *string   `json:"after"`
	MinSize                 *int64    `json:"minSize"`
	MaxSize                 *int64    `json:"maxSize"`
	AllInThreadHaveKeyword  *string   `json:"allInThreadHaveKeyword"`
	SomeInThreadHaveKeyword *string   `json:"someInThreadHaveKeyword"`
	NoneInThreadHaveKeyword *string   `json:"noneInThreadHaveKeyword"`
	HasKeyword              *string   `json:"hasKeyword"`
	NotKeyword              *string   `json:"notKeyword"`
	HasAttachment           *bool     `json:"hasAttachment"`
	Text                    *string   `json:"text"`
	From                    *string   `json:"from"`
	To                      *string   `json:"to"`
	Cc                      *string   `json:"cc"`
	Bcc                     *string   `json:"bcc"`
	Subject                 *string   `json:"subject"`
	Body                    *string   `json:"body"`
	Header                  *[]string `json:"header"`

	// Prepared from the fields above.
	inMailboxID        int64 // -1 for unknown mailbox, matching nothing.
	otherThanIDs       []int64
	before, after      time.Time
	textSearch         *store.WordSearch
	bodySearch         *store.WordSearch
	fromTerms, toTerms []string
	ccTerms, bccTerms  []string
	subjectTerms       []string
	headerTerms        []string
}

// xparseEmailFilter parses a filter. A null filter returns nil.
func xparseEmailFilter(raw json.RawMessage, depth int) *emailFilter {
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
		f := &emailFilter{Operator: op.Operator}
		for _, c := range op.Conditions {
			sub := xparseEmailFilter(c, depth+1)
			if sub == nil {
				xmethodErrorf(jmap.ErrorInvalidArguments, "null filter condition")
			}
			f.Conditions = append(f.Conditions, sub)
		}
		return f
	}

	var c emailCondition
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&c); err != nil {
		xmethodErrorf(jmap.ErrorUnsupportedFilter, "parsing filter condition: %v", err)
	}
	c.xprepare()
	return &emailFilter{Cond: &c}
}

func (c *emailCondition) xprepare() {
	if c.InMailbox != nil {
		id, ok := parseID(prefixMailbox, *c.InMailbox)
		if !ok {
			id = -1
		}
		c.inMailboxID = id
	}
	for _, s := range c.InMailboxOtherThan {
		if id, ok := parseID(prefixMailbox, s); ok {
			c.otherThanIDs = append(c.otherThanIDs, id)
		}
	}
	parseDate := func(s *string) time.Time {
		if s == nil {
			return time.Time{}
		}
		t, err := time.Parse(time.RFC3339, *s)
		if err != nil {
			xmethodErrorf(jmap.ErrorInvalidArguments, "parsing date %q: %v", *s, err)
		}
		return t
	}
	c.before = parseDate(c.Before)
	c.after = parseDate(c.After)
	for _, kw := range []*string{c.AllInThreadHaveKeyword, c.SomeInThreadHaveKeyword, c.NoneInThreadHaveKeyword, c.HasKeyword, c.NotKeyword} {
		if kw != nil {
			*kw = strings.ToLower(*kw)
		}
	}
	if c.Text != nil {
		ws := store.PrepareWordSearch(searchTerms(*c.Text), nil)
		c.textSearch = &ws
	}
	if c.Body != nil {
		ws := store.PrepareWordSearch(searchTerms(*c.Body), nil)
		c.bodySearch = &ws
	}
	terms := func(s *string) []string {
		if s == nil {
			return nil
		}
		return searchTerms(*s)
	}
	c.fromTerms = terms(c.From)
	c.toTerms = terms(c.To)
	c.ccTerms = terms(c.Cc)
	c.bccTerms = terms(c.Bcc)
	c.subjectTerms = terms(c.Subject)
	if c.Header != nil {
		h := *c.Header
		if len(h) != 1 && len(h) != 2 {
			xmethodErrorf(jmap.ErrorInvalidArguments, "header filter must have 1 or 2 elements")
		}
		if len(h) == 2 {
			c.headerTerms = searchTerms(h[1])
		}
	}
}

// threadKeywords adds the keywords used in conditions on threads to kws.
func (f *emailFilter) threadKeywords(kws map[string]bool) {
	if f == nil {
		return
	}
	for _, sub := range f.Conditions {
		sub.threadKeywords(kws)
	}
	if c := f.Cond; c != nil {
		for _, kw := range []*string{c.AllInThreadHaveKeyword, c.SomeInThreadHaveKeyword, c.NoneInThreadHaveKeyword} {
			if kw != nil {
				kws[*kw] = true
			}
		}
	}
}

// searchTerms splits a search string into lower case terms. Quoted strings
// (single or double quotes) are phrases, with backslash escaping quotes and
// backslashes. Outside phrases, white space separates terms. ../rfc/8621:2681
func searchTerms(s string) []string {
	var terms []string
	var b strings.Builder
	var quote rune
	flush := func() {
		if b.Len() > 0 {
			terms = append(terms, strings.ToLower(b.String()))
			b.Reset()
		}
	}
	escaped := false
	for _, c := range s {
		switch {
		case escaped:
			b.WriteRune(c)
			escaped = false
		case quote != 0 && c == '\\':
			escaped = true
		case quote != 0 && c == quote:
			flush()
			quote = 0
		case quote == 0 && (c == '"' || c == '\''):
			flush()
			quote = c
		case quote == 0 && (c == ' ' || c == '\t' || c == '\r' || c == '\n'):
			flush()
		default:
			b.WriteRune(c)
		}
	}
	flush()
	return terms
}

// matchTerms returns whether all terms are in s, case-insensitive.
func matchTerms(s string, terms []string) bool {
	s = strings.ToLower(s)
	for _, t := range terms {
		if !strings.Contains(s, t) {
			return false
		}
	}
	return true
}

// threadInfo holds the number of visible messages in a thread, and how many
// have each keyword of interest.
type threadInfo struct {
	count    int
	keywords map[string]int
}

// queryMsg gives lazy access to the parsed form and contents of a message
// during a query.
type queryMsg struct {
	ar      *apiRequest
	m       store.Message
	kw      map[string]bool
	part    *message.Part
	mr      *store.MsgReader
	fields  []headerField
	hasAtt  *bool
	threads map[int64]*threadInfo
}

func (qm *queryMsg) close() {
	if qm.mr != nil {
		err := qm.mr.Close()
		qm.ar.log.Check(err, "closing message reader")
		qm.mr = nil
	}
}

func (qm *queryMsg) keywords() map[string]bool {
	if qm.kw == nil {
		qm.kw = emailKeywords(qm.m)
	}
	return qm.kw
}

// xpart returns the parsed message, with the message file as reader.
func (qm *queryMsg) xpart() *message.Part {
	if qm.part == nil {
		qm.mr = qm.ar.acc.MessageReader(qm.m)
		p, err := qm.m.LoadPart(qm.mr)
		if err != nil {
			panic(fmt.Errorf("load message part: %v", err))
		}
		qm.part = &p
	}
	return qm.part
}

func (qm *queryMsg) envelope() *message.Envelope {
	if env := qm.xpart().Envelope; env != nil {
		return env
	}
	return &message.Envelope{}
}

func (qm *queryMsg) hasAttachment() bool {
	if qm.hasAtt == nil {
		_, _, attachments := bodyLists(bodyStructure(qm.xpart()))
		v := hasAttachment(attachments)
		qm.hasAtt = &v
	}
	return *qm.hasAtt
}

func (qm *queryMsg) xheaders() []headerField {
	if qm.fields == nil {
		var buf bytes.Buffer
		if _, err := buf.ReadFrom(qm.xpart().HeaderReader()); err != nil {
			panic(fmt.Errorf("reading message header: %v", err))
		}
		qm.fields = parseHeaderFields(buf.Bytes())
	}
	return qm.fields
}

// threadHas returns the number of messages in the thread of the message, and the
// number with the keyword.
func (qm *queryMsg) threadHas(kw string) (count, with int) {
	ti := qm.threads[qm.m.ThreadID]
	if ti == nil {
		return 0, 0
	}
	return ti.count, ti.keywords[kw]
}

func addressesString(l []message.Address) string {
	var s []string
	for _, a := range l {
		s = append(s, fmt.Sprintf("%s <%s@%s>", a.Name, a.User, a.Host))
	}
	return strings.Join(s, ", ")
}

// xmatch evaluates the filter for a message.
func (f *emailFilter) xmatch(qm *queryMsg) bool {
	if f == nil {
		return true
	}
	switch f.Operator {
	case "AND":
		for _, sub := range f.Conditions {
			if !sub.xmatch(qm) {
				return false
			}
		}
		return true
	case "OR":
		for _, sub := range f.Conditions {
			if sub.xmatch(qm) {
				return true
			}
		}
		return false
	case "NOT":
		for _, sub := range f.Conditions {
			if sub.xmatch(qm) {
				return false
			}
		}
		return true
	}
	return f.Cond.xmatch(qm)
}

// xmatch evaluates a condition. Cheap checks first.
func (c *emailCondition) xmatch(qm *queryMsg) bool {
	m := qm.m
	if c.InMailbox != nil && m.MailboxID != c.inMailboxID {
		return false
	}
	if c.InMailboxOtherThan != nil && slices.Contains(c.otherThanIDs, m.MailboxID) {
		// A message is in a single mailbox in mox.
		return false
	}
	if c.Before != nil && !m.Received.Before(c.before) {
		return false
	}
	if c.After != nil && m.Received.Before(c.after) {
		return false
	}
	if c.MinSize != nil && m.Size < *c.MinSize {
		return false
	}
	if c.MaxSize != nil && m.Size >= *c.MaxSize {
		return false
	}
	if c.HasKeyword != nil && !qm.keywords()[*c.HasKeyword] {
		return false
	}
	if c.NotKeyword != nil && qm.keywords()[*c.NotKeyword] {
		return false
	}
	if c.AllInThreadHaveKeyword != nil {
		if n, with := qm.threadHas(*c.AllInThreadHaveKeyword); n == 0 || with != n {
			return false
		}
	}
	if c.SomeInThreadHaveKeyword != nil {
		if _, with := qm.threadHas(*c.SomeInThreadHaveKeyword); with == 0 {
			return false
		}
	}
	if c.NoneInThreadHaveKeyword != nil {
		if _, with := qm.threadHas(*c.NoneInThreadHaveKeyword); with > 0 {
			return false
		}
	}
	if c.HasAttachment != nil && qm.hasAttachment() != *c.HasAttachment {
		return false
	}
	if c.From != nil && !matchTerms(addressesString(qm.envelope().From), c.fromTerms) {
		return false
	}
	if c.To != nil && !matchTerms(addressesString(qm.envelope().To), c.toTerms) {
		return false
	}
	if c.Cc != nil && !matchTerms(addressesString(qm.envelope().CC), c.ccTerms) {
		return false
	}
	if c.Bcc != nil && !matchTerms(addressesString(qm.envelope().BCC), c.bccTerms) {
		return false
	}
	if c.Subject != nil && !matchTerms(qm.envelope().Subject, c.subjectTerms) {
		return false
	}
	if c.Header != nil {
		name := (*c.Header)[0]
		found := false
		for _, f := range qm.xheaders() {
			if strings.EqualFold(f.Name, name) && (c.headerTerms == nil || matchTerms(headerText(f.Raw), c.headerTerms)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if c.textSearch != nil {
		// Matches all headers and text in bodies, a superset of what is required.
		// ../rfc/8621:2603
		ok, err := c.textSearch.MatchPart(qm.ar.log, qm.xpart(), true)
		if err != nil {
			qm.ar.log.Debugx("searching message", err)
		}
		if !ok {
			return false
		}
	}
	if c.bodySearch != nil {
		ok, err := c.bodySearch.MatchPart(qm.ar.log, qm.xpart(), false)
		if err != nil {
			qm.ar.log.Debugx("searching message", err)
		}
		if !ok {
			return false
		}
	}
	return true
}

// sortKey is the value of a message for a comparator. Strings are compared for
// string properties, numbers for all others.
type sortKey struct {
	s string
	n int64
}

type queryResult struct {
	id, threadID int64
	keys         []sortKey
}

// xcheckEmailSort validates the comparators.
func xcheckEmailSort(sort []jmap.Comparator) {
	for _, c := range sort {
		if !slices.Contains(emailQuerySortOptions, c.Property) {
			xmethodErrorf(jmap.ErrorUnsupportedSort, "cannot sort on %q", c.Property)
		}
		if c.Collation != "" && !slices.Contains(collationAlgorithms, c.Collation) {
			xmethodErrorf(jmap.ErrorUnsupportedSort, "unknown collation %q", c.Collation)
		}
		switch c.Property {
		case "hasKeyword", "allInThreadHaveKeyword", "someInThreadHaveKeyword":
			// ../rfc/8621:2719
			if c.Keyword == "" {
				xmethodErrorf(jmap.ErrorInvalidArguments, "sort on %q requires keyword", c.Property)
			}
		}
	}
}

var caseFolder = cases.Fold()

// collationKey returns s transformed for comparison with the collation.
func collationKey(collation, s string) string {
	switch collation {
	case "i;octet":
		return s
	case "i;ascii-casemap":
		return strings.Map(func(c rune) rune {
			if c >= 'A' && c <= 'Z' {
				return c + ('a' - 'A')
			}
			return c
		}, s)
	}
	// i;unicode-casemap (RFC 5051), approximated by case folding the decomposed
	// form.
	return caseFolder.String(norm.NFKD.String(s))
}

// firstAddressName returns the name, or the address, of the first address, for
// sorting on from/to. ../rfc/8621:2723
func firstAddressName(l []message.Address) string {
	if len(l) == 0 {
		return ""
	}
	if l[0].Name != "" {
		return l[0].Name
	}
	return l[0].User + "@" + l[0].Host
}

// sortKeys returns the keys for sorting a message.
func (qm *queryMsg) sortKeys(sort []jmap.Comparator) []sortKey {
	keys := make([]sortKey, len(sort))
	boolKey := func(v bool) sortKey {
		if v {
			return sortKey{n: 1}
		}
		return sortKey{}
	}
	for i, c := range sort {
		kw := strings.ToLower(c.Keyword)
		switch c.Property {
		case "receivedAt":
			keys[i].n = qm.m.Received.Unix()
		case "size":
			keys[i].n = qm.m.Size
		case "from":
			keys[i].s = collationKey(c.Collation, firstAddressName(qm.envelope().From))
		case "to":
			keys[i].s = collationKey(c.Collation, firstAddressName(qm.envelope().To))
		case "subject":
			keys[i].s = collationKey(c.Collation, qm.m.SubjectBase)
		case "sentAt":
			if d := qm.envelope().Date; !d.IsZero() {
				keys[i].n = d.Unix()
			}
		case "hasKeyword":
			keys[i] = boolKey(qm.keywords()[kw])
		case "allInThreadHaveKeyword":
			n, with := qm.threadHas(kw)
			keys[i] = boolKey(n > 0 && n == with)
		case "someInThreadHaveKeyword":
			_, with := qm.threadHas(kw)
			keys[i] = boolKey(with > 0)
		}
	}
	return keys
}

// emailQueryRequest is the request for Email/query. ../rfc/8621:2501
type emailQueryRequest struct {
	jmap.QueryRequest
	CollapseThreads bool `json:"collapseThreads"`
}

// methodEmailQuery implements Email/query. ../rfc/8621:2501
func methodEmailQuery(ar *apiRequest, args json.RawMessage) any {
	var req emailQueryRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	filter := xparseEmailFilter(req.Filter, 0)
	xcheckEmailSort(req.Sort)
	if req.Limit != nil && *req.Limit < 0 {
		xmethodErrorf(jmap.ErrorInvalidArguments, "limit must be >= 0")
	}

	resp := jmap.QueryResponse{AccountID: ar.accountID, IDs: []string{}}
	var results []queryResult
	ar.xdbread(func(tx *bstore.Tx) {
		resp.QueryState = formatState(xemailState(tx))
		results = ar.xqueryEmails(tx, filter, req.Sort, req.CollapseThreads)
	})

	ids := make([]int64, len(results))
	for i, r := range results {
		ids[i] = r.id
	}
	xqueryWindow(req.QueryRequest, ids, prefixEmail, &resp)
	return resp
}

// xqueryEmails returns the sorted results of an email query, with threads
// collapsed if requested.
func (ar *apiRequest) xqueryEmails(tx *bstore.Tx, filter *emailFilter, sort []jmap.Comparator, collapseThreads bool) []queryResult {
	// Keywords for which we need per-thread counts.
	threadKeywords := map[string]bool{}
	filter.threadKeywords(threadKeywords)
	for _, c := range sort {
		switch c.Property {
		case "allInThreadHaveKeyword", "someInThreadHaveKeyword":
			threadKeywords[strings.ToLower(c.Keyword)] = true
		}
	}

	var results []queryResult

	visible := func() *bstore.Query[store.Message] {
		q := bstore.QueryTx[store.Message](tx)
		q.FilterEqual("Expunged", false)
		q.FilterEqual("Deleted", false)
		return q
	}

	var threads map[int64]*threadInfo
	if len(threadKeywords) > 0 {
		threads = map[int64]*threadInfo{}
		err := visible().ForEach(func(m store.Message) error {
			ti := threads[m.ThreadID]
			if ti == nil {
				ti = &threadInfo{keywords: map[string]int{}}
				threads[m.ThreadID] = ti
			}
			ti.count++
			for kw := range emailKeywords(m) {
				if threadKeywords[kw] {
					ti.keywords[kw]++
				}
			}
			return nil
		})
		if err != nil {
			panic(fmt.Errorf("gathering thread keywords: %v", err))
		}
	}

	q := visible()
	// Common case: listing a mailbox, use the index.
	if filter != nil && filter.Cond != nil && filter.Cond.InMailbox != nil {
		q.FilterEqual("MailboxID", filter.Cond.inMailboxID)
	}
	err := q.ForEach(func(m store.Message) error {
		qm := &queryMsg{ar: ar, m: m, threads: threads}
		defer qm.close()
		if filter.xmatch(qm) {
			results = append(results, queryResult{m.ID, m.ThreadID, qm.sortKeys(sort)})
		}
		return nil
	})
	if err != nil {
		panic(fmt.Errorf("querying messages: %v", err))
	}

	slices.SortFunc(results, func(a, b queryResult) int {
		for i, c := range sort {
			ka, kb := a.keys[i], b.keys[i]
			r := strings.Compare(ka.s, kb.s)
			if r == 0 && ka.n != kb.n {
				r = -1
				if ka.n > kb.n {
					r = 1
				}
			}
			if r != 0 {
				if c.IsAscending != nil && !*c.IsAscending {
					r = -r
				}
				return r
			}
		}
		// Stable order for equal keys. ../rfc/8620:2402
		if a.id < b.id {
			return -1
		} else if a.id > b.id {
			return 1
		}
		return 0
	})

	if collapseThreads {
		// ../rfc/8621:2785
		seen := map[int64]bool{}
		results = slices.DeleteFunc(results, func(r queryResult) bool {
			if seen[r.threadID] {
				return true
			}
			seen[r.threadID] = true
			return false
		})
	}

	return results
}

// xqueryWindow sets the total, position, limit and ids in resp, for the ids of
// all results of a query.
func xqueryWindow(req jmap.QueryRequest, ids []int64, prefix string, resp *jmap.QueryResponse) {
	total := int64(len(ids))
	if req.CalculateTotal {
		resp.Total = &total
	}

	// Determine position. ../rfc/8620:2476
	pos := req.Position
	if req.Anchor != nil {
		anchorID, ok := parseID(prefix, *req.Anchor)
		index := -1
		if ok {
			index = slices.Index(ids, anchorID)
		}
		if index < 0 {
			xmethodErrorf(jmap.ErrorAnchorNotFound, "anchor not found in results")
		}
		pos = int64(index) + req.AnchorOffset
	} else if pos < 0 {
		pos += total
	}
	pos = max(pos, 0)
	resp.Position = pos

	limit := int64(maxQueryLimit)
	if req.Limit != nil && *req.Limit <= maxQueryLimit {
		limit = *req.Limit
	} else {
		resp.Limit = &limit
	}
	for i := pos; i < total && i < pos+limit; i++ {
		resp.IDs = append(resp.IDs, formatID(prefix, ids[i]))
	}
}

// methodEmailQueryChanges implements Email/queryChanges. We don't keep old query
// results. Instead, we return all messages changed since the old state as
// removed, and those in the current results as added at their index. Changes to a
// message can change the results for other messages in its thread (with
// collapseThreads or thread keyword conditions), so all messages in threads with
// a change are included. Returning ids in removed that weren't in the old
// results is allowed. Messages created after the old state can't have been in
// the old results. Moved messages keep their CreateSeq. ../rfc/8620:2675
// ../rfc/8621:2807
func methodEmailQueryChanges(ar *apiRequest, args json.RawMessage) any {
	var req struct {
		jmap.QueryChangesRequest
		CollapseThreads bool `json:"collapseThreads"`
	}
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	filter := xparseEmailFilter(req.Filter, 0)
	xcheckEmailSort(req.Sort)
	since, ok := parseState(req.SinceQueryState)
	if !ok {
		xmethodErrorf(jmap.ErrorCannotCalculateChanges, "invalid query state")
	}
	if req.MaxChanges != nil && *req.MaxChanges < 0 {
		xmethodErrorf(jmap.ErrorInvalidArguments, "maxChanges must be >= 0")
	}

	resp := jmap.QueryChangesResponse{
		AccountID:     ar.accountID,
		OldQueryState: req.SinceQueryState,
		Removed:       []string{},
		Added:         []jmap.AddedItem{},
	}
	ar.xdbread(func(tx *bstore.Tx) {
		current := xemailState(tx)
		resp.NewQueryState = formatState(current)
		// We cannot go back to before expunged records were removed. ../rfc/8620:2761
		highestDeleted, err := ar.acc.HighestDeletedModSeq(tx)
		if err != nil {
			panic(fmt.Errorf("get highest deleted modseq: %v", err))
		}
		if since < highestDeleted || since > current {
			xmethodErrorf(jmap.ErrorCannotCalculateChanges, "query state too old or unknown")
		}

		// Messages changed since the old state, and the threads they are in.
		changed := map[int64]bool{}
		threads := map[int64]bool{}
		q := bstore.QueryTx[store.Message](tx)
		q.FilterGreater("ModSeq", since)
		err = q.ForEach(func(m store.Message) error {
			changed[m.ID] = true
			if m.ThreadID != 0 {
				threads[m.ThreadID] = true
			}
			return nil
		})
		if err != nil {
			panic(fmt.Errorf("listing changed messages: %v", err))
		}
		// Messages in affected threads.
		existed := map[int64]bool{} // Changed or in affected thread, and existed at old state.
		for threadID := range threads {
			q := bstore.QueryTx[store.Message](tx)
			q.FilterNonzero(store.Message{ThreadID: threadID})
			err := q.ForEach(func(m store.Message) error {
				changed[m.ID] = true
				if m.CreateSeq <= since {
					existed[m.ID] = true
				}
				return nil
			})
			if err != nil {
				panic(fmt.Errorf("listing messages in thread: %v", err))
			}
		}
		// Changed messages without thread, e.g. erased.
		for id := range changed {
			if existed[id] {
				continue
			}
			m := store.Message{ID: id}
			if err := tx.Get(&m); err != nil {
				panic(fmt.Errorf("get message: %v", err))
			}
			if m.CreateSeq <= since {
				existed[id] = true
			}
		}

		for _, id := range slices.Sorted(maps.Keys(existed)) {
			resp.Removed = append(resp.Removed, formatID(prefixEmail, id))
		}
		if len(changed) == 0 && !req.CalculateTotal {
			return
		}
		results := ar.xqueryEmails(tx, filter, req.Sort, req.CollapseThreads)
		for i, r := range results {
			if changed[r.id] {
				resp.Added = append(resp.Added, jmap.AddedItem{ID: formatID(prefixEmail, r.id), Index: int64(i)})
			}
		}
		if req.CalculateTotal {
			total := int64(len(results))
			resp.Total = &total
		}
		// ../rfc/8620:2739
		if req.MaxChanges != nil && int64(len(resp.Removed)+len(resp.Added)) > *req.MaxChanges {
			xmethodErrorf(jmap.ErrorTooManyChanges, "more than %d changes", *req.MaxChanges)
		}
	})
	return resp
}
