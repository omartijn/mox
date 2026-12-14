package jmapserver

import (
	"cmp"
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

// Thread ids are the message id of the message that started the thread, which is
// stable. Threads only change when emails change, so the thread state is the email
// state.

var threadProperties = []string{"id", "emailIds"}

// xthreadMessages returns the messages in a thread, including messages that
// aren't visible (expunged, or with \Deleted flag).
func xthreadMessages(tx *bstore.Tx, threadID int64) []store.Message {
	q := bstore.QueryTx[store.Message](tx)
	q.FilterNonzero(store.Message{ThreadID: threadID})
	l, err := q.List()
	if err != nil {
		panic(fmt.Errorf("listing messages in thread: %v", err))
	}
	return l
}

// threadEmailIDs returns the email ids for visible messages, sorted by receivedAt,
// then by id for a stable order. ../rfc/8621:1152
func threadEmailIDs(l []store.Message) []string {
	l = slices.DeleteFunc(slices.Clone(l), func(m store.Message) bool { return !messageVisible(m) })
	slices.SortFunc(l, func(a, b store.Message) int {
		if c := a.Received.Compare(b.Received); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
	ids := []string{}
	for _, m := range l {
		ids = append(ids, formatID(prefixEmail, m.ID))
	}
	return ids
}

// methodThreadGet implements Thread/get. ../rfc/8621:1183
func methodThreadGet(ar *apiRequest, args json.RawMessage) any {
	var req jmap.GetRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	properties := xcheckProperties(req.Properties, threadProperties)
	if req.IDs == nil {
		// Fetching all threads is not supported. ../rfc/8620:1599
		xmethodErrorf(jmap.ErrorRequestTooLarge, "fetching all threads not supported, request by id")
	}

	resp := jmap.GetResponse[map[string]json.RawMessage]{
		AccountID: ar.accountID,
		List:      []map[string]json.RawMessage{},
		NotFound:  []string{},
	}
	ar.xdbread(func(tx *bstore.Tx) {
		resp.State = formatState(xemailState(tx))
		for _, id := range xgetIDs(req.IDs) {
			threadID, ok := parseID(prefixThread, id)
			var emailIDs []string
			if ok {
				emailIDs = threadEmailIDs(xthreadMessages(tx, threadID))
			}
			if len(emailIDs) == 0 {
				resp.NotFound = append(resp.NotFound, id)
				continue
			}
			t := jmap.Thread{ID: id, EmailIDs: emailIDs}
			resp.List = append(resp.List, filterProperties(t, properties))
		}
	})
	return resp
}

// methodThreadChanges implements Thread/changes. ../rfc/8621:1215
//
// We look at the threads of changed messages. A thread with visible messages is
// created if its oldest message was created after the old state, otherwise
// updated. A thread without visible messages is destroyed, unless it was also
// created after the old state. When returning intermediate states, a thread can be
// returned as updated in multiple responses.
func methodThreadChanges(ar *apiRequest, args json.RawMessage) any {
	req, since, limit := ar.xparseChangesRequest(args)

	var resp jmap.ChangesResponse
	ar.xdbread(func(tx *bstore.Tx) {
		current := xemailState(tx)

		// Message changes, possibly truncated. We return thread changes for all changed
		// messages we got, the number of threads is at most the number of messages.
		records, truncated := ar.xmessageChangeRecords(tx, since, limit.max)
		// Check that the state is valid, and get the new state. Same logic as for
		// messages.
		r := xcomputeChanges(tx, ar.acc, records, truncated, since, current, limit, prefixEmail)

		// Gather the threads of the messages included in the response. Records after the
		// new state were not included.
		threadIDs := map[int64]bool{}
		for _, rec := range records {
			if rec.ModSeq > r.NewState {
				break
			}
			m := store.Message{ID: rec.ID}
			if err := tx.Get(&m); err != nil {
				panic(fmt.Errorf("get message: %v", err))
			}
			threadIDs[m.ThreadID] = true
		}

		resp = jmap.ChangesResponse{
			AccountID:      ar.accountID,
			OldState:       req.SinceState,
			NewState:       formatState(r.NewState),
			HasMoreChanges: r.HasMoreChanges,
			Created:        []string{},
			Updated:        []string{},
			Destroyed:      []string{},
		}
		for _, threadID := range slices.Sorted(maps.Keys(threadIDs)) {
			id := formatID(prefixThread, threadID)
			l := xthreadMessages(tx, threadID)
			visible := slices.ContainsFunc(l, messageVisible)
			created := !slices.ContainsFunc(l, func(m store.Message) bool { return m.CreateSeq <= since })
			if !visible {
				if !created {
					resp.Destroyed = append(resp.Destroyed, id)
				}
			} else if created {
				resp.Created = append(resp.Created, id)
			} else {
				resp.Updated = append(resp.Updated, id)
			}
		}
	})
	return resp
}
