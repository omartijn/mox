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
// not stored: they are destroyed right after creation, as allowed for basic
// SMTP proxies. ../rfc/8621:4438 Changing the email after creating the
// submission, e.g. moving it to the Sent mailbox, is done with
// onSuccessUpdateEmail.
//
// todo: keep submissions for a while, with delivery status from the queue, and
// support delayed sending with undo through the queue future release.

const prefixSubmission = "s"

// Submissions are never visible, so the state never changes.
const submissionState = "0"

var submissionProperties = []string{"id", "identityId", "emailId", "threadId", "envelope", "sendAt", "undoStatus", "deliveryStatus", "dsnBlobIds", "mdnBlobIds"}

// ../rfc/8621:4446
func methodEmailSubmissionGet(ar *apiRequest, args json.RawMessage) any {
	var req jmap.GetRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	xcheckProperties(req.Properties, submissionProperties)
	resp := jmap.GetResponse[jmap.EmailSubmission]{
		AccountID: ar.accountID,
		State:     submissionState,
		List:      []jmap.EmailSubmission{},
		NotFound:  []string{},
	}
	if req.IDs != nil {
		resp.NotFound = append(resp.NotFound, xgetIDs(req.IDs)...)
	}
	return resp
}

// ../rfc/8621:4451
func methodEmailSubmissionChanges(ar *apiRequest, args json.RawMessage) any {
	var req jmap.ChangesRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	if req.MaxChanges != nil && *req.MaxChanges <= 0 {
		xmethodErrorf(jmap.ErrorInvalidArguments, "maxChanges must be positive")
	}
	if req.SinceState != submissionState {
		xmethodErrorf(jmap.ErrorCannotCalculateChanges, "unknown state")
	}
	return jmap.ChangesResponse{
		AccountID: ar.accountID,
		OldState:  submissionState,
		NewState:  submissionState,
		Created:   []string{},
		Updated:   []string{},
		Destroyed: []string{},
	}
}

// xcheckSubmissionFilter checks a filter for EmailSubmission/query. ../rfc/8621:4461
func xcheckSubmissionFilter(filter json.RawMessage, depth int) {
	if filter == nil || string(filter) == "null" {
		return
	}
	if depth > 10 {
		xmethodErrorf(jmap.ErrorUnsupportedFilter, "filter nested too deeply")
	}
	var op struct {
		Operator   *string           `json:"operator"`
		Conditions []json.RawMessage `json:"conditions"`
	}
	if err := json.Unmarshal(filter, &op); err == nil && op.Operator != nil {
		if !slices.Contains([]string{"AND", "OR", "NOT"}, *op.Operator) {
			xmethodErrorf(jmap.ErrorUnsupportedFilter, "unknown operator %q", *op.Operator)
		}
		for _, c := range op.Conditions {
			xcheckSubmissionFilter(c, depth+1)
		}
		return
	}
	var cond struct {
		IdentityIDs []string `json:"identityIds"`
		EmailIDs    []string `json:"emailIds"`
		ThreadIDs   []string `json:"threadIds"`
		UndoStatus  *string  `json:"undoStatus"`
		Before      *string  `json:"before"`
		After       *string  `json:"after"`
	}
	dec := json.NewDecoder(bytes.NewReader(filter))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&cond); err != nil {
		xmethodErrorf(jmap.ErrorUnsupportedFilter, "parsing filter: %v", err)
	}
	for _, s := range []*string{cond.Before, cond.After} {
		if s != nil {
			if _, err := time.Parse(time.RFC3339, *s); err != nil {
				xmethodErrorf(jmap.ErrorUnsupportedFilter, "parsing date: %v", err)
			}
		}
	}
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
	xcheckSubmissionFilter(req.Filter, 0)
	xcheckSubmissionSort(req.Sort)
	if req.Anchor != nil {
		xmethodErrorf(jmap.ErrorAnchorNotFound, "anchor not found")
	}
	resp := jmap.QueryResponse{
		AccountID:           ar.accountID,
		QueryState:          submissionState,
		CanCalculateChanges: true,
		IDs:                 []string{},
	}
	if req.CalculateTotal {
		var total int64
		resp.Total = &total
	}
	return resp
}

// ../rfc/8621:4515
func methodEmailSubmissionQueryChanges(ar *apiRequest, args json.RawMessage) any {
	var req struct {
		AccountID       string            `json:"accountId"`
		Filter          json.RawMessage   `json:"filter"`
		Sort            []jmap.Comparator `json:"sort"`
		SinceQueryState string            `json:"sinceQueryState"`
		MaxChanges      *int64            `json:"maxChanges"`
		UpToID          *string           `json:"upToId"`
		CalculateTotal  bool              `json:"calculateTotal"`
	}
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	xcheckSubmissionFilter(req.Filter, 0)
	xcheckSubmissionSort(req.Sort)
	if req.SinceQueryState != submissionState {
		xmethodErrorf(jmap.ErrorCannotCalculateChanges, "unknown query state")
	}
	resp := struct {
		AccountID     string   `json:"accountId"`
		OldQueryState string   `json:"oldQueryState"`
		NewQueryState string   `json:"newQueryState"`
		Total         *int64   `json:"total,omitempty"`
		Removed       []string `json:"removed"`
		Added         []string `json:"added"`
	}{ar.accountID, submissionState, submissionState, nil, []string{}, []string{}}
	if req.CalculateTotal {
		var total int64
		resp.Total = &total
	}
	return resp
}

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
	if req.IfInState != nil && *req.IfInState != submissionState {
		xmethodErrorf(jmap.ErrorStateMismatch, "state is %s", submissionState)
	}

	state := submissionState
	resp := jmap.SetResponse{AccountID: ar.accountID, OldState: &state, NewState: state}
	notCreated := map[string]jmap.SetError{}
	created := map[string]any{}

	// Email ids for the submission ids (including creation references) that were
	// successfully created.
	emailIDs := map[string]string{}

	for _, cid := range slices.Sorted(maps.Keys(req.Create)) {
		sub, serr := ar.xsubmit(req.Create[cid])
		if serr != nil {
			notCreated[cid] = *serr
			continue
		}
		ar.createdIDs[cid] = sub.ID
		emailIDs["#"+cid] = sub.EmailID
		emailIDs[sub.ID] = sub.EmailID
		// Server-set properties. ../rfc/8620:2037
		created[cid] = map[string]any{
			"id":             sub.ID,
			"threadId":       sub.ThreadID,
			"sendAt":         sub.SendAt,
			"undoStatus":     sub.UndoStatus,
			"deliveryStatus": nil,
			"dsnBlobIds":     []string{},
			"mdnBlobIds":     []string{},
		}
	}
	if len(created) > 0 {
		resp.Created = created
	}
	if len(notCreated) > 0 {
		resp.NotCreated = notCreated
	}
	// No submissions exist to update or destroy.
	for id := range req.Update {
		if resp.NotUpdated == nil {
			resp.NotUpdated = map[string]jmap.SetError{}
		}
		resp.NotUpdated[id] = jmap.SetError{Type: jmap.SetErrorNotFound}
	}
	for _, id := range req.Destroy {
		if resp.NotDestroyed == nil {
			resp.NotDestroyed = map[string]jmap.SetError{}
		}
		resp.NotDestroyed[id] = jmap.SetError{Type: jmap.SetErrorNotFound}
	}

	// Implicit Email/set for successful submissions. ../rfc/8621:4551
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

// submission is a created email submission.
type submission struct {
	ID         string
	EmailID    string
	ThreadID   string
	SendAt     string
	UndoStatus string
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

// xsubmit validates an EmailSubmission to create, and adds the message to the
// queue.
func (ar *apiRequest) xsubmit(raw json.RawMessage) (rsub submission, rerr *jmap.SetError) {
	defer func() {
		x := recover()
		if x == nil {
			return
		}
		if ce, ok := x.(createError); ok {
			rsub, rerr = submission{}, &ce.err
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
		// We don't announce SMTP extensions, so don't accept parameters.
		if len(envelope.MailFrom.Parameters) > 0 || slices.ContainsFunc(envelope.RcptTo, func(a jmap.Address) bool { return len(a.Parameters) > 0 }) {
			xcreateErrorf([]string{"envelope"}, "smtp parameters not supported")
		}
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
	now := time.Now()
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
		qml[i] = qm
	}
	if err := queue.Add(ar.ctx, ar.log, ar.acc.Name, dataFile, qml...); err != nil {
		panic(fmt.Errorf("adding message to queue: %v", err))
	}
	ar.log.Info("message submitted for delivery", slog.Int64("msgid", m.ID), slog.Int("recipients", len(rcptPaths)))

	return submission{
		ID:         formatID(prefixSubmission, qml[0].ID),
		EmailID:    formatID(prefixEmail, m.ID),
		ThreadID:   formatID(prefixThread, m.ThreadID),
		SendAt:     formatUTCDate(now),
		UndoStatus: "final",
	}, nil
}

// xrandomID returns a random id of n bytes, base64url-encoded.
func xrandomID(n int) string {
	buf := make([]byte, n)
	if _, err := rand.Read(buf); err != nil {
		panic(fmt.Errorf("random id: %v", err))
	}
	return base64.RawURLEncoding.EncodeToString(buf)
}
