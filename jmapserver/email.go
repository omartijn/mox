package jmapserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

// Messages with the \Deleted flag are not visible in JMAP. ../rfc/8621:1373
func messageVisible(m store.Message) bool {
	return !m.Expunged && !m.Deleted
}

// xemailState returns the current state for emails: the highest modseq of all
// messages, including expunged messages.
func xemailState(tx *bstore.Tx) store.ModSeq {
	m, err := bstore.QueryTx[store.Message](tx).SortDesc("ModSeq").Limit(1).Get()
	if err == bstore.ErrAbsent {
		return 0
	} else if err != nil {
		panic(fmt.Errorf("get message with highest modseq: %v", err))
	}
	return m.ModSeq
}

// xemailDeliveryState returns the current state for the "EmailDelivery" push
// type, which must change when a new email is added, and should not change for
// other changes. We use the highest CreateSeq of visible messages. It also changes
// when the most recently added message is removed, which is harmless.
// ../rfc/8621:434
func xemailDeliveryState(tx *bstore.Tx) store.ModSeq {
	var r store.ModSeq
	q := bstore.QueryTx[store.Message](tx)
	q.FilterEqual("Expunged", false)
	q.FilterEqual("Deleted", false)
	q.SortDesc("CreateSeq")
	q.Limit(1)
	m, err := q.Get()
	if err == nil {
		r = m.CreateSeq
	} else if err != bstore.ErrAbsent {
		panic(fmt.Errorf("get message with highest createseq: %v", err))
	}
	return r
}

// emailKeywords returns the JMAP keywords for a message. System flags are
// translated to their "$" form. Keywords are already stored in lower case.
// ../rfc/8621:1358
func emailKeywords(m store.Message) map[string]bool {
	kw := map[string]bool{}
	for _, x := range []struct {
		set     bool
		keyword string
	}{
		{m.Seen, "$seen"},
		{m.Answered, "$answered"},
		{m.Flagged, "$flagged"},
		{m.Draft, "$draft"},
		{m.Forwarded, "$forwarded"},
		{m.Junk, "$junk"},
		{m.Notjunk, "$notjunk"},
		{m.Phishing, "$phishing"},
		{m.MDNSent, "$mdnsent"},
	} {
		if x.set {
			kw[x.keyword] = true
		}
	}
	for _, k := range m.Keywords {
		kw[k] = true
	}
	return kw
}

// formatUTCDate formats a time as UTCDate: UTC, upper case letters, no fractional
// seconds when zero. We always omit fractional seconds. ../rfc/8620:346
func formatUTCDate(t time.Time) string {
	return t.UTC().Truncate(time.Second).Format("2006-01-02T15:04:05Z")
}

// Properties of an email that can be fetched, in addition to "header:..."
// properties. ../rfc/8621:1239
//
// todo: body properties.
var emailProperties = []string{"id", "blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt", "headers", "messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt"}

// Properties returned when the request does not specify properties. Not all
// properties, the body structure is not included. ../rfc/8621:2360
var emailDefaultProperties = []string{"id", "blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt", "messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt"}

// Convenience properties for header fields in a parsed form. ../rfc/8621:1858
var emailHeaderProperties = map[string]headerProperty{
	"messageId":  {"message-id", formMessageIDs, false},
	"inReplyTo":  {"in-reply-to", formMessageIDs, false},
	"references": {"references", formMessageIDs, false},
	"sender":     {"sender", formAddresses, false},
	"from":       {"from", formAddresses, false},
	"to":         {"to", formAddresses, false},
	"cc":         {"cc", formAddresses, false},
	"bcc":        {"bcc", formAddresses, false},
	"replyTo":    {"reply-to", formAddresses, false},
	"subject":    {"subject", formText, false},
	"sentAt":     {"date", formDate, false},
}

// xcheckEmailProperties checks the requested properties, which can include
// "header:..." properties.
func xcheckEmailProperties(properties []string) []string {
	var l []string
	for _, p := range properties {
		if _, ok := parseHeaderProperty(p); ok {
			continue
		}
		l = append(l, p)
	}
	xcheckProperties(l, emailProperties)
	if !slices.Contains(properties, "id") {
		properties = append([]string{"id"}, properties...)
	}
	return properties
}

// EmailGetRequest is the request for Email/get, with additional arguments.
// ../rfc/8621:2309
type emailGetRequest struct {
	jmap.GetRequest
	BodyProperties      []string `json:"bodyProperties"`
	FetchTextBodyValues bool     `json:"fetchTextBodyValues"`
	FetchHTMLBodyValues bool     `json:"fetchHTMLBodyValues"`
	FetchAllBodyValues  bool     `json:"fetchAllBodyValues"`
	MaxBodyValueBytes   int64    `json:"maxBodyValueBytes"`
}

// xmessageHeaderFields returns the header fields of a message.
func (ar *apiRequest) xmessageHeaderFields(m store.Message) []headerField {
	mr := ar.acc.MessageReader(m)
	defer func() {
		err := mr.Close()
		ar.log.Check(err, "closing message reader")
	}()
	p, err := m.LoadPart(mr)
	if err != nil {
		panic(fmt.Errorf("load message part: %v", err))
	}
	header, err := io.ReadAll(p.HeaderReader())
	if err != nil {
		panic(fmt.Errorf("reading message header: %v", err))
	}
	return parseHeaderFields(header)
}

// emailProps returns the requested properties for a message.
func (ar *apiRequest) emailProps(m store.Message, properties []string) map[string]any {
	// Header fields are only read from the message file when needed.
	var fields []headerField
	headers := func() []headerField {
		if fields == nil {
			fields = ar.xmessageHeaderFields(m)
		}
		return fields
	}

	r := map[string]any{}
	for _, p := range properties {
		switch p {
		case "id":
			r[p] = formatID(prefixEmail, m.ID)
		case "blobId":
			r[p] = formatID(prefixBlob, m.ID)
		case "threadId":
			r[p] = formatID(prefixThread, m.ThreadID)
		case "mailboxIds":
			// A message is always in a single mailbox in mox.
			r[p] = map[string]bool{formatID(prefixMailbox, m.MailboxID): true}
		case "keywords":
			r[p] = emailKeywords(m)
		case "size":
			r[p] = m.Size
		case "receivedAt":
			r[p] = formatUTCDate(m.Received)
		case "headers":
			l := []jmap.EmailHeader{}
			for _, f := range headers() {
				l = append(l, jmap.EmailHeader{Name: f.Name, Value: headerRaw(f.Raw)})
			}
			r[p] = l
		default:
			if hp, ok := emailHeaderProperties[p]; ok {
				r[p] = hp.value(headers())
			} else if hp, ok := parseHeaderProperty(p); ok {
				// Property name in response must be the same as in the request. ../rfc/8621:2425
				r[p] = hp.value(headers())
			} else {
				panic(fmt.Sprintf("unknown property %q", p))
			}
		}
	}
	return r
}

// methodEmailGet implements Email/get. ../rfc/8621:2309
func methodEmailGet(ar *apiRequest, args json.RawMessage) any {
	var req emailGetRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	if req.Properties == nil {
		req.Properties = emailDefaultProperties
	}
	properties := xcheckEmailProperties(req.Properties)
	if req.MaxBodyValueBytes < 0 {
		xmethodErrorf(jmap.ErrorInvalidArguments, "maxBodyValueBytes must be >= 0")
	}

	resp := jmap.GetResponse[map[string]any]{
		AccountID: ar.accountID,
		List:      []map[string]any{},
		NotFound:  []string{},
	}

	ar.xdbread(func(tx *bstore.Tx) {
		resp.State = formatState(xemailState(tx))

		if req.IDs == nil {
			// Fetching all emails is allowed if there aren't too many. ../rfc/8620:1599
			q := bstore.QueryTx[store.Message](tx)
			q.FilterEqual("Expunged", false)
			q.FilterEqual("Deleted", false)
			q.SortAsc("ID")
			q.Limit(maxObjectsInGet + 1)
			l, err := q.List()
			if err != nil {
				panic(fmt.Errorf("listing messages: %v", err))
			}
			if len(l) > maxObjectsInGet {
				xmethodErrorf(jmap.ErrorRequestTooLarge, "too many emails, max %d, request by id", maxObjectsInGet)
			}
			for _, m := range l {
				resp.List = append(resp.List, ar.emailProps(m, properties))
			}
			return
		}

		for _, id := range xgetIDs(req.IDs) {
			msgID, ok := parseID(prefixEmail, id)
			var m store.Message
			if ok {
				m = store.Message{ID: msgID}
				err := tx.Get(&m)
				if errors.Is(err, bstore.ErrAbsent) {
					ok = false
				} else if err != nil {
					panic(fmt.Errorf("get message: %v", err))
				}
			}
			if !ok || !messageVisible(m) {
				resp.NotFound = append(resp.NotFound, id)
				continue
			}
			resp.List = append(resp.List, ar.emailProps(m, properties))
		}
	})
	return resp
}

// xmessageChangeRecords returns records for messages with a modseq > since, with
// at most maxChanges records that result in an id in the response (records for
// messages created and removed since the old state do not), plus records with the
// same modseq as the last. The returned bool indicates if there are more changes.
func (ar *apiRequest) xmessageChangeRecords(tx *bstore.Tx, since store.ModSeq, maxChanges int) (records []changeRecord, truncated bool) {
	q := bstore.QueryTx[store.Message](tx)
	q.FilterGreater("ModSeq", since)
	q.SortAsc("ModSeq")
	defer func() {
		err := q.Close()
		ar.log.Check(err, "closing query")
	}()
	var n int
	for {
		m, err := q.Next()
		if err == bstore.ErrAbsent {
			break
		} else if err != nil {
			panic(fmt.Errorf("listing changed messages: %v", err))
		}
		if n >= maxChanges && m.ModSeq != records[len(records)-1].ModSeq {
			truncated = true
			break
		}
		gone := !messageVisible(m)
		records = append(records, changeRecord{m.ID, m.CreateSeq, m.ModSeq, gone})
		if !gone || m.CreateSeq <= since {
			n++
		}
	}
	return
}

// methodEmailChanges implements Email/changes. ../rfc/8621:2494
func methodEmailChanges(ar *apiRequest, args json.RawMessage) any {
	req, since, limit := ar.xparseChangesRequest(args)

	var resp jmap.ChangesResponse
	ar.xdbread(func(tx *bstore.Tx) {
		current := xemailState(tx)
		records, truncated := ar.xmessageChangeRecords(tx, since, limit.max)
		r := xcomputeChanges(tx, ar.acc, records, truncated, since, current, limit, prefixEmail)
		resp = jmap.ChangesResponse{
			AccountID:      ar.accountID,
			OldState:       req.SinceState,
			NewState:       formatState(r.NewState),
			HasMoreChanges: r.HasMoreChanges,
			Created:        r.Created,
			Updated:        r.Updated,
			Destroyed:      r.Destroyed,
		}
	})
	return resp
}
