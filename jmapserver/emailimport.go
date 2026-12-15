package jmapserver

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/mail"
	"os"
	"slices"
	"strings"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/message"
	"github.com/mjl-/mox/store"
)

// emailImport is an EmailImport object of an Email/import request. ../rfc/8621:3263
type emailImport struct {
	BlobID     string          `json:"blobId"`
	MailboxIDs map[string]bool `json:"mailboxIds"`
	Keywords   map[string]bool `json:"keywords"`
	ReceivedAt *string         `json:"receivedAt"`
}

// emailImportResponse is the response for Email/import. ../rfc/8621:3320
type emailImportResponse struct {
	AccountID  string                   `json:"accountId"`
	OldState   *string                  `json:"oldState"`
	NewState   string                   `json:"newState"`
	Created    map[string]any           `json:"created"`
	NotCreated map[string]jmap.SetError `json:"notCreated"`
}

// receivedDate returns the time from the most recent Received header, the first
// in the message.
func receivedDate(h map[string][]string) (time.Time, bool) {
	l := h["Received"]
	if len(l) == 0 {
		return time.Time{}, false
	}
	// The date follows the last semicolon. ../rfc/5321:3270
	i := strings.LastIndex(l[0], ";")
	if i < 0 {
		return time.Time{}, false
	}
	t, err := mail.ParseDate(strings.TrimSpace(l[0][i+1:]))
	return t, err == nil
}

// xprepareImport checks an EmailImport, and copies the message from the blob to
// a temporary file, with bare newlines replaced by crlf.
func (ar *apiRequest) xprepareImport(raw json.RawMessage) (rec *emailCreate, rerr *jmap.SetError) {
	setErr := func(typ string, props []string, format string, args ...any) (*emailCreate, *jmap.SetError) {
		return nil, setErrorf(typ, props, format, args...)
	}

	var ei emailImport
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&ei); err != nil {
		return setErr(jmap.SetErrorInvalidProperties, nil, "parsing email import: %v", err)
	}
	ec := &emailCreate{mailboxIDs: ei.MailboxIDs}
	if len(ei.MailboxIDs) == 0 {
		return setErr(jmap.SetErrorInvalidProperties, []string{"mailboxIds"}, "mailboxIds required")
	}
	kws, err := parseKeywords(ei.Keywords)
	if err != nil {
		return setErr(jmap.SetErrorInvalidProperties, []string{"keywords"}, "%v", err)
	}
	ec.flags, ec.keywords = flagsKeywords(store.Flags{}, kws)
	if ei.ReceivedAt != nil {
		t, err := time.Parse(time.RFC3339, *ei.ReceivedAt)
		if err != nil || !strings.HasSuffix(*ei.ReceivedAt, "Z") {
			return setErr(jmap.SetErrorInvalidProperties, []string{"receivedAt"}, "receivedAt must be UTCDate")
		}
		ec.received = t
	}

	// Blob can be an upload, a message or a part of a message, e.g. an attached
	// message.
	blob, ok := openBlob(ar.ctx, ar.log, ar.acc, ei.BlobID)
	if !ok {
		// ../rfc/8621:3301
		return setErr(jmap.SetErrorInvalidProperties, []string{"blobId"}, "blob not found")
	}
	defer blob.close()

	f, err := store.CreateMessageTemp(ar.log, "jmap-import")
	if err != nil {
		panic(fmt.Errorf("creating temporary file for import: %v", err))
	}
	defer func() {
		if rec == nil {
			store.CloseRemoveTempFile(ar.log, f, "imported message")
		}
	}()
	mw := message.NewWriter(f)
	if _, err := io.Copy(mw, io.LimitReader(blob.reader, ar.maxMsgSize+1)); err != nil {
		panic(fmt.Errorf("copying blob for import: %v", err))
	}
	if mw.Size > ar.maxMsgSize {
		size := ar.maxMsgSize
		return nil, &jmap.SetError{Type: jmap.SetErrorTooLarge, Description: fmt.Sprintf("message too large, max %d bytes", size), MaxSize: &size}
	}
	ec.size = mw.Size

	p, err := message.Parse(ar.log.Logger, false, f)
	if err != nil {
		return setErr(jmap.SetErrorInvalidEmail, nil, "parsing message: %v", err)
	}
	h, err := p.Header()
	if err != nil || len(h) == 0 {
		// ../rfc/8621:3311
		return setErr(jmap.SetErrorInvalidEmail, nil, "message has no valid header")
	}
	if ec.received.IsZero() {
		// Default is the time from the most recent Received header, or now.
		// ../rfc/8621:3275
		if t, ok := receivedDate(h); ok {
			ec.received = t
		} else {
			ec.received = time.Now()
		}
	}
	ec.file = f
	return ec, nil
}

// methodEmailImport implements Email/import, adding messages from blobs.
// Duplicates are allowed. ../rfc/8621:3244
func methodEmailImport(ar *apiRequest, args json.RawMessage) any {
	var req struct {
		AccountID string                     `json:"accountId"`
		IfInState *string                    `json:"ifInState"`
		Emails    map[string]json.RawMessage `json:"emails"`
	}
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	if len(req.Emails) > maxObjectsInSet {
		xmethodErrorf(jmap.ErrorRequestTooLarge, "too many emails, %d, max %d", len(req.Emails), maxObjectsInSet)
	}

	resp := emailImportResponse{AccountID: ar.accountID}
	created := map[string]any{}
	notCreated := map[string]jmap.SetError{}

	// Copy the messages before getting the lock and starting the transaction.
	imports := map[string]*emailCreate{}
	defer func() {
		for _, ec := range imports {
			store.CloseRemoveTempFile(ar.log, ec.file, "imported message")
		}
	}()
	for _, cid := range slices.Sorted(maps.Keys(req.Emails)) {
		ec, serr := ar.xprepareImport(req.Emails[cid])
		if serr != nil {
			notCreated[cid] = *serr
		} else {
			imports[cid] = ec
		}
	}

	var changes []store.Change
	// Message files of added messages, to remove if the transaction fails.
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
			if req.IfInState != nil && *req.IfInState != oldState {
				xmethodErrorf(jmap.ErrorStateMismatch, "state is %s", oldState)
			}

			var modseq store.ModSeq
			for _, cid := range slices.Sorted(maps.Keys(imports)) {
				if modseq == 0 {
					var err error
					if modseq, err = ar.acc.NextModSeq(tx); err != nil {
						panic(fmt.Errorf("next modseq: %v", err))
					}
				}
				m, l, serr := ar.xaddEmail(tx, imports[cid], modseq)
				if serr != nil {
					notCreated[cid] = *serr
					continue
				}
				cleanupIDs = append(cleanupIDs, m.ID)
				changes = append(changes, l...)
				id := formatID(prefixEmail, m.ID)
				ar.createdIDs[cid] = id
				created[cid] = map[string]any{
					"id":       id,
					"blobId":   formatID(prefixBlob, m.ID),
					"threadId": formatID(prefixThread, m.ThreadID),
					"size":     m.Size,
				}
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
	return resp
}
