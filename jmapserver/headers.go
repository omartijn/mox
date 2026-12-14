package jmapserver

import (
	"bytes"
	"io"
	"mime"
	"net/mail"
	"slices"
	"strings"
	"time"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/message"
)

// headerField is a header field from a message, with the name as in the message,
// and the value in raw form: everything after the colon, without the final CRLF.
type headerField struct {
	Name string
	Raw  string
}

// parseHeaderFields splits a message header section into fields, in order. Lines
// may end with bare LF. Parsing stops at the empty line that ends the header. Lines
// without colon are skipped.
func parseHeaderFields(header []byte) []headerField {
	var fields []headerField
	for len(header) > 0 {
		// Find end of field: a line ending not followed by white space (folding).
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
		line := header[:end]
		header = header[end:]
		line = bytes.TrimSuffix(line, []byte("\n"))
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			break
		}
		name, value, ok := bytes.Cut(line, []byte(":"))
		if !ok {
			continue
		}
		fields = append(fields, headerField{string(bytes.TrimRight(name, " \t")), string(value)})
	}
	return fields
}

// Header forms. ../rfc/8621:1427
const (
	formRaw              = "Raw"
	formText             = "Text"
	formAddresses        = "Addresses"
	formGroupedAddresses = "GroupedAddresses"
	formMessageIDs       = "MessageIds"
	formDate             = "Date"
	formURLs             = "URLs"
)

// Header fields defined in RFC 5322 and RFC 2369, lower case. Parsed forms can be
// requested for all header fields that are not in this list, but only for
// specific fields in this list.
var knownHeaderFields = map[string]bool{
	// RFC 5322.
	"date": true, "from": true, "sender": true, "reply-to": true, "to": true, "cc": true, "bcc": true,
	"message-id": true, "in-reply-to": true, "references": true, "subject": true, "comments": true, "keywords": true,
	"resent-date": true, "resent-from": true, "resent-sender": true, "resent-to": true, "resent-cc": true,
	"resent-bcc": true, "resent-message-id": true, "return-path": true, "received": true,
	// RFC 2369.
	"list-help": true, "list-unsubscribe": true, "list-subscribe": true, "list-post": true, "list-owner": true, "list-archive": true,
}

// Header fields for which a form is allowed, in addition to unknown header fields.
var formHeaderFields = map[string][]string{
	formText:             {"subject", "comments", "keywords", "list-id"},                                                                                               // ../rfc/8621:1489
	formAddresses:        {"from", "sender", "reply-to", "to", "cc", "bcc", "resent-from", "resent-sender", "resent-reply-to", "resent-to", "resent-cc", "resent-bcc"}, // ../rfc/8621:1577
	formGroupedAddresses: {"from", "sender", "reply-to", "to", "cc", "bcc", "resent-from", "resent-sender", "resent-reply-to", "resent-to", "resent-cc", "resent-bcc"}, // ../rfc/8621:1671
	formMessageIDs:       {"message-id", "in-reply-to", "references", "resent-message-id"},                                                                             // ../rfc/8621:1698
	formDate:             {"date", "resent-date"},                                                                                                                      // ../rfc/8621:1720
	formURLs:             {"list-help", "list-unsubscribe", "list-subscribe", "list-post", "list-owner", "list-archive"},                                               // ../rfc/8621:1754
}

// headerProperty is a requested "header:..." property.
type headerProperty struct {
	Name string // Lower case.
	Form string
	All  bool
}

// parseHeaderProperty parses a property "header:{name}[:as{form}][:all]",
// returning false if the property is invalid, or the form is not allowed for the
// header field. ../rfc/8621:1802
func parseHeaderProperty(s string) (headerProperty, bool) {
	t, ok := strings.CutPrefix(s, "header:")
	if !ok {
		return headerProperty{}, false
	}
	l := strings.Split(t, ":")
	hp := headerProperty{Name: strings.ToLower(l[0]), Form: formRaw}
	if hp.Name == "" || strings.ContainsFunc(hp.Name, func(c rune) bool { return c < 33 || c > 126 }) {
		return headerProperty{}, false
	}
	l = l[1:]
	// Suffixes must be in order. ../rfc/8621:1823
	if len(l) > 0 && strings.HasPrefix(l[0], "as") {
		hp.Form = l[0][2:]
		l = l[1:]
	}
	if len(l) > 0 && l[0] == "all" {
		hp.All = true
		l = l[1:]
	}
	if len(l) > 0 {
		return headerProperty{}, false
	}
	// Raw form is allowed for all fields. All forms are allowed for fields not
	// defined in RFC 5322 or RFC 2369. Other fields only allow specific forms.
	if _, ok := formHeaderFields[hp.Form]; !ok && hp.Form != formRaw {
		return headerProperty{}, false
	}
	if hp.Form == formRaw || !knownHeaderFields[hp.Name] {
		return hp, true
	}
	return hp, slices.Contains(formHeaderFields[hp.Form], hp.Name)
}

// value returns the property value for the header fields of a message.
func (hp headerProperty) value(fields []headerField) any {
	var values []any
	for _, f := range fields {
		if strings.EqualFold(f.Name, hp.Name) {
			values = append(values, headerFormValue(f.Raw, hp.Form))
		}
	}
	if hp.All {
		if values == nil {
			return []any{}
		}
		return values
	}
	if len(values) == 0 {
		return nil
	}
	return values[len(values)-1]
}

// headerFormValue returns the value of a raw header field value in form.
func headerFormValue(raw, form string) any {
	switch form {
	case formRaw:
		return headerRaw(raw)
	case formText:
		return headerText(raw)
	case formAddresses:
		r := []jmap.EmailAddress{}
		for _, g := range headerAddressGroups(raw) {
			r = append(r, g.Addresses...)
		}
		return r
	case formGroupedAddresses:
		return headerAddressGroups(raw)
	case formMessageIDs:
		return headerMessageIDs(raw)
	case formDate:
		return headerDate(raw)
	case formURLs:
		return headerURLs(raw)
	}
	panic("unknown header form " + form)
}

// headerRaw returns the raw form: invalid UTF-8 replaced, NUL removed.
// ../rfc/8621:1441
func headerRaw(raw string) string {
	return strings.ReplaceAll(strings.ToValidUTF8(raw, "�"), "\x00", "")
}

// unfold removes the CRLF (or LF) of folded header lines.
func unfold(s string) string {
	s = strings.ReplaceAll(s, "\r\n", "")
	return strings.ReplaceAll(s, "\n", "")
}

var wordDecoder = mime.WordDecoder{
	CharsetReader: func(charset string, r io.Reader) (io.Reader, error) {
		return message.DecodeReader(charset, r), nil
	},
}

// decodeText decodes RFC 2047 encoded-words, drops control characters, and
// normalizes to NFC.
func decodeText(s string) string {
	if t, err := wordDecoder.DecodeHeader(s); err == nil {
		s = t
	}
	s = strings.Map(func(c rune) rune {
		if unicode.IsControl(c) && c != '\t' {
			return -1
		}
		return c
	}, s)
	return norm.NFC.String(strings.ToValidUTF8(s, "�"))
}

// headerText returns the text form. ../rfc/8621:1463
func headerText(raw string) string {
	return decodeText(strings.TrimLeft(unfold(raw), " "))
}

// removeComments removes RFC 5322 comments (in parentheses, can be nested) from s.
// Quoted strings are kept intact.
func removeComments(s string) string {
	var b strings.Builder
	depth := 0
	quoted := false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && (quoted || depth > 0) && i+1 < len(s):
			if depth == 0 {
				b.WriteByte(c)
				b.WriteByte(s[i+1])
			}
			i++
			continue
		case c == '"' && depth == 0:
			quoted = !quoted
		case c == '(' && !quoted:
			depth++
			continue
		case c == ')' && !quoted && depth > 0:
			depth--
			continue
		}
		if depth == 0 {
			b.WriteByte(c)
		}
	}
	return b.String()
}

// headerMessageIDs returns the message ids without <>, or nil if parsing fails.
// ../rfc/8621:1687
func headerMessageIDs(raw string) []string {
	s := removeComments(unfold(headerRaw(raw)))
	var ids []string
	for {
		s = strings.TrimLeft(s, " \t")
		if s == "" {
			break
		}
		if s[0] != '<' {
			return nil
		}
		id, rest, ok := strings.Cut(s[1:], ">")
		if !ok || id == "" {
			return nil
		}
		ids = append(ids, id)
		s = rest
	}
	return ids
}

// headerDate returns the date in RFC 3339 form, keeping the timezone offset, or
// nil if parsing fails. ../rfc/8621:1710
func headerDate(raw string) *string {
	t, err := mail.ParseDate(strings.TrimSpace(unfold(raw)))
	if err != nil {
		return nil
	}
	s := t.Truncate(time.Second).Format("2006-01-02T15:04:05Z07:00")
	return &s
}

// headerURLs returns the URLs from a list header field (RFC 2369), without <>, or
// nil if parsing fails. ../rfc/8621:1743
func headerURLs(raw string) []string {
	s := removeComments(unfold(headerRaw(raw)))
	var urls []string
	for t := range strings.SplitSeq(s, ",") {
		t = strings.TrimSpace(t)
		if t == "" {
			continue
		}
		if !strings.HasPrefix(t, "<") || !strings.HasSuffix(t, ">") {
			return nil
		}
		urls = append(urls, strings.TrimSpace(t[1:len(t)-1]))
	}
	return urls
}

// headerAddressGroups parses an address-list into groups, best effort. Addresses
// that are not in a group are put in groups with a nil name.
// ../rfc/8621:1501 ../rfc/8621:1605
func headerAddressGroups(raw string) []jmap.EmailAddressGroup {
	s := unfold(headerRaw(raw))

	groups := []jmap.EmailAddressGroup{}
	var cur *jmap.EmailAddressGroup
	inGroup := false

	addEntry := func(entry string) {
		entry = strings.TrimSpace(entry)
		if entry == "" {
			return
		}
		if cur == nil {
			groups = append(groups, jmap.EmailAddressGroup{Addresses: []jmap.EmailAddress{}})
			cur = &groups[len(groups)-1]
		}
		cur.Addresses = append(cur.Addresses, parseAddressEntry(entry))
	}

	// Split on top-level separators: "," between entries, ":" starting a group, ";"
	// ending a group. We skip quoted strings, comments and angle brackets.
	start := 0
	quoted, depth, angle := false, 0, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case c == '\\' && (quoted || depth > 0):
			i++
		case quoted:
			if c == '"' {
				quoted = false
			}
		case c == '(':
			depth++
		case depth > 0:
			if c == ')' {
				depth--
			}
		case c == '"':
			quoted = true
		case c == '<':
			angle = true
		case c == '>':
			angle = false
		case angle:
		case c == ',':
			addEntry(s[start:i])
			start = i + 1
		case c == ':' && !inGroup:
			name := decodeDisplayName(s[start:i])
			groups = append(groups, jmap.EmailAddressGroup{Name: name, Addresses: []jmap.EmailAddress{}})
			cur = &groups[len(groups)-1]
			inGroup = true
			start = i + 1
		case c == ';' && inGroup:
			addEntry(s[start:i])
			start = i + 1
			cur = nil
			inGroup = false
		}
	}
	addEntry(s[start:])
	return groups
}

// decodeDisplayName returns a display name (of a mailbox or group), with quotes
// and quoted-pairs removed, encoded-words decoded, white space trimmed. Returns
// nil for an empty name.
func decodeDisplayName(s string) *string {
	s = strings.TrimSpace(removeComments(s))
	if strings.HasPrefix(s, `"`) && strings.HasSuffix(s, `"`) && len(s) >= 2 {
		var b strings.Builder
		for i := 1; i < len(s)-1; i++ {
			if s[i] == '\\' && i+1 < len(s)-1 {
				i++
			}
			b.WriteByte(s[i])
		}
		s = b.String()
	}
	s = strings.TrimSpace(decodeText(s))
	if s == "" {
		return nil
	}
	return &s
}

var addressParser = mail.AddressParser{WordDecoder: &wordDecoder}

// parseAddressEntry parses a single mailbox, best effort: if it isn't a valid
// address, the angle-bracketed part (or the whole entry) is used as email.
func parseAddressEntry(entry string) jmap.EmailAddress {
	if a, err := addressParser.Parse(entry); err == nil {
		var name *string
		if n := strings.TrimSpace(norm.NFC.String(a.Name)); n != "" {
			name = &n
		}
		return jmap.EmailAddress{Name: name, Email: a.Address}
	}
	if i := strings.LastIndexByte(entry, '<'); i >= 0 {
		email := strings.TrimSuffix(strings.TrimSpace(entry[i+1:]), ">")
		return jmap.EmailAddress{Name: decodeDisplayName(entry[:i]), Email: strings.TrimSpace(email)}
	}
	return jmap.EmailAddress{Email: strings.TrimSpace(removeComments(entry))}
}
