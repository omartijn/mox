package jmapserver

import (
	"bytes"
	"cmp"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"slices"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/queue"
	"github.com/mjl-/mox/store"
)

// Submissions are removed this long after sending. The RFC allows removing
// submissions at any time. ../rfc/8621:4577
const submissionKeep = 7 * 24 * time.Hour

// submissionView is a submission with its current status from the queue.
type submissionView struct {
	sub            store.EmailSubmission
	undoStatus     string
	deliveryStatus map[string]jmap.DeliveryStatus
}

func (v submissionView) jmap() jmap.EmailSubmission {
	var env *jmap.Envelope
	if err := json.Unmarshal([]byte(v.sub.Envelope), &env); err != nil {
		panic(fmt.Errorf("parsing stored envelope: %v", err))
	}
	return jmap.EmailSubmission{
		ID:             formatID(prefixSubmission, v.sub.ID),
		IdentityID:     v.sub.IdentityID,
		EmailID:        formatID(prefixEmail, v.sub.MessageID),
		ThreadID:       formatID(prefixThread, v.sub.ThreadID),
		Envelope:       env,
		SendAt:         formatUTCDate(v.sub.SendAt),
		UndoStatus:     v.undoStatus,
		DeliveryStatus: v.deliveryStatus,
		// We don't match incoming DSNs and MDNs to submissions.
		DSNBlobIDs: []string{},
		MDNBlobIDs: []string{},
	}
}

// resultReply returns an SMTP reply for a delivery attempt. Without SMTP
// response, e.g. on connection errors, a reply is composed with defaultCode.
func resultReply(r queue.MsgResult, defaultCode int) string {
	code := r.Code
	if code == 0 {
		code = defaultCode
	}
	secode := "0.0"
	if r.Secode != "" {
		secode = r.Secode
	}
	msg := r.Error
	if msg == "" {
		msg = "ok"
	}
	return fmt.Sprintf("%d %d.%s %s", code, code/100, secode, msg)
}

// lastResult returns the last finished delivery attempt.
func lastResult(l []queue.MsgResult) (queue.MsgResult, bool) {
	for i := len(l) - 1; i >= 0; i-- {
		// Attempts in progress have no duration yet.
		if l[i].Duration > 0 || l[i].Code != 0 {
			return l[i], true
		}
	}
	return queue.MsgResult{}, false
}

// xsubmissionViews returns the visible submissions in the account, with status,
// ordered by id.
func (ar *apiRequest) xsubmissionViews(tx *bstore.Tx) []submissionView {
	now := time.Now()
	subs, err := bstore.QueryTx[store.EmailSubmission](tx).FilterGreaterEqual("SendAt", now.Add(-submissionKeep)).SortAsc("ID").List()
	if err != nil {
		panic(fmt.Errorf("listing submissions: %v", err))
	}

	var qids []int64
	for _, s := range subs {
		qids = append(qids, s.QueueMsgIDs...)
	}
	queued := map[int64]queue.Msg{}
	retired := map[int64]queue.MsgRetired{}
	if len(qids) > 0 {
		err := queue.DB.Read(ar.ctx, func(qtx *bstore.Tx) error {
			err := bstore.QueryTx[queue.Msg](qtx).FilterIDs(qids).FilterNonzero(queue.Msg{SenderAccount: ar.acc.Name}).ForEach(func(m queue.Msg) error {
				queued[m.ID] = m
				return nil
			})
			if err != nil {
				return err
			}
			return bstore.QueryTx[queue.MsgRetired](qtx).FilterIDs(qids).FilterNonzero(queue.MsgRetired{SenderAccount: ar.acc.Name}).ForEach(func(m queue.MsgRetired) error {
				retired[m.ID] = m
				return nil
			})
		})
		if err != nil {
			panic(fmt.Errorf("reading queue: %v", err))
		}
	}

	views := make([]submissionView, len(subs))
	for i, s := range subs {
		ds := map[string]jmap.DeliveryStatus{}
		pending := len(s.QueueMsgIDs) > 0
		for j, qid := range s.QueueMsgIDs {
			st := jmap.DeliveryStatus{Displayed: "unknown"}
			if qm, ok := queued[qid]; ok {
				st.Delivered = "queued"
				st.SMTPReply = "250 2.0.0 queued for delivery"
				if r, ok := lastResult(qm.Results); ok {
					st.SMTPReply = resultReply(r, 451)
				}
				pending = pending && qm.Attempts == 0 && qm.NextAttempt.After(now)
			} else if rm, ok := retired[qid]; ok {
				pending = false
				st.Delivered = "no"
				defaultCode := 550
				if rm.Success {
					st.Delivered = "yes"
					defaultCode = 250
				}
				st.SMTPReply = fmt.Sprintf("%d %d.0.0 %s", defaultCode, defaultCode/100, map[bool]string{true: "delivered", false: "delivery failed"}[rm.Success])
				if r, ok := lastResult(rm.Results); ok {
					st.SMTPReply = resultReply(r, defaultCode)
				}
			} else {
				// Retired messages are only kept when configured for the account.
				pending = false
				st.Delivered = "unknown"
				st.SMTPReply = "250 2.0.0 accepted for delivery"
			}
			if s.Canceled {
				st.Delivered = "no"
				st.SMTPReply = "550 5.0.0 delivery canceled"
			}
			ds[s.Recipients[j]] = st
		}
		undo := "final"
		if s.Canceled {
			undo = "canceled"
		} else if pending {
			undo = "pending"
		}
		views[i] = submissionView{s, undo, ds}
	}
	return views
}

// submissionsState returns the state for the submissions. Delivery status
// changes in the queue don't change data in the account, so the state is a hash
// of the current submissions. Changes cannot be calculated from such a state.
func submissionsState(views []submissionView) string {
	var l []jmap.EmailSubmission
	for _, v := range views {
		l = append(l, v.jmap())
	}
	buf, err := json.Marshal(l)
	if err != nil {
		panic(fmt.Errorf("marshal submissions for state: %v", err))
	}
	h := sha256.Sum256(buf)
	return base64.RawURLEncoding.EncodeToString(h[:12])
}

// ../rfc/8621:4446
func methodEmailSubmissionGet(ar *apiRequest, args json.RawMessage) any {
	var req jmap.GetRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	properties := xcheckProperties(req.Properties, submissionProperties)
	resp := jmap.GetResponse[map[string]json.RawMessage]{
		AccountID: ar.accountID,
		List:      []map[string]json.RawMessage{},
		NotFound:  []string{},
	}
	ar.xdbread(func(tx *bstore.Tx) {
		views := ar.xsubmissionViews(tx)
		resp.State = submissionsState(views)
		if req.IDs == nil {
			for _, v := range views {
				resp.List = append(resp.List, filterProperties(v.jmap(), properties))
			}
			return
		}
		for _, id := range xgetIDs(req.IDs) {
			i := -1
			if rid, ok := ar.resolveID(id); ok {
				if n, ok := parseID(prefixSubmission, rid); ok {
					i = slices.IndexFunc(views, func(v submissionView) bool { return v.sub.ID == n })
				}
			}
			if i < 0 {
				resp.NotFound = append(resp.NotFound, id)
			} else {
				resp.List = append(resp.List, filterProperties(views[i].jmap(), properties))
			}
		}
	})
	return resp
}

// methodEmailSubmissionChanges implements EmailSubmission/changes. We can only
// tell whether anything changed. ../rfc/8621:4451
func methodEmailSubmissionChanges(ar *apiRequest, args json.RawMessage) any {
	var req jmap.ChangesRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	if req.MaxChanges != nil && *req.MaxChanges <= 0 {
		xmethodErrorf(jmap.ErrorInvalidArguments, "maxChanges must be positive")
	}
	var state string
	ar.xdbread(func(tx *bstore.Tx) {
		state = submissionsState(ar.xsubmissionViews(tx))
	})
	if req.SinceState != state {
		xmethodErrorf(jmap.ErrorCannotCalculateChanges, "submissions changed, fetch them again")
	}
	return jmap.ChangesResponse{
		AccountID: ar.accountID,
		OldState:  state,
		NewState:  state,
		Created:   []string{},
		Updated:   []string{},
		Destroyed: []string{},
	}
}

// submissionFilter is a FilterOperator or FilterCondition for
// EmailSubmission/query. ../rfc/8621:4461
type submissionFilter struct {
	Operator   string             `json:"operator"`
	Conditions []submissionFilter `json:"conditions"`

	IdentityIDs []string `json:"identityIds"`
	EmailIDs    []string `json:"emailIds"`
	ThreadIDs   []string `json:"threadIds"`
	UndoStatus  *string  `json:"undoStatus"`
	Before      *string  `json:"before"`
	After       *string  `json:"after"`

	before, after time.Time
}

// xparseSubmissionFilter parses and checks a filter for EmailSubmission/query.
func (ar *apiRequest) xparseSubmissionFilter(raw json.RawMessage) *submissionFilter {
	if raw == nil || string(raw) == "null" {
		return nil
	}
	var f submissionFilter
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&f); err != nil {
		xmethodErrorf(jmap.ErrorUnsupportedFilter, "parsing filter: %v", err)
	}
	var check func(f *submissionFilter, depth int)
	check = func(f *submissionFilter, depth int) {
		if depth > 10 {
			xmethodErrorf(jmap.ErrorUnsupportedFilter, "filter nested too deeply")
		}
		if f.Operator != "" {
			if !slices.Contains([]string{"AND", "OR", "NOT"}, f.Operator) {
				xmethodErrorf(jmap.ErrorUnsupportedFilter, "unknown operator %q", f.Operator)
			}
			if f.IdentityIDs != nil || f.EmailIDs != nil || f.ThreadIDs != nil || f.UndoStatus != nil || f.Before != nil || f.After != nil {
				xmethodErrorf(jmap.ErrorUnsupportedFilter, "operator with condition properties")
			}
			for i := range f.Conditions {
				check(&f.Conditions[i], depth+1)
			}
			return
		}
		if f.Conditions != nil {
			xmethodErrorf(jmap.ErrorUnsupportedFilter, "conditions without operator")
		}
		for _, x := range []struct {
			s *string
			t *time.Time
		}{{f.Before, &f.before}, {f.After, &f.after}} {
			if x.s != nil {
				t, err := time.Parse(time.RFC3339, *x.s)
				if err != nil {
					xmethodErrorf(jmap.ErrorUnsupportedFilter, "parsing date: %v", err)
				}
				*x.t = t
			}
		}
		// Resolve creation ids.
		for _, l := range [][]string{f.EmailIDs, f.ThreadIDs} {
			for i, id := range l {
				if rid, ok := ar.resolveID(id); ok {
					l[i] = rid
				}
			}
		}
	}
	check(&f, 0)
	return &f
}

func (f *submissionFilter) match(e jmap.EmailSubmission, sendAt time.Time) bool {
	switch f.Operator {
	case "AND":
		for i := range f.Conditions {
			if !f.Conditions[i].match(e, sendAt) {
				return false
			}
		}
		return true
	case "OR":
		for i := range f.Conditions {
			if f.Conditions[i].match(e, sendAt) {
				return true
			}
		}
		return false
	case "NOT":
		for i := range f.Conditions {
			if f.Conditions[i].match(e, sendAt) {
				return false
			}
		}
		return true
	}
	return (f.IdentityIDs == nil || slices.Contains(f.IdentityIDs, e.IdentityID)) &&
		(f.EmailIDs == nil || slices.Contains(f.EmailIDs, e.EmailID)) &&
		(f.ThreadIDs == nil || slices.Contains(f.ThreadIDs, e.ThreadID)) &&
		(f.UndoStatus == nil || *f.UndoStatus == e.UndoStatus) &&
		(f.Before == nil || sendAt.Before(f.before)) &&
		(f.After == nil || !sendAt.Before(f.after))
}

// xcheckSubmissionSort checks the sort for EmailSubmission/query. The RFC lists
// "sentAt", but the property is "sendAt", we accept both. ../rfc/8621:4506
func xcheckSubmissionSort(l []jmap.Comparator) {
	for _, c := range l {
		if !slices.Contains([]string{"emailId", "threadId", "sentAt", "sendAt"}, c.Property) {
			xmethodErrorf(jmap.ErrorUnsupportedSort, "cannot sort on %q", c.Property)
		}
	}
}

// ../rfc/8621:4456
func methodEmailSubmissionQuery(ar *apiRequest, args json.RawMessage) any {
	var req jmap.QueryRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	filter := ar.xparseSubmissionFilter(req.Filter)
	xcheckSubmissionSort(req.Sort)

	resp := jmap.QueryResponse{AccountID: ar.accountID, IDs: []string{}}
	ar.xdbread(func(tx *bstore.Tx) {
		views := ar.xsubmissionViews(tx)
		resp.QueryState = submissionsState(views)
		type item struct {
			sub store.EmailSubmission
			e   jmap.EmailSubmission
		}
		var l []item
		for _, v := range views {
			e := v.jmap()
			if filter == nil || filter.match(e, v.sub.SendAt) {
				l = append(l, item{v.sub, e})
			}
		}
		slices.SortStableFunc(l, func(a, b item) int {
			for _, c := range req.Sort {
				var r int
				switch c.Property {
				case "emailId":
					r = cmp.Compare(a.sub.MessageID, b.sub.MessageID)
				case "threadId":
					r = cmp.Compare(a.sub.ThreadID, b.sub.ThreadID)
				default:
					r = a.sub.SendAt.Compare(b.sub.SendAt)
				}
				if c.IsAscending != nil && !*c.IsAscending {
					r = -r
				}
				if r != 0 {
					return r
				}
			}
			return cmp.Compare(a.sub.ID, b.sub.ID)
		})
		ids := make([]int64, len(l))
		for i, it := range l {
			ids[i] = it.sub.ID
		}
		xqueryWindow(req, ids, prefixSubmission, &resp)
	})
	return resp
}

// ../rfc/8621:4515
func methodEmailSubmissionQueryChanges(ar *apiRequest, args json.RawMessage) any {
	var req jmap.QueryChangesRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	ar.xparseSubmissionFilter(req.Filter)
	xcheckSubmissionSort(req.Sort)
	xmethodErrorf(jmap.ErrorCannotCalculateChanges, "query again")
	return nil
}
