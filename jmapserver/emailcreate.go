package jmapserver

import (
	"bytes"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"mime"
	"mime/quotedprintable"
	"net/mail"
	"os"
	"slices"
	"strings"
	"time"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/message"
	"github.com/mjl-/mox/mox-"
	"github.com/mjl-/mox/moxio"
	"github.com/mjl-/mox/smtp"
	"github.com/mjl-/mox/store"
)

// Creating an email through Email/set, typically a draft. The message is composed
// from the properties of the email object, with constraints from the RFC.
// ../rfc/8621:2835

// emailCreate is a composed message, ready to be added to a mailbox.
type emailCreate struct {
	mailboxIDs map[string]bool // Not yet resolved.
	flags      store.Flags
	keywords   []string
	received   time.Time
	file       *os.File // Temporary file with the message, to be removed by caller.
	size       int64
}

// createError is raised with panic while composing a message.
type createError struct {
	err jmap.SetError
}

func xcreateErrorf(props []string, format string, args ...any) {
	panic(createError{jmap.SetError{Type: jmap.SetErrorInvalidProperties, Properties: props, Description: fmt.Sprintf(format, args...)}})
}

// Order in which header fields from convenience properties are written. Other
// header fields follow, sorted by name.
var emailHeaderOrder = []string{"date", "from", "sender", "reply-to", "to", "cc", "bcc", "subject", "message-id", "in-reply-to", "references"}

// Canonical names of well-known header fields.
var headerFieldNames = map[string]string{
	"message-id":  "Message-ID",
	"in-reply-to": "In-Reply-To",
	"references":  "References",
	"sender":      "Sender",
	"from":        "From",
	"to":          "To",
	"cc":          "Cc",
	"bcc":         "Bcc",
	"reply-to":    "Reply-To",
	"subject":     "Subject",
	"date":        "Date",
}

// headerValue is a header field to write, from a property.
type headerValue struct {
	prop  string // For errors.
	name  string // As written in the message.
	hp    headerProperty
	value json.RawMessage
}

// parseHeaderValue parses a "header:..." property, keeping the case of the field
// name as specified.
func parseHeaderValue(prop string, value json.RawMessage) (headerValue, bool) {
	hp, ok := parseHeaderProperty(prop)
	if !ok {
		return headerValue{}, false
	}
	name, _, _ := strings.Cut(strings.TrimPrefix(prop, "header:"), ":")
	return headerValue{prop, name, hp, value}, true
}

// checkHeaderChars checks s for characters that are not allowed in header values,
// to prevent injecting header fields or breaking the message.
func checkHeaderChars(prop, s string) {
	if strings.ContainsFunc(s, func(c rune) bool { return c < 0x20 && c != '\t' || c == 0x7f }) {
		xcreateErrorf([]string{prop}, "control characters not allowed in %s", prop)
	}
}

// encodeText returns text encoded for an unstructured header field: with RFC 2047
// encoded-words if it contains non-ascii.
func encodeText(s string) string {
	if isASCII(s) {
		return s
	}
	// The encoder splits into multiple encoded-words, separated by a space, which is
	// ignored when decoding.
	return mime.QEncoding.Encode("utf-8", s)
}

func isASCII(s string) bool {
	for _, c := range s {
		if c >= 0x80 {
			return false
		}
	}
	return true
}

// formatAddress returns an address for a header field. Addresses that can't be
// parsed are written as given: drafts may be incomplete. Domains are written in
// ASCII form, IDNA.
func formatAddress(prop string, a jmap.EmailAddress) string {
	checkHeaderChars(prop, a.Email)
	if strings.ContainsAny(a.Email, " <>") {
		xcreateErrorf([]string{prop}, "invalid email address %q", a.Email)
	}
	email := a.Email
	if addr, err := smtp.ParseAddress(email); err == nil {
		email = addr.Pack(addr.Localpart.IsInternational())
	}
	var name string
	if a.Name != nil {
		name = *a.Name
		checkHeaderChars(prop, name)
	}
	if name == "" {
		return email
	}
	// Quotes and encodes the name as needed.
	return (&mail.Address{Name: name, Address: email}).String()
}

// foldList joins elements with sep, folding lines before they become too long.
// The first line starts after the header field name.
func foldList(nameLen int, elems []string, sep string) string {
	var b strings.Builder
	n := nameLen + 2
	for i, e := range elems {
		if i > 0 {
			b.WriteString(sep)
			n += len(sep)
			if n+1+len(e) > 78 {
				b.WriteString("\r\n\t")
				n = 1
			} else {
				b.WriteString(" ")
				n++
			}
		}
		b.WriteString(e)
		n += len(e)
	}
	return b.String()
}

// formatHeaderValue returns the encoded value for a header field, from a
// property value in a header form. A nil value means the header field must not
// be written.
func formatHeaderValue(prop, name, form string, v json.RawMessage) *string {
	if string(v) == "null" {
		return nil
	}
	parse := func(dst any) {
		if err := json.Unmarshal(v, dst); err != nil {
			xcreateErrorf([]string{prop}, "parsing %s: %v", prop, err)
		}
	}
	var s string
	switch form {
	case formRaw:
		// Raw value, must already be properly folded. ../rfc/8621:1435
		parse(&s)
		for i, c := range s {
			if c == '\n' && (i == 0 || s[i-1] != '\r' || i+1 >= len(s) || s[i+1] != ' ' && s[i+1] != '\t') || c == '\r' && (i+1 >= len(s) || s[i+1] != '\n') {
				xcreateErrorf([]string{prop}, "bare cr or lf, or line not folded in raw header value")
			}
			if c < 0x20 && c != '\t' && c != '\r' && c != '\n' || c == 0x7f {
				xcreateErrorf([]string{prop}, "control characters not allowed in %s", prop)
			}
		}
		// The raw value includes the leading space, if any.
		return &s
	case formText:
		parse(&s)
		checkHeaderChars(prop, s)
		s = foldList(len(name), strings.Split(encodeText(s), " "), "")
	case formAddresses:
		var l []jmap.EmailAddress
		parse(&l)
		var elems []string
		for _, a := range l {
			elems = append(elems, formatAddress(prop, a))
		}
		s = foldList(len(name), elems, ",")
	case formGroupedAddresses:
		var l []jmap.EmailAddressGroup
		parse(&l)
		var elems []string
		for _, g := range l {
			var addrs []string
			for _, a := range g.Addresses {
				addrs = append(addrs, formatAddress(prop, a))
			}
			if g.Name == nil {
				elems = append(elems, addrs...)
				continue
			}
			checkHeaderChars(prop, *g.Name)
			gname := *g.Name
			if !isASCII(gname) {
				gname = mime.QEncoding.Encode("utf-8", gname)
			} else if strings.ContainsAny(gname, `()<>[]:;@\,."`) {
				gname = `"` + strings.NewReplacer(`\`, `\\`, `"`, `\"`).Replace(gname) + `"`
			}
			elems = append(elems, gname+": "+strings.Join(addrs, ", ")+";")
		}
		s = foldList(len(name), elems, ",")
	case formMessageIDs:
		var l []string
		parse(&l)
		var elems []string
		for _, id := range l {
			if id == "" || strings.ContainsFunc(id, func(c rune) bool { return c <= ' ' || c == '<' || c == '>' || c == 0x7f }) {
				xcreateErrorf([]string{prop}, "invalid message-id %q", id)
			}
			elems = append(elems, "<"+id+">")
		}
		s = foldList(len(name), elems, "")
	case formDate:
		parse(&s)
		t, err := time.Parse(time.RFC3339, s)
		if err != nil {
			xcreateErrorf([]string{prop}, "parsing date: %v", err)
		}
		s = t.Format(message.RFC5322Z)
	case formURLs:
		var l []string
		parse(&l)
		var elems []string
		for _, u := range l {
			if u == "" || strings.ContainsFunc(u, func(c rune) bool { return c <= ' ' || c == '<' || c == '>' || c == 0x7f }) {
				xcreateErrorf([]string{prop}, "invalid url %q", u)
			}
			elems = append(elems, "<"+u+">")
		}
		s = foldList(len(name), elems, ",")
	default:
		panic("unknown form " + form)
	}
	s = " " + s
	return &s
}

// writeHeaders writes header fields for the header values, in order.
func writeHeaders(w io.Writer, l []headerValue) {
	for _, h := range l {
		var values []json.RawMessage
		if h.hp.All {
			if string(h.value) != "null" {
				if err := json.Unmarshal(h.value, &values); err != nil {
					xcreateErrorf([]string{h.prop}, "parsing %s: %v", h.prop, err)
				}
			}
		} else {
			values = []json.RawMessage{h.value}
		}
		for _, v := range values {
			if s := formatHeaderValue(h.prop, h.name, h.hp.Form, v); s != nil {
				fmt.Fprintf(w, "%s:%s\r\n", h.name, *s)
			}
		}
	}
}

// bodyPartCreate is a body part from the client, for a new email.
// ../rfc/8621:2876
type bodyPartCreate struct {
	path        string // For errors, e.g. "textBody/0".
	partID      *string
	blobID      *string
	typ         string // Lower case.
	charset     *string
	disposition *string
	cid         *string
	language    []string
	location    *string
	name        *string
	subParts    []*bodyPartCreate
	headers     []headerValue

	haveSubParts bool // Whether subParts was present and not null.

	content []byte // For a synthetic part, e.g. an empty body.
}

// xparseBodyPart parses a body part, with sub parts.
func xparseBodyPart(prop string, v json.RawMessage, bodyValues map[string]string, blobIDs map[string]bool) *bodyPartCreate {
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(v, &obj); err != nil || obj == nil {
		xcreateErrorf([]string{prop}, "body part must be an object")
	}
	bp := &bodyPartCreate{path: prop}
	str := func(k string, dst **string) {
		if err := json.Unmarshal(obj[k], dst); err != nil {
			xcreateErrorf([]string{prop + "/" + k}, "%s must be a string or null", k)
		}
	}
	headerNames := map[string]bool{}
	for _, k := range slices.Sorted(maps.Keys(obj)) {
		switch k {
		case "partId":
			str(k, &bp.partID)
		case "blobId":
			str(k, &bp.blobID)
		case "size":
			// Ignored, size of blob is used. ../rfc/8621:2886
		case "type":
			var t *string
			str(k, &t)
			if t != nil {
				bp.typ = strings.ToLower(*t)
			}
		case "charset":
			str(k, &bp.charset)
		case "disposition":
			str(k, &bp.disposition)
		case "cid":
			str(k, &bp.cid)
		case "location":
			str(k, &bp.location)
		case "name":
			str(k, &bp.name)
		case "language":
			if err := json.Unmarshal(obj[k], &bp.language); err != nil {
				xcreateErrorf([]string{prop + "/" + k}, "language must be a list of strings or null")
			}
		case "subParts":
			var l []json.RawMessage
			if err := json.Unmarshal(obj[k], &l); err != nil {
				xcreateErrorf([]string{prop + "/" + k}, "subParts must be a list or null")
			}
			bp.haveSubParts = l != nil
			for i, sv := range l {
				bp.subParts = append(bp.subParts, xparseBodyPart(fmt.Sprintf("%s/subParts/%d", prop, i), sv, bodyValues, blobIDs))
			}
		case "headers":
			// ../rfc/8621:2840
			xcreateErrorf([]string{prop + "/" + k}, "headers not allowed, use header:... properties")
		default:
			hv, ok := parseHeaderValue(k, obj[k])
			if !ok {
				xcreateErrorf([]string{prop + "/" + k}, "unknown property %q", k)
			}
			// ../rfc/8621:2891
			if hv.hp.Name == "content-transfer-encoding" {
				xcreateErrorf([]string{prop + "/" + k}, "content-transfer-encoding not allowed")
			}
			if headerNames[hv.hp.Name] {
				xcreateErrorf([]string{prop + "/" + k}, "duplicate header field %q", hv.hp.Name)
			}
			headerNames[hv.hp.Name] = true
			bp.headers = append(bp.headers, hv)
		}
	}

	// Header fields we set from properties cannot also be set as header field.
	for name, set := range map[string]bool{
		"content-type":        true,
		"content-disposition": bp.disposition != nil || bp.name != nil,
		"content-id":          bp.cid != nil,
		"content-language":    bp.language != nil,
		"content-location":    bp.location != nil,
	} {
		if set && headerNames[name] {
			xcreateErrorf([]string{prop}, "header field %q set through property and header property", name)
		}
	}

	isMultipart := strings.HasPrefix(bp.typ, "multipart/")
	if isMultipart {
		if bp.partID != nil || bp.blobID != nil || bp.charset != nil {
			xcreateErrorf([]string{prop}, "multipart cannot have partId, blobId or charset")
		}
		if len(bp.subParts) == 0 {
			xcreateErrorf([]string{prop}, "multipart must have subParts")
		}
		if strings.ContainsFunc(bp.typ[len("multipart/"):], func(c rune) bool { return c <= ' ' || c >= 0x7f || strings.ContainsRune(`()<>@,;:\"/[]?=`, c) }) {
			xcreateErrorf([]string{prop + "/type"}, "invalid multipart type")
		}
		return bp
	}
	if bp.haveSubParts {
		xcreateErrorf([]string{prop + "/subParts"}, "only multiparts can have subParts")
	}
	// ../rfc/8621:2878
	if (bp.partID == nil) == (bp.blobID == nil) {
		xcreateErrorf([]string{prop}, "exactly one of partId and blobId required")
	}
	if bp.partID != nil {
		if bp.charset != nil {
			xcreateErrorf([]string{prop + "/charset"}, "charset not allowed with partId")
		}
		if _, ok := bodyValues[*bp.partID]; !ok {
			xcreateErrorf([]string{prop + "/partId"}, "partId %q not in bodyValues", *bp.partID)
		}
		if bp.typ == "" {
			bp.typ = "text/plain"
		}
		if !strings.HasPrefix(bp.typ, "text/") {
			xcreateErrorf([]string{prop + "/type"}, "type for part with partId must be text")
		}
	} else {
		blobIDs[*bp.blobID] = true
		if bp.typ == "" {
			bp.typ = "application/octet-stream"
		}
	}
	if mt, _, err := mime.ParseMediaType(bp.typ); err != nil || mt != bp.typ || !strings.Contains(bp.typ, "/") {
		xcreateErrorf([]string{prop + "/type"}, "invalid type %q", bp.typ)
	}
	for _, p := range []*string{bp.disposition, bp.cid, bp.location, bp.name, bp.charset} {
		if p != nil {
			checkHeaderChars(prop, *p)
		}
	}
	for _, l := range bp.language {
		checkHeaderChars(prop, l)
	}
	if bp.cid != nil && strings.ContainsAny(*bp.cid, "<> ") {
		xcreateErrorf([]string{prop + "/cid"}, "cid must not contain angle brackets or spaces")
	}
	return bp
}

// xcomposeEmail parses an email to create and composes the message in a
// temporary file. On error, a SetError is returned.
func (ar *apiRequest) xcomposeEmail(raw json.RawMessage) (rec *emailCreate, rerr *jmap.SetError) {
	var f *os.File
	defer func() {
		x := recover()
		if x == nil {
			return
		}
		if f != nil {
			store.CloseRemoveTempFile(ar.log, f, "composed message")
		}
		if ce, ok := x.(createError); ok {
			rec, rerr = nil, &ce.err
			return
		}
		if err, ok := x.(error); ok && errors.Is(err, message.ErrMessageSize) {
			rec, rerr = nil, &jmap.SetError{Type: jmap.SetErrorTooLarge, Description: fmt.Sprintf("message too large, max %d bytes", ar.maxMsgSize)}
			return
		}
		panic(x)
	}()

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil || obj == nil {
		xcreateErrorf(nil, "email must be an object")
	}

	ec := &emailCreate{received: time.Now()}
	kws := map[string]bool{}
	var headers []headerValue
	headerNames := map[string]bool{}
	bodyValues := map[string]string{}
	var bodyStructure json.RawMessage
	var textBody, htmlBody, attachments []json.RawMessage
	var haveBodyLists bool

	addHeader := func(hv headerValue) {
		if headerNames[hv.hp.Name] {
			// ../rfc/8621:2844
			xcreateErrorf([]string{hv.prop}, "header field %q specified multiple times", hv.hp.Name)
		}
		// ../rfc/8621:2851
		if strings.HasPrefix(hv.hp.Name, "content-") {
			xcreateErrorf([]string{hv.prop}, "content-* header fields only allowed in body parts")
		}
		headerNames[hv.hp.Name] = true
		headers = append(headers, hv)
	}

	for _, k := range slices.Sorted(maps.Keys(obj)) {
		v := obj[k]
		switch k {
		case "mailboxIds":
			if err := json.Unmarshal(v, &ec.mailboxIDs); err != nil || ec.mailboxIDs == nil {
				xcreateErrorf([]string{k}, "mailboxIds must be an object")
			}
		case "keywords":
			var m map[string]bool
			if err := json.Unmarshal(v, &m); err != nil {
				xcreateErrorf([]string{k}, "keywords must be an object")
			}
			for kw, b := range m {
				if !b {
					xcreateErrorf([]string{k}, "values in keywords must be true")
				}
				kw = strings.ToLower(kw)
				if err := checkKeyword(kw); err != nil {
					xcreateErrorf([]string{k}, "invalid keyword %q: %v", kw, err)
				}
				kws[kw] = true
			}
		case "receivedAt":
			var s string
			if err := json.Unmarshal(v, &s); err != nil {
				xcreateErrorf([]string{k}, "receivedAt must be a string")
			}
			t, err := time.Parse(time.RFC3339, s)
			if err != nil || !strings.HasSuffix(s, "Z") {
				xcreateErrorf([]string{k}, "receivedAt must be UTCDate")
			}
			ec.received = t
		case "bodyValues":
			var m map[string]struct {
				Value             string `json:"value"`
				IsEncodingProblem bool   `json:"isEncodingProblem"`
				IsTruncated       bool   `json:"isTruncated"`
			}
			if err := json.Unmarshal(v, &m); err != nil {
				xcreateErrorf([]string{k}, "parsing bodyValues: %v", err)
			}
			for id, bv := range m {
				// ../rfc/8621:2893
				if bv.IsEncodingProblem || bv.IsTruncated {
					xcreateErrorf([]string{k}, "isEncodingProblem and isTruncated must be false")
				}
				bodyValues[id] = bv.Value
			}
		case "bodyStructure":
			if string(v) != "null" {
				bodyStructure = v
			}
		case "textBody", "htmlBody", "attachments":
			var l []json.RawMessage
			if err := json.Unmarshal(v, &l); err != nil {
				xcreateErrorf([]string{k}, "%s must be a list", k)
			}
			switch k {
			case "textBody":
				textBody = l
			case "htmlBody":
				htmlBody = l
			case "attachments":
				attachments = l
			}
			haveBodyLists = haveBodyLists || l != nil
		case "id", "blobId", "threadId", "size", "hasAttachment", "preview":
			xcreateErrorf([]string{k}, "property %q is set by server", k)
		case "headers":
			// ../rfc/8621:2840
			xcreateErrorf([]string{k}, "headers not allowed, use header:... properties")
		default:
			if hp, ok := emailHeaderProperties[k]; ok {
				addHeader(headerValue{k, headerFieldNames[hp.Name], hp, v})
				continue
			}
			hv, ok := parseHeaderValue(k, v)
			if !ok {
				xcreateErrorf([]string{k}, "unknown property %q", k)
			}
			addHeader(hv)
		}
	}

	if ec.mailboxIDs == nil {
		xcreateErrorf([]string{"mailboxIds"}, "mailboxIds required")
	}
	ec.flags, ec.keywords = flagsKeywords(store.Flags{}, kws)

	// Determine the body structure.
	blobIDs := map[string]bool{}
	var root *bodyPartCreate
	if bodyStructure != nil {
		// ../rfc/8621:2863
		if haveBodyLists {
			xcreateErrorf([]string{"bodyStructure"}, "bodyStructure cannot be combined with textBody, htmlBody or attachments")
		}
		root = xparseBodyPart("bodyStructure", bodyStructure, bodyValues, blobIDs)
	} else {
		root = xbodyFromLists(textBody, htmlBody, attachments, bodyValues, blobIDs)
	}
	// ../rfc/8621:2866
	root.walk(func(bp *bodyPartCreate) {
		for _, h := range bp.headers {
			if headerNames[h.hp.Name] {
				xcreateErrorf([]string{bp.path}, "header field %q also set on email", h.hp.Name)
			}
		}
	})

	// Check all blobs exist before composing. ../rfc/8621:2936
	var missing []string
	for _, id := range slices.Sorted(maps.Keys(blobIDs)) {
		b, ok := openBlob(ar.ctx, ar.log, ar.acc, id)
		if ok {
			b.close()
		} else {
			missing = append(missing, id)
		}
	}
	if len(missing) > 0 {
		panic(createError{jmap.SetError{Type: jmap.SetErrorBlobNotFound, NotFound: missing, Description: "blobs not found"}})
	}

	// Header fields we always add, if not present. ../rfc/8621:2901
	if !headerNames["date"] {
		v, _ := json.Marshal(time.Now().Format(time.RFC3339))
		headers = append(headers, headerValue{"sentAt", "Date", headerProperty{"date", formDate, false}, v})
	}
	if !headerNames["message-id"] {
		v, _ := json.Marshal([]string{mox.MessageIDGen(false)})
		headers = append(headers, headerValue{"messageId", "Message-ID", headerProperty{"message-id", formMessageIDs, false}, v})
	}
	if !headerNames["mime-version"] {
		v, _ := json.Marshal(" 1.0")
		headers = append(headers, headerValue{"header:MIME-Version", "MIME-Version", headerProperty{"mime-version", formRaw, false}, v})
	}
	slices.SortStableFunc(headers, func(a, b headerValue) int {
		ai := slices.Index(emailHeaderOrder, a.hp.Name)
		bi := slices.Index(emailHeaderOrder, b.hp.Name)
		if ai >= 0 && bi >= 0 {
			return ai - bi
		} else if ai >= 0 {
			return -1
		} else if bi >= 0 {
			return 1
		}
		return strings.Compare(a.hp.Name, b.hp.Name)
	})

	var err error
	f, err = store.CreateMessageTemp(ar.log, "jmap-email-create")
	if err != nil {
		panic(fmt.Errorf("creating temporary file: %v", err))
	}
	xc := message.NewComposer(f, ar.maxMsgSize, false)
	writeHeaders(xc, headers)
	tw := &tailWriter{w: xc}
	ar.xwritePart(tw, root, bodyValues)
	// A message must end with CRLF, e.g. for SMTP DATA. Text from body values in a
	// single-part message may not end with a newline.
	if !bytes.HasSuffix(tw.tail, []byte("\r\n")) {
		fmt.Fprint(xc, "\r\n")
	}
	xc.Flush()

	ec.file = f
	ec.size = xc.Size
	return ec, nil
}

// hasBareCRLF returns whether buf has a carriage return or newline that is not
// part of a CRLF. SMTP DATA requires CRLF line endings.
func hasBareCRLF(buf []byte) bool {
	for i, c := range buf {
		if c == '\r' && (i+1 >= len(buf) || buf[i+1] != '\n') || c == '\n' && (i == 0 || buf[i-1] != '\r') {
			return true
		}
	}
	return false
}

// tailWriter passes writes through, keeping the last two bytes written.
type tailWriter struct {
	w    io.Writer
	tail []byte
}

func (tw *tailWriter) Write(buf []byte) (int, error) {
	n, err := tw.w.Write(buf)
	tw.tail = append(tw.tail, buf[:n]...)
	if len(tw.tail) > 2 {
		tw.tail = tw.tail[len(tw.tail)-2:]
	}
	return n, err
}

func (bp *bodyPartCreate) walk(fn func(bp *bodyPartCreate)) {
	fn(bp)
	for _, sp := range bp.subParts {
		sp.walk(fn)
	}
}

// xbodyFromLists makes a body structure from textBody, htmlBody and attachments.
// Attachments with disposition inline and a cid are put in a multipart/related
// with the html body, other attachments in a multipart/mixed. ../rfc/8621:1916
func xbodyFromLists(textBody, htmlBody, attachments []json.RawMessage, bodyValues map[string]string, blobIDs map[string]bool) *bodyPartCreate {
	var text, html *bodyPartCreate
	// ../rfc/8621:2870
	if len(textBody) > 1 {
		xcreateErrorf([]string{"textBody"}, "textBody must have at most one part")
	} else if len(textBody) == 1 {
		text = xparseBodyPart("textBody/0", textBody[0], bodyValues, blobIDs)
		if text.typ != "text/plain" {
			xcreateErrorf([]string{"textBody"}, "textBody part must be text/plain")
		}
	}
	if len(htmlBody) > 1 {
		xcreateErrorf([]string{"htmlBody"}, "htmlBody must have at most one part")
	} else if len(htmlBody) == 1 {
		html = xparseBodyPart("htmlBody/0", htmlBody[0], bodyValues, blobIDs)
		if html.typ != "text/html" {
			xcreateErrorf([]string{"htmlBody"}, "htmlBody part must be text/html")
		}
	}
	var inline, attached []*bodyPartCreate
	for i, a := range attachments {
		bp := xparseBodyPart(fmt.Sprintf("attachments/%d", i), a, bodyValues, blobIDs)
		if strings.HasPrefix(bp.typ, "multipart/") {
			xcreateErrorf([]string{bp.path}, "attachments cannot be multipart")
		}
		if html != nil && bp.cid != nil && bp.disposition != nil && strings.EqualFold(*bp.disposition, "inline") {
			inline = append(inline, bp)
		} else {
			attached = append(attached, bp)
		}
	}

	var body *bodyPartCreate
	switch {
	case text != nil && html != nil:
		body = &bodyPartCreate{typ: "multipart/alternative", subParts: []*bodyPartCreate{text, html}}
	case text != nil:
		body = text
	case html != nil:
		body = html
	case len(attached) == 0:
		// Empty message.
		body = &bodyPartCreate{typ: "text/plain", content: []byte{}}
	}
	if len(inline) > 0 {
		body = &bodyPartCreate{typ: "multipart/related", subParts: append([]*bodyPartCreate{body}, inline...)}
	}
	if len(attached) > 0 {
		var parts []*bodyPartCreate
		if body != nil {
			parts = append(parts, body)
		}
		if len(parts)+len(attached) == 1 {
			return attached[0]
		}
		body = &bodyPartCreate{typ: "multipart/mixed", subParts: append(parts, attached...)}
	}
	return body
}

// xwritePart writes the content header fields and body of a part. For the root
// part, the message header fields have already been written.
func (ar *apiRequest) xwritePart(w io.Writer, bp *bodyPartCreate, bodyValues map[string]string) {
	params := map[string]string{}
	if strings.HasPrefix(bp.typ, "multipart/") {
		buf := make([]byte, 18)
		if _, err := rand.Read(buf); err != nil {
			panic(fmt.Errorf("random boundary: %v", err))
		}
		boundary := "mox-" + base64.RawURLEncoding.EncodeToString(buf)
		params["boundary"] = boundary
		fmt.Fprintf(w, "Content-Type: %s\r\n", mime.FormatMediaType(bp.typ, params))
		ar.xwriteContentHeaders(w, bp)
		fmt.Fprint(w, "\r\n")
		for _, sp := range bp.subParts {
			fmt.Fprintf(w, "--%s\r\n", boundary)
			ar.xwritePart(w, sp, bodyValues)
			fmt.Fprint(w, "\r\n")
		}
		fmt.Fprintf(w, "--%s--\r\n", boundary)
		return
	}

	if bp.name != nil {
		params["name"] = *bp.name
	}

	// Text from body values.
	if bp.partID != nil || bp.content != nil {
		var text string
		if bp.partID != nil {
			text = bodyValues[*bp.partID]
		} else {
			text = string(bp.content)
		}
		text = strings.ReplaceAll(strings.ReplaceAll(text, "\r\n", "\n"), "\n", "\r\n")
		cte := "7bit"
		params["charset"] = "us-ascii"
		if !isASCII(text) {
			params["charset"] = "utf-8"
		}
		if !isASCII(text) || message.NeedsQuotedPrintable(text) {
			cte = "quoted-printable"
			var b bytes.Buffer
			qw := quotedprintable.NewWriter(&b)
			if _, err := qw.Write([]byte(text)); err != nil {
				panic(fmt.Errorf("quoted-printable: %v", err))
			}
			if err := qw.Close(); err != nil {
				panic(fmt.Errorf("quoted-printable: %v", err))
			}
			text = b.String()
		}
		fmt.Fprintf(w, "Content-Type: %s\r\n", mime.FormatMediaType(bp.typ, params))
		fmt.Fprintf(w, "Content-Transfer-Encoding: %s\r\n", cte)
		ar.xwriteContentHeaders(w, bp)
		fmt.Fprint(w, "\r\n")
		if _, err := io.WriteString(w, text); err != nil {
			panic(err)
		}
		return
	}

	// Content from blob, base64 encoded, except for messages. ../rfc/2046:1582
	b, ok := openBlob(ar.ctx, ar.log, ar.acc, *bp.blobID)
	if !ok {
		// Removed after we checked.
		panic(createError{jmap.SetError{Type: jmap.SetErrorBlobNotFound, NotFound: []string{*bp.blobID}, Description: "blob not found"}})
	}
	defer b.close()
	if bp.charset != nil {
		params["charset"] = *bp.charset
	}
	fmt.Fprintf(w, "Content-Type: %s\r\n", mime.FormatMediaType(bp.typ, params))
	if bp.typ == "message/rfc822" || bp.typ == "message/global" {
		// Messages are included as is, with bare newlines fixed. Bare carriage returns
		// would make the message impossible to send over SMTP.
		var mb bytes.Buffer
		if _, err := io.Copy(message.NewWriter(&mb), io.LimitReader(b.reader, ar.maxMsgSize+1)); err != nil {
			panic(fmt.Errorf("reading blob: %v", err))
		}
		buf := mb.Bytes()
		if hasBareCRLF(buf) {
			xcreateErrorf([]string{bp.path + "/blobId"}, "attached message has bare carriage return")
		}
		cte := "7bit"
		if !isASCII(string(buf)) {
			cte = "8bit"
		}
		fmt.Fprintf(w, "Content-Transfer-Encoding: %s\r\n", cte)
		ar.xwriteContentHeaders(w, bp)
		fmt.Fprint(w, "\r\n")
		if _, err := w.Write(buf); err != nil {
			panic(err)
		}
		if !bytes.HasSuffix(buf, []byte("\r\n")) {
			fmt.Fprint(w, "\r\n")
		}
		return
	}
	fmt.Fprint(w, "Content-Transfer-Encoding: base64\r\n")
	ar.xwriteContentHeaders(w, bp)
	fmt.Fprint(w, "\r\n")
	bw := moxio.Base64Writer(w)
	if _, err := io.Copy(bw, b.reader); err != nil {
		panic(fmt.Errorf("writing blob: %w", err))
	}
	if err := bw.Close(); err != nil {
		panic(fmt.Errorf("writing blob: %w", err))
	}
}

// xwriteContentHeaders writes the content-* header fields other than
// Content-Type and Content-Transfer-Encoding, and other header fields from
// header properties.
func (ar *apiRequest) xwriteContentHeaders(w io.Writer, bp *bodyPartCreate) {
	if bp.disposition != nil || bp.name != nil {
		disp := "attachment"
		if bp.disposition != nil {
			disp = strings.ToLower(*bp.disposition)
		}
		params := map[string]string{}
		if bp.name != nil {
			params["filename"] = *bp.name
		}
		s := mime.FormatMediaType(disp, params)
		if s == "" {
			xcreateErrorf([]string{bp.path + "/disposition"}, "invalid disposition")
		}
		fmt.Fprintf(w, "Content-Disposition: %s\r\n", s)
	}
	if bp.cid != nil {
		fmt.Fprintf(w, "Content-ID: <%s>\r\n", *bp.cid)
	}
	if bp.language != nil {
		fmt.Fprintf(w, "Content-Language: %s\r\n", strings.Join(bp.language, ", "))
	}
	if bp.location != nil {
		fmt.Fprintf(w, "Content-Location: %s\r\n", *bp.location)
	}
	writeHeaders(w, bp.headers)
}
