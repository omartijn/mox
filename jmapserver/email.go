package jmapserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"slices"
	"strings"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/message"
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
var emailProperties = []string{"id", "blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt", "headers", "messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt", "bodyStructure", "bodyValues", "textBody", "htmlBody", "attachments", "hasAttachment", "preview"}

// Properties returned when the request does not specify properties. Not all
// properties, the body structure is not included. ../rfc/8621:2360
var emailDefaultProperties = []string{"id", "blobId", "threadId", "mailboxIds", "keywords", "size", "receivedAt", "messageId", "inReplyTo", "references", "sender", "from", "to", "cc", "bcc", "replyTo", "subject", "sentAt", "hasAttachment", "preview", "bodyValues", "textBody", "htmlBody", "attachments"}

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

// emailData gives access to the parsed structure and contents of a message,
// opening the message file only when needed.
type emailData struct {
	ar     *apiRequest
	m      store.Message
	mr     *store.MsgReader
	part   *message.Part
	fields []headerField
	root   *bodyPart

	textBody, htmlBody, attachments []*bodyPart
}

func (ed *emailData) close() {
	if ed.mr != nil {
		err := ed.mr.Close()
		ed.ar.log.Check(err, "closing message reader")
		ed.mr = nil
	}
}

// xpart returns the parsed message, with the message file as reader.
func (ed *emailData) xpart() *message.Part {
	if ed.part == nil {
		ed.mr = ed.ar.acc.MessageReader(ed.m)
		p, err := ed.m.LoadPart(ed.mr)
		if err != nil {
			panic(fmt.Errorf("load message part: %v", err))
		}
		ed.part = &p
	}
	return ed.part
}

// xheaders returns the header fields of the message.
func (ed *emailData) xheaders() []headerField {
	if ed.fields == nil {
		header, err := io.ReadAll(ed.xpart().HeaderReader())
		if err != nil {
			panic(fmt.Errorf("reading message header: %v", err))
		}
		ed.fields = parseHeaderFields(header)
	}
	return ed.fields
}

// xstructure returns the body structure and the derived lists of parts.
func (ed *emailData) xstructure() *bodyPart {
	if ed.root == nil {
		ed.root = bodyStructure(ed.xpart())
		ed.textBody, ed.htmlBody, ed.attachments = bodyLists(ed.root)
	}
	return ed.root
}

// xbodyValues returns the decoded values of the text parts in the requested lists.
func (ed *emailData) xbodyValues(req emailGetRequest) map[string]bodyValue {
	ed.xstructure()
	r := map[string]bodyValue{}
	add := func(bp *bodyPart) {
		if bp.PartID == "" || !strings.HasPrefix(bp.Type, "text/") {
			return
		}
		if _, ok := r[bp.PartID]; !ok {
			r[bp.PartID] = bp.xbodyValue(req.MaxBodyValueBytes)
		}
	}
	if req.FetchAllBodyValues {
		ed.root.walk(add)
	}
	if req.FetchTextBodyValues {
		for _, bp := range ed.textBody {
			add(bp)
		}
	}
	if req.FetchHTMLBodyValues {
		for _, bp := range ed.htmlBody {
			add(bp)
		}
	}
	return r
}

// xpreview returns the preview, from the database if available, otherwise
// generated. ../rfc/8621:2135
//
// todo: store generated previews, like the webmail does.
func (ed *emailData) xpreview() string {
	if ed.m.Preview != nil {
		return previewText(*ed.m.Preview)
	}
	s, err := ed.xpart().Preview(ed.ar.log)
	if err != nil {
		ed.ar.log.Debugx("generating preview", err, slog.Int64("msgid", ed.m.ID))
	}
	return previewText(s)
}

// emailProps returns the requested properties for a stored message.
func (ar *apiRequest) emailProps(m store.Message, req emailGetRequest, properties, bodyProperties []string) map[string]any {
	// The message file is only opened when needed.
	ed := &emailData{ar: ar, m: m}
	defer ed.close()
	return ed.props(&m, formatID(prefixBlob, m.ID), m.Size, req, properties, bodyProperties)
}

// props returns the requested properties of the message, with blobID as blob id
// of the message, and as base for blob ids of its parts. For messages parsed with
// Email/parse, m is nil, and the metadata properties are null. ../rfc/8621:3343
func (ed *emailData) props(m *store.Message, blobID string, size int64, req emailGetRequest, properties, bodyProperties []string) map[string]any {
	headers := ed.xheaders
	partList := func(l []*bodyPart) []any {
		r := []any{}
		for _, bp := range l {
			r = append(r, bp.xprops(blobID, bodyProperties, false))
		}
		return r
	}

	r := map[string]any{}
	for _, p := range properties {
		switch p {
		case "id", "threadId", "mailboxIds", "keywords", "receivedAt":
			if m == nil {
				r[p] = nil
				continue
			}
			switch p {
			case "id":
				r[p] = formatID(prefixEmail, m.ID)
			case "threadId":
				r[p] = formatID(prefixThread, m.ThreadID)
			case "mailboxIds":
				// A message is always in a single mailbox in mox.
				r[p] = map[string]bool{formatID(prefixMailbox, m.MailboxID): true}
			case "keywords":
				r[p] = emailKeywords(*m)
			case "receivedAt":
				r[p] = formatUTCDate(m.Received)
			}
		case "blobId":
			r[p] = blobID
		case "size":
			r[p] = size
		case "headers":
			l := []jmap.EmailHeader{}
			for _, f := range headers() {
				l = append(l, jmap.EmailHeader{Name: f.Name, Value: headerRaw(f.Raw)})
			}
			r[p] = l
		case "bodyStructure":
			r[p] = ed.xstructure().xprops(blobID, bodyProperties, true)
		case "bodyValues":
			r[p] = ed.xbodyValues(req)
		case "textBody":
			ed.xstructure()
			r[p] = partList(ed.textBody)
		case "htmlBody":
			ed.xstructure()
			r[p] = partList(ed.htmlBody)
		case "attachments":
			ed.xstructure()
			r[p] = partList(ed.attachments)
		case "hasAttachment":
			ed.xstructure()
			r[p] = hasAttachment(ed.attachments)
		case "preview":
			r[p] = ed.xpreview()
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
	bodyProperties := xcheckBodyProperties(req.BodyProperties)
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
				resp.List = append(resp.List, ar.emailProps(m, req, properties, bodyProperties))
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
			resp.List = append(resp.List, ar.emailProps(m, req, properties, bodyProperties))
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
