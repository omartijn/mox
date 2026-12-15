package jmapserver

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"slices"
	"strconv"
	"strings"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/dkim"
	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/message"
	"github.com/mjl-/mox/mox-"
	"github.com/mjl-/mox/queue"
	"github.com/mjl-/mox/smtp"
	"github.com/mjl-/mox/store"
)

// Email submissions add the message to the queue for delivery. Submissions are
// stored in the account, with their queue message ids. The delivery status is
// read from the queue. Changing the email after creating the submission, e.g.
// moving it to the Sent mailbox, is done with onSuccessUpdateEmail.
//
// Delayed sending, with the SMTP FUTURERELEASE parameters, is only possible
// when configured with JMAPMaxDelayedSend. Until the message is released from the
// queue, the submission can be canceled, for "undo send".

const prefixSubmission = "s"

// submissionCapabilities returns the capabilities for the session. Delayed
// sending is only announced when configured. The FUTURERELEASE extension only has
// the maximum interval as argument, the maximum date-time would change the
// session state all the time. ../rfc/8621:358 ../rfc/4865:120
func submissionCapabilities() jmap.SubmissionCapabilities {
	c := jmap.SubmissionCapabilities{SubmissionExtensions: map[string][]string{}}
	if d := mox.Conf.Static.JMAPMaxDelayedSend; d > 0 {
		c.MaxDelayedSend = int64(d / time.Second)
		c.SubmissionExtensions["FUTURERELEASE"] = []string{fmt.Sprintf("%d", c.MaxDelayedSend)}
	}
	return c
}

var submissionProperties = []string{"id", "identityId", "emailId", "threadId", "envelope", "sendAt", "undoStatus", "deliveryStatus", "dsnBlobIds", "mdnBlobIds"}

// implicitCall is returned by a method that requires an implicit method call
// after its own response. ../rfc/8621:4551
type implicitCall struct {
	response any    // Of the method itself.
	method   string // Implicit method to call.
	args     any    // Arguments for the implicit method.
}

// ../rfc/8621:4520
func methodEmailSubmissionSet(ar *apiRequest, args json.RawMessage) any {
	var req struct {
		jmap.SetRequest
		OnSuccessUpdateEmail  map[string]map[string]json.RawMessage `json:"onSuccessUpdateEmail"`
		OnSuccessDestroyEmail []string                              `json:"onSuccessDestroyEmail"`
	}
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	xcheckSetSize(req.Create, req.Update, req.Destroy)

	var oldState string
	ar.xdbread(func(tx *bstore.Tx) {
		oldState = submissionsState(ar.xsubmissionViews(tx))
	})
	if req.IfInState != nil && *req.IfInState != oldState {
		xmethodErrorf(jmap.ErrorStateMismatch, "state is %s", oldState)
	}

	resp := jmap.SetResponse{AccountID: ar.accountID, OldState: &oldState}
	notCreated := map[string]jmap.SetError{}
	created := map[string]any{}
	updated := map[string]any{}
	notUpdated := map[string]jmap.SetError{}
	notDestroyed := map[string]jmap.SetError{}

	// Email ids for the submission ids (including creation references) that were
	// successfully created, updated or destroyed.
	emailIDs := map[string]string{}

	for _, cid := range slices.Sorted(maps.Keys(req.Create)) {
		sub, serr := ar.xsubmit(req.Create[cid])
		if serr != nil {
			notCreated[cid] = *serr
			continue
		}
		id := formatID(prefixSubmission, sub.ID)
		ar.createdIDs[cid] = id
		emailIDs["#"+cid] = formatID(prefixEmail, sub.MessageID)
		emailIDs[id] = formatID(prefixEmail, sub.MessageID)
		undoStatus := "final"
		if sub.SendAt.After(time.Now()) {
			undoStatus = "pending"
		}
		// Server-set properties. ../rfc/8620:2037
		created[cid] = map[string]any{
			"id":             id,
			"threadId":       formatID(prefixThread, sub.ThreadID),
			"sendAt":         formatUTCDate(sub.SendAt),
			"undoStatus":     undoStatus,
			"deliveryStatus": nil,
			"dsnBlobIds":     []string{},
			"mdnBlobIds":     []string{},
		}
	}

	// lookup returns the submission for an id, which can be a creation reference.
	lookup := func(id string) (submissionView, bool) {
		rid, ok := ar.resolveID(id)
		if !ok {
			return submissionView{}, false
		}
		n, ok := parseID(prefixSubmission, rid)
		if !ok {
			return submissionView{}, false
		}
		var views []submissionView
		ar.xdbread(func(tx *bstore.Tx) {
			views = ar.xsubmissionViews(tx)
		})
		i := slices.IndexFunc(views, func(v submissionView) bool { return v.sub.ID == n })
		if i < 0 {
			return submissionView{}, false
		}
		return views[i], true
	}

	// Only undoStatus can be changed, to cancel delivery. ../rfc/8621:4241
	for _, id := range slices.Sorted(maps.Keys(req.Update)) {
		v, ok := lookup(id)
		if !ok {
			notUpdated[id] = jmap.SetError{Type: jmap.SetErrorNotFound}
			continue
		}
		if serr := ar.xupdateSubmission(v, req.Update[id]); serr != nil {
			notUpdated[id] = *serr
			continue
		}
		updated[id] = nil
		emailIDs[id] = formatID(prefixEmail, v.sub.MessageID)
	}

	// Destroying a submission does not cancel delivery. ../rfc/8621:4575
	var destroyed []string
	for _, id := range req.Destroy {
		v, ok := lookup(id)
		if !ok {
			notDestroyed[id] = jmap.SetError{Type: jmap.SetErrorNotFound}
			continue
		}
		if err := ar.acc.DB.Delete(ar.ctx, &store.EmailSubmission{ID: v.sub.ID}); err != nil {
			panic(fmt.Errorf("removing submission: %v", err))
		}
		destroyed = append(destroyed, id)
		emailIDs[id] = formatID(prefixEmail, v.sub.MessageID)
	}

	// Remove old submissions.
	_, err := bstore.QueryDB[store.EmailSubmission](ar.ctx, ar.acc.DB).FilterLess("SendAt", time.Now().Add(-submissionKeep)).Delete()
	if err != nil && !errors.Is(err, bstore.ErrAbsent) {
		panic(fmt.Errorf("removing old submissions: %v", err))
	}

	ar.xdbread(func(tx *bstore.Tx) {
		resp.NewState = submissionsState(ar.xsubmissionViews(tx))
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
	if len(destroyed) > 0 {
		resp.Destroyed = destroyed
	}
	if len(notDestroyed) > 0 {
		resp.NotDestroyed = notDestroyed
	}

	// Implicit Email/set for successful changes. ../rfc/8621:4551
	update := map[string]map[string]json.RawMessage{}
	for id, patch := range req.OnSuccessUpdateEmail {
		if emailID, ok := emailIDs[id]; ok {
			update[emailID] = patch
		}
	}
	var destroy []string
	for _, id := range req.OnSuccessDestroyEmail {
		if emailID, ok := emailIDs[id]; ok && !slices.Contains(destroy, emailID) {
			destroy = append(destroy, emailID)
		}
	}
	if len(update) == 0 && len(destroy) == 0 {
		return resp
	}
	emailSet := jmap.SetRequest{AccountID: ar.accountID, Destroy: destroy}
	if len(update) > 0 {
		emailSet.Update = update
	}
	return implicitCall{resp, "Email/set", emailSet}
}

// xupdateSubmission applies an update to a submission. Only setting undoStatus
// to "canceled" is possible, while the message hasn't been released from the
// queue. Other properties can be present if unchanged.
func (ar *apiRequest) xupdateSubmission(v submissionView, patch map[string]json.RawMessage) *jmap.SetError {
	cur := v.jmap()
	var cancel bool
	for _, k := range slices.Sorted(maps.Keys(patch)) {
		if k == "undoStatus" {
			var undo string
			if err := json.Unmarshal(patch[k], &undo); err != nil || undo != "canceled" && undo != cur.UndoStatus {
				return setErrorf(jmap.SetErrorInvalidProperties, []string{k}, "undoStatus can only be set to canceled")
			}
			cancel = undo == "canceled" && cur.UndoStatus != "canceled"
			continue
		}
		var curValue map[string]json.RawMessage
		if slices.Contains(submissionProperties, k) {
			curValue = filterProperties(cur, []string{k})
		}
		var newValue any
		if curValue == nil || json.Unmarshal(patch[k], &newValue) != nil || !jsonEqual(newValue, curValue[k]) {
			return setErrorf(jmap.SetErrorInvalidProperties, []string{k}, "property %q cannot be changed", k)
		}
	}
	if !cancel {
		return nil
	}
	if cur.UndoStatus != "pending" {
		return setErrorf(jmap.SetErrorCannotUnsend, nil, "message has been released for delivery")
	}

	// Remove the messages from the queue, if they still haven't been released.
	n, err := queue.Drop(ar.ctx, ar.log, queue.Filter{IDs: v.sub.QueueMsgIDs, Account: ar.acc.Name, NextAttempt: ">now"})
	if err != nil {
		panic(fmt.Errorf("removing messages from queue: %v", err))
	}
	if n == 0 {
		return setErrorf(jmap.SetErrorCannotUnsend, nil, "message has been released for delivery")
	}
	// If only some recipients could be canceled, it was too late for the others.
	// The message was not delivered to the ones we canceled, so we still mark the
	// submission as canceled.
	if n != len(v.sub.QueueMsgIDs) {
		ar.log.Info("canceled delivery to only some recipients", slog.Int("canceled", n), slog.Int("recipients", len(v.sub.QueueMsgIDs)))
	}
	err = ar.acc.DB.Write(ar.ctx, func(tx *bstore.Tx) error {
		sub := store.EmailSubmission{ID: v.sub.ID}
		if err := tx.Get(&sub); err != nil {
			return err
		}
		sub.Canceled = true
		return tx.Update(&sub)
	})
	if err != nil {
		panic(fmt.Errorf("marking submission as canceled: %v", err))
	}
	ar.log.Info("message delivery canceled", slog.Int64("submissionid", v.sub.ID))
	return nil
}

// headerAddresses returns the addresses in all header fields with the name.
func headerAddresses(fields []headerField, name string) (l []jmap.EmailAddress, n int) {
	for _, f := range fields {
		if strings.EqualFold(f.Name, name) {
			n++
			for _, g := range headerAddressGroups(f.Raw) {
				l = append(l, g.Addresses...)
			}
		}
	}
	return l, n
}

// writeHeaderWithout writes the header section to w, without the fields named
// name, with their continuation lines.
func writeHeaderWithout(w io.Writer, header []byte, name string) error {
	for len(header) > 0 {
		end := 0
		for {
			i := bytes.IndexByte(header[end:], '\n')
			if i < 0 {
				end = len(header)
				break
			}
			end += i + 1
			if end >= len(header) || header[end] != ' ' && header[end] != '\t' {
				break
			}
		}
		field := header[:end]
		header = header[end:]
		k, _, ok := bytes.Cut(field, []byte(":"))
		if ok && strings.EqualFold(string(bytes.TrimRight(k, " \t")), name) {
			continue
		}
		if _, err := w.Write(field); err != nil {
			return err
		}
	}
	return nil
}

// xsubmit validates an EmailSubmission to create, adds the message to the
// queue, and stores the submission.
func (ar *apiRequest) xsubmit(raw json.RawMessage) (rsub store.EmailSubmission, rerr *jmap.SetError) {
	defer func() {
		x := recover()
		if x == nil {
			return
		}
		if ce, ok := x.(createError); ok {
			rsub, rerr = store.EmailSubmission{}, &ce.err
			return
		}
		panic(x)
	}()
	xerr := func(typ string, props []string, format string, args ...any) {
		panic(createError{jmap.SetError{Type: typ, Properties: props, Description: fmt.Sprintf(format, args...)}})
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		xcreateErrorf(nil, "email submission must be an object")
	}
	var identityID, emailID string
	var envelope *jmap.Envelope
	for _, k := range slices.Sorted(maps.Keys(obj)) {
		v := obj[k]
		var err error
		switch k {
		case "identityId":
			err = json.Unmarshal(v, &identityID)
		case "emailId":
			err = json.Unmarshal(v, &emailID)
		case "envelope":
			dec := json.NewDecoder(bytes.NewReader(v))
			dec.DisallowUnknownFields()
			err = dec.Decode(&envelope)
		default:
			if slices.Contains(submissionProperties, k) {
				xcreateErrorf([]string{k}, "property %q is set by server", k)
			}
			xcreateErrorf([]string{k}, "unknown property %q", k)
		}
		if err != nil {
			xcreateErrorf([]string{k}, "parsing %s: %v", k, err)
		}
	}

	// ../rfc/8621:4586
	identities := ar.xidentities()
	i := slices.IndexFunc(identities, func(ident jmap.Identity) bool { return ident.ID == identityID })
	if i < 0 {
		xcreateErrorf([]string{"identityId"}, "unknown identity")
	}
	identity := identities[i]

	var m store.Message
	rid, ok := ar.resolveID(emailID)
	if ok {
		m.ID, ok = parseID(prefixEmail, rid)
	}
	if ok {
		err := ar.acc.DB.Get(ar.ctx, &m)
		if errors.Is(err, bstore.ErrAbsent) || err == nil && !messageVisible(m) {
			ok = false
		} else if err != nil {
			panic(fmt.Errorf("get message: %v", err))
		}
	}
	if !ok {
		xcreateErrorf([]string{"emailId"}, "unknown email")
	}

	// ../rfc/8621:4581
	if m.Size > ar.maxMsgSize {
		maxSize := ar.maxMsgSize
		panic(createError{jmap.SetError{Type: jmap.SetErrorTooLarge, MaxSize: &maxSize, Description: "message too large"}})
	}

	mr := ar.acc.MessageReader(m)
	defer func() {
		err := mr.Close()
		ar.log.Check(err, "closing message reader")
	}()
	p, err := m.LoadPart(mr)
	if err != nil {
		panic(fmt.Errorf("load message part: %v", err))
	}
	header := make([]byte, p.BodyOffset-p.HeaderOffset)
	if _, err := mr.ReadAt(header, p.HeaderOffset); err != nil {
		panic(fmt.Errorf("reading message header: %v", err))
	}
	fields := parseHeaderFields(header)

	// The From header must have a single address that the account may send as.
	parseOne := func(prop string) (smtp.Address, int) {
		l, n := headerAddresses(fields, prop)
		if n == 0 {
			return smtp.Address{}, 0
		}
		if n > 1 || len(l) != 1 {
			xerr(jmap.SetErrorInvalidEmail, []string{prop}, "%s must have a single address", prop)
		}
		addr, err := smtp.ParseAddress(l[0].Email)
		if err != nil {
			xerr(jmap.SetErrorInvalidEmail, []string{prop}, "parsing %s address: %v", prop, err)
		}
		return addr, n
	}
	from, n := parseOne("from")
	if n == 0 {
		xerr(jmap.SetErrorInvalidEmail, []string{"from"}, "message must have a from address")
	}
	if ok, disabled := mox.AllowMsgFrom(ar.acc.Name, from); disabled {
		xerr(jmap.SetErrorForbiddenToSend, nil, "domain of from address is temporarily disabled")
	} else if !ok {
		xerr(jmap.SetErrorForbiddenFrom, []string{"from"}, "from address not allowed for account")
	}

	// Determine envelope.
	now := time.Now()
	sendAt := now
	var futureReleaseRequest string
	var mailFrom smtp.Address
	var rcpts []smtp.Address
	var invalid []string
	if envelope == nil {
		// ../rfc/8621:4212
		mailFrom = from
		if sender, n := parseOne("sender"); n > 0 {
			mailFrom = sender
		}
		if ok, _ := mox.AllowMsgFrom(ar.acc.Name, mailFrom); !ok {
			if addr, err := smtp.ParseAddress(identity.Email); err == nil {
				mailFrom = addr
			}
		}
		seen := map[string]bool{}
		for _, name := range []string{"to", "cc", "bcc"} {
			l, _ := headerAddresses(fields, name)
			for _, a := range l {
				if seen[a.Email] {
					continue
				}
				seen[a.Email] = true
				if addr, err := smtp.ParseAddress(a.Email); err != nil {
					invalid = append(invalid, a.Email)
				} else {
					rcpts = append(rcpts, addr)
				}
			}
		}
	} else {
		// Only FUTURERELEASE parameters are supported, and only when configured.
		if slices.ContainsFunc(envelope.RcptTo, func(a jmap.Address) bool { return len(a.Parameters) > 0 }) {
			xcreateErrorf([]string{"envelope"}, "smtp rcpt to parameters not supported")
		}
		sendAt, futureReleaseRequest = xfutureRelease(envelope.MailFrom.Parameters, now)
		mailFrom, err = smtp.ParseAddress(envelope.MailFrom.Email)
		if err != nil {
			xerr(jmap.SetErrorForbiddenMailFrom, []string{"envelope"}, "parsing mail from address: %v", err)
		}
		for _, a := range envelope.RcptTo {
			if addr, err := smtp.ParseAddress(a.Email); err != nil {
				invalid = append(invalid, a.Email)
			} else {
				rcpts = append(rcpts, addr)
			}
		}
	}
	if ok, _ := mox.AllowMsgFrom(ar.acc.Name, mailFrom); !ok {
		xerr(jmap.SetErrorForbiddenMailFrom, []string{"envelope"}, "mail from address not allowed for account")
	}
	if len(invalid) > 0 {
		panic(createError{jmap.SetError{Type: jmap.SetErrorInvalidRecipients, InvalidRecipients: invalid, Description: "invalid recipient addresses"}})
	}
	if len(rcpts) == 0 {
		xerr(jmap.SetErrorNoRecipients, nil, "no recipients")
	}
	rcptPaths := make([]smtp.Path, len(rcpts))
	for i, a := range rcpts {
		rcptPaths[i] = a.Path()
	}

	// Check outgoing message rate limit.
	err = ar.acc.DB.Read(ar.ctx, func(tx *bstore.Tx) error {
		msglimit, rcptlimit, err := ar.acc.SendLimitReached(tx, rcptPaths)
		if msglimit >= 0 {
			xerr(jmap.SetErrorForbiddenToSend, nil, "outgoing message rate limit reached")
		} else if rcptlimit >= 0 {
			xerr(jmap.SetErrorForbiddenToSend, nil, "outgoing new recipient rate limit reached")
		}
		return err
	})
	if err != nil {
		panic(fmt.Errorf("checking send limit: %v", err))
	}

	confDom, _ := mox.Conf.Domain(from.Domain)
	if confDom.Disabled {
		xerr(jmap.SetErrorForbiddenToSend, nil, "domain of from address is temporarily disabled")
	}

	smtputf8 := !isASCII(string(header)) || from.Localpart.IsInternational() || mailFrom.Localpart.IsInternational() || slices.ContainsFunc(rcpts, func(a smtp.Address) bool { return a.Localpart.IsInternational() })

	// Write message without Bcc. ../rfc/8621:4562
	dataFile, err := store.CreateMessageTemp(ar.log, "jmap-submit")
	if err != nil {
		panic(fmt.Errorf("creating temporary file: %v", err))
	}
	defer store.CloseRemoveTempFile(ar.log, dataFile, "message to submit")
	if err := writeHeaderWithout(dataFile, header, "bcc"); err != nil {
		panic(fmt.Errorf("writing message header: %v", err))
	}
	body, err := io.ReadAll(io.NewSectionReader(mr, p.BodyOffset, m.Size-p.BodyOffset))
	if err != nil {
		panic(fmt.Errorf("reading message body: %v", err))
	}
	// Stored messages, e.g. added with IMAP APPEND, can have bare carriage returns
	// or newlines, which cannot be sent over SMTP. Better to fail now than in the
	// queue.
	if hasBareCRLF(header) || hasBareCRLF(body) {
		xerr(jmap.SetErrorInvalidEmail, nil, "message has bare carriage return or newline, which cannot be sent")
	}
	if _, err := dataFile.Write(body); err != nil {
		panic(fmt.Errorf("writing message body: %v", err))
	}
	// Messages must end with CRLF for SMTP DATA. Stored messages, e.g. added with
	// IMAP APPEND, may not.
	if len(body) > 0 && !bytes.HasSuffix(body, []byte("\r\n")) {
		if _, err := dataFile.Write([]byte("\r\n")); err != nil {
			panic(fmt.Errorf("writing message end: %v", err))
		}
	}
	has8bit := !isASCII(string(header)) || !isASCII(string(body))
	fi, err := dataFile.Stat()
	if err != nil {
		panic(fmt.Errorf("stat message: %v", err))
	}
	size := fi.Size()

	var dkimHeaders string
	if selectors := mox.DKIMSelectors(confDom.DKIM); len(selectors) > 0 {
		dkimHeaders, err = dkim.Sign(ar.ctx, ar.log.Logger, from.Localpart, from.Domain, selectors, smtputf8, dataFile)
		if err != nil {
			panic(fmt.Errorf("dkim sign: %v", err))
		}
	}

	var messageID, subject string
	for _, f := range fields {
		if strings.EqualFold(f.Name, "message-id") {
			messageID = strings.TrimSpace(unfold(f.Raw))
		} else if strings.EqualFold(f.Name, "subject") {
			subject = headerText(f.Raw)
		}
	}

	// Each queued message gets its own Received header, like submissions through the
	// webmail and webapi.
	recvFrom := message.HeaderCommentDomain(mox.Conf.Static.HostnameDomain, smtputf8)
	recvBy := mox.Conf.Static.HostnameDomain.XName(smtputf8)
	recvID := mox.ReceivedID(mox.CidFromCtx(ar.ctx))
	recvHdrFor := func(rcptTo string) string {
		recvHdr := &message.HeaderWriter{}
		recvHdr.Add(" ", "Received:", "from", recvFrom, "by", recvBy, "id", recvID) // ../rfc/5321:3158
		recvHdr.Add(" ", "for", "<"+rcptTo+">;", time.Now().Format(message.RFC5322Z))
		return recvHdr.String()
	}

	accConf, _ := ar.acc.Conf()
	loginAddr, err := smtp.ParseAddress(ar.loginAddress)
	if err != nil {
		panic(fmt.Errorf("parsing login address: %v", err))
	}
	useFromID := slices.Contains(accConf.ParsedFromIDLoginAddresses, loginAddr) && len(confDom.LocalpartCatchallSeparatorsEffective) > 0
	var localpartBase string
	if useFromID {
		localpartBase = strings.SplitN(string(mailFrom.Localpart), confDom.LocalpartCatchallSeparatorsEffective[0], 2)[0]
	}
	qml := make([]queue.Msg, len(rcptPaths))
	for i, rcpt := range rcptPaths {
		fp := mailFrom.Path()
		var fromID string
		if useFromID {
			fromID = xrandomID(16)
			fp.Localpart = smtp.Localpart(localpartBase + confDom.LocalpartCatchallSeparatorsEffective[0] + fromID)
		}
		var recvRcpt string
		if len(rcptPaths) == 1 {
			recvRcpt = rcpt.XString(smtputf8)
		}
		prefix := recvHdrFor(recvRcpt) + dkimHeaders
		qm := queue.MakeMsg(fp, rcpt, has8bit, smtputf8, int64(len(prefix))+size, messageID, []byte(prefix), nil, now, subject)
		qm.FromID = fromID
		if futureReleaseRequest != "" {
			qm.NextAttempt = sendAt
			qm.FutureReleaseRequest = futureReleaseRequest
		}
		qml[i] = qm
	}
	if err := queue.Add(ar.ctx, ar.log, ar.acc.Name, dataFile, qml...); err != nil {
		panic(fmt.Errorf("adding message to queue: %v", err))
	}
	ar.log.Info("message submitted for delivery", slog.Int64("msgid", m.ID), slog.Int("recipients", len(rcptPaths)), slog.Time("sendat", sendAt))

	// Store the submission, with the envelope as used.
	env := jmap.Envelope{MailFrom: jmap.Address{Email: mailFrom.String()}}
	if envelope != nil {
		env.MailFrom.Parameters = envelope.MailFrom.Parameters
	}
	sub := store.EmailSubmission{
		IdentityID: identityID,
		MessageID:  m.ID,
		ThreadID:   m.ThreadID,
		SendAt:     sendAt,
	}
	for i, a := range rcpts {
		env.RcptTo = append(env.RcptTo, jmap.Address{Email: a.String()})
		sub.Recipients = append(sub.Recipients, a.String())
		sub.QueueMsgIDs = append(sub.QueueMsgIDs, qml[i].ID)
	}
	envBuf, err := json.Marshal(env)
	if err != nil {
		panic(fmt.Errorf("marshal envelope: %v", err))
	}
	sub.Envelope = string(envBuf)
	if err := ar.acc.DB.Insert(ar.ctx, &sub); err != nil {
		panic(fmt.Errorf("storing submission: %v", err))
	}
	return sub, nil
}

// xfutureRelease parses the SMTP FUTURERELEASE parameters for MAIL FROM, HOLDFOR
// or HOLDUNTIL, returning when to release the message, and the request for DSNs.
// Without parameters, the message is released immediately. ../rfc/4865:92
func xfutureRelease(params map[string]*string, now time.Time) (time.Time, string) {
	if len(params) == 0 {
		return now, ""
	}
	maxDelay := mox.Conf.Static.JMAPMaxDelayedSend
	if maxDelay <= 0 {
		xcreateErrorf([]string{"envelope"}, "smtp parameters not supported, delayed sending is not enabled")
	}
	if len(params) > 1 {
		xcreateErrorf([]string{"envelope"}, "only a single parameter, HOLDFOR or HOLDUNTIL, is supported")
	}
	var t time.Time
	var request string
	for k, v := range params {
		if v == nil {
			xcreateErrorf([]string{"envelope"}, "parameter %s requires a value", k)
		}
		switch strings.ToUpper(k) {
		case "HOLDFOR":
			n, err := strconv.ParseInt(*v, 10, 64)
			if err != nil || n < 0 || len(*v) > 9 {
				xcreateErrorf([]string{"envelope"}, "invalid HOLDFOR value %q", *v)
			}
			t = now.Add(time.Duration(n) * time.Second)
			request = fmt.Sprintf("for;%d", n)
		case "HOLDUNTIL":
			var err error
			t, err = time.Parse(time.RFC3339, *v)
			if err != nil {
				xcreateErrorf([]string{"envelope"}, "invalid HOLDUNTIL value %q: %v", *v, err)
			}
			if !t.After(now) {
				xcreateErrorf([]string{"envelope"}, "HOLDUNTIL is in the past")
			}
			request = "until;" + *v
		default:
			xcreateErrorf([]string{"envelope"}, "smtp parameter %q not supported", k)
		}
	}
	if t.Sub(now) > maxDelay {
		xcreateErrorf([]string{"envelope"}, "delay longer than maximum of %d seconds", int64(maxDelay/time.Second))
	}
	return t, request
}

// xrandomID returns a random id of n bytes, base64url-encoded.
func xrandomID(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Errorf("random id: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}
