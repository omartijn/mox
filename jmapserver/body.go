package jmapserver

import (
	"bytes"
	"fmt"
	"io"
	"slices"
	"strings"
	"unicode/utf8"

	"golang.org/x/text/encoding/ianaindex"

	"github.com/mjl-/mox/message"
)

// Properties of body parts. ../rfc/8621:1921
var bodyPartProperties = []string{"partId", "blobId", "size", "headers", "name", "type", "charset", "disposition", "cid", "language", "location", "subParts"}

// Default body part properties. ../rfc/8621:2319
var bodyPartDefaultProperties = []string{"partId", "blobId", "size", "name", "type", "charset", "disposition", "cid", "language", "location"}

// xcheckBodyProperties checks the requested body part properties, which can
// include "header:..." properties.
func xcheckBodyProperties(properties []string) []string {
	if properties == nil {
		return bodyPartDefaultProperties
	}
	var l []string
	for _, p := range properties {
		if _, ok := parseHeaderProperty(p); !ok {
			l = append(l, p)
		}
	}
	xcheckProperties(l, bodyPartProperties)
	return properties
}

// bodyPart is a MIME part of a message, with the properties needed for
// determining the textBody, htmlBody and attachments.
type bodyPart struct {
	Part        *message.Part
	PartID      string // Empty for multipart.
	Type        string // Lower case, e.g. "text/plain".
	Disposition string // Lower case, without parameters. Empty if absent.
	Name        string // Filename, empty if absent.
	SubParts    []*bodyPart
}

// newBodyPart returns a bodyPart for p, recursively for multiparts. Message parts
// (message/rfc822) are not recursed into. ../rfc/8621:2028
func newBodyPart(p *message.Part, partID, parentType string) *bodyPart {
	bp := &bodyPart{Part: p, PartID: partID}
	if p.MediaType == "" {
		// Implicit type. ../rfc/8621:1970
		if parentType == "multipart/digest" {
			bp.Type = "message/rfc822"
		} else {
			bp.Type = "text/plain"
		}
	} else {
		bp.Type = strings.ToLower(p.MediaType + "/" + p.MediaSubType)
	}
	disp, name, _ := p.DispositionFilename()
	bp.Disposition = strings.ToLower(disp)
	if bp.Disposition == "" && p.ContentDisposition != nil {
		// Could not parse, use value without parameters.
		s, _, _ := strings.Cut(*p.ContentDisposition, ";")
		bp.Disposition = strings.ToLower(strings.TrimSpace(s))
	}
	bp.Name = name
	if strings.HasPrefix(bp.Type, "multipart/") {
		bp.PartID = ""
		for i := range p.Parts {
			subID := fmt.Sprintf("%d", i+1)
			if partID != "" && partID != "0" {
				subID = partID + "." + subID
			}
			bp.SubParts = append(bp.SubParts, newBodyPart(&p.Parts[i], subID, bp.Type))
		}
	}
	return bp
}

// bodyStructure returns the structure of the message. A non-multipart message
// has part id "1", parts of multipart messages are numbered like IMAP sections,
// e.g. "1", "2.1".
func bodyStructure(p *message.Part) *bodyPart {
	partID := "1"
	if p.MediaType == "MULTIPART" {
		partID = "0" // Not used, children start at "1".
	}
	return newBodyPart(p, partID, "")
}

// Charset returns the charset for a text part, the implicit charset us-ascii if
// absent, or empty if not a text part. ../rfc/8621:1980
func (bp *bodyPart) Charset() string {
	if bp.Part.MediaType == "" {
		return "us-ascii"
	}
	if !strings.HasPrefix(bp.Type, "text/") {
		return ""
	}
	if cs := bp.Part.ContentTypeParams["charset"]; cs != "" {
		return cs
	}
	return "us-ascii"
}

// walk calls fn for each part, depth-first.
func (bp *bodyPart) walk(fn func(bp *bodyPart)) {
	fn(bp)
	for _, sp := range bp.SubParts {
		sp.walk(fn)
	}
}

func isInlineMediaType(t string) bool {
	return strings.HasPrefix(t, "image/") || strings.HasPrefix(t, "audio/") || strings.HasPrefix(t, "video/")
}

// bodyLists determines the textBody, htmlBody and attachments for a message,
// using the algorithm suggested by the RFC. ../rfc/8621:2157
func bodyLists(root *bodyPart) (textBody, htmlBody, attachments []*bodyPart) {
	textBody = []*bodyPart{}
	htmlBody = []*bodyPart{}
	attachments = []*bodyPart{}
	parseStructure([]*bodyPart{root}, "mixed", false, &htmlBody, &textBody, &attachments)
	return
}

// parseStructure follows the javascript function from the RFC. A nil htmlBody or
// textBody (pointer) means we are no longer collecting parts for that list.
func parseStructure(parts []*bodyPart, multipartType string, inAlternative bool, htmlBody, textBody, attachments *[]*bodyPart) {
	textLength, htmlLength := -1, -1
	if textBody != nil {
		textLength = len(*textBody)
	}
	if htmlBody != nil {
		htmlLength = len(*htmlBody)
	}

	for i, part := range parts {
		isMultipart := strings.HasPrefix(part.Type, "multipart/")
		isInline := part.Disposition != "attachment" &&
			(part.Type == "text/plain" || part.Type == "text/html" || isInlineMediaType(part.Type)) &&
			(i == 0 || multipartType != "related" && (isInlineMediaType(part.Type) || part.Name == ""))

		if isMultipart {
			subMultiType := strings.TrimPrefix(part.Type, "multipart/")
			parseStructure(part.SubParts, subMultiType, inAlternative || subMultiType == "alternative", htmlBody, textBody, attachments)
		} else if isInline {
			if multipartType == "alternative" {
				switch part.Type {
				case "text/plain":
					*textBody = append(*textBody, part)
				case "text/html":
					*htmlBody = append(*htmlBody, part)
				default:
					*attachments = append(*attachments, part)
				}
				continue
			} else if inAlternative {
				if part.Type == "text/plain" {
					htmlBody = nil
				}
				if part.Type == "text/html" {
					textBody = nil
				}
			}
			if textBody != nil {
				*textBody = append(*textBody, part)
			}
			if htmlBody != nil {
				*htmlBody = append(*htmlBody, part)
			}
			if (textBody == nil || htmlBody == nil) && isInlineMediaType(part.Type) {
				*attachments = append(*attachments, part)
			}
		} else {
			*attachments = append(*attachments, part)
		}
	}

	if multipartType == "alternative" && textBody != nil && htmlBody != nil {
		// Found html part only.
		if textLength == len(*textBody) && htmlLength != len(*htmlBody) {
			*textBody = append(*textBody, (*htmlBody)[htmlLength:]...)
		}
		// Found plain text part only.
		if htmlLength == len(*htmlBody) && textLength != len(*textBody) {
			*htmlBody = append(*htmlBody, (*textBody)[textLength:]...)
		}
	}
}

// hasAttachment returns whether any of the attachments is not inline.
// ../rfc/8621:2112
func hasAttachment(attachments []*bodyPart) bool {
	for _, bp := range attachments {
		if bp.Disposition != "inline" {
			return true
		}
	}
	return false
}

// bodyPartBlobID returns the blob id for a part: the blob id of the message,
// e.g. "b" followed by the message id, an underscore, and the part id with dots
// replaced by underscores (dots are not allowed in ids).
func bodyPartBlobID(messageBlobID string, partID string) string {
	return messageBlobID + "_" + strings.ReplaceAll(partID, ".", "_")
}

// xprops returns the requested properties of a body part. For multiparts, subParts
// is always included in the structure, otherwise the structure is lost.
func (bp *bodyPart) xprops(messageBlobID string, properties []string, withSubParts bool) map[string]any {
	var fields []headerField
	headers := func() []headerField {
		if fields == nil {
			header, err := io.ReadAll(bp.Part.HeaderReader())
			if err != nil {
				panic(fmt.Errorf("reading part header: %v", err))
			}
			fields = parseHeaderFields(header)
		}
		return fields
	}

	isMultipart := strings.HasPrefix(bp.Type, "multipart/")
	p := bp.Part
	nilIfEmpty := func(s string) any {
		if s == "" {
			return nil
		}
		return s
	}

	r := map[string]any{}
	for _, prop := range properties {
		switch prop {
		case "partId":
			r[prop] = nilIfEmpty(bp.PartID)
		case "blobId":
			if isMultipart {
				r[prop] = nil
			} else {
				r[prop] = bodyPartBlobID(messageBlobID, bp.PartID)
			}
		case "size":
			if isMultipart {
				r[prop] = 0
			} else {
				r[prop] = p.DecodedSize
			}
		case "headers":
			l := []any{}
			for _, f := range headers() {
				l = append(l, map[string]string{"name": f.Name, "value": headerRaw(f.Raw)})
			}
			r[prop] = l
		case "name":
			r[prop] = nilIfEmpty(decodeText(bp.Name))
		case "type":
			r[prop] = bp.Type
		case "charset":
			r[prop] = nilIfEmpty(bp.Charset())
		case "disposition":
			r[prop] = nilIfEmpty(bp.Disposition)
		case "cid":
			var cid any
			if p.ContentID != nil {
				s := strings.TrimSpace(removeComments(*p.ContentID))
				s = strings.TrimSuffix(strings.TrimPrefix(s, "<"), ">")
				cid = nilIfEmpty(strings.TrimSpace(s))
			}
			r[prop] = cid
		case "language":
			var langs []string
			if p.ContentLanguage != nil {
				for s := range strings.SplitSeq(removeComments(*p.ContentLanguage), ",") {
					if s = strings.TrimSpace(s); s != "" {
						langs = append(langs, s)
					}
				}
			}
			r[prop] = langs
		case "location":
			var loc any
			if p.ContentLocation != nil {
				loc = nilIfEmpty(strings.TrimSpace(removeComments(unfold(*p.ContentLocation))))
			}
			r[prop] = loc
		case "subParts":
			// Handled below.
		default:
			hp, ok := parseHeaderProperty(prop)
			if !ok {
				panic(fmt.Sprintf("unknown body part property %q", prop))
			}
			r[prop] = hp.value(headers())
		}
	}
	if isMultipart && (withSubParts || slices.Contains(properties, "subParts")) {
		l := []any{}
		for _, sp := range bp.SubParts {
			l = append(l, sp.xprops(messageBlobID, properties, withSubParts))
		}
		r["subParts"] = l
	} else if slices.Contains(properties, "subParts") {
		r["subParts"] = nil
	}
	return r
}

// bodyValue is the decoded text content of a part. ../rfc/8621:2033
type bodyValue struct {
	Value             string `json:"value"`
	IsEncodingProblem bool   `json:"isEncodingProblem"`
	IsTruncated       bool   `json:"isTruncated"`
}

// Content-Transfer-Encodings that we can decode, or that don't need decoding.
var knownTransferEncodings = []string{"", "7BIT", "8BIT", "BINARY", "BASE64", "QUOTED-PRINTABLE"}

// xbodyValue returns the decoded text of a text part, with CRLF replaced by LF,
// truncated to maxBytes if > 0.
func (bp *bodyPart) xbodyValue(maxBytes int64) bodyValue {
	p := bp.Part
	var bv bodyValue

	var cte string
	if p.ContentTransferEncoding != nil {
		cte = *p.ContentTransferEncoding
	}
	if !slices.Contains(knownTransferEncodings, cte) {
		bv.IsEncodingProblem = true
	}
	switch cs := strings.ToLower(bp.Charset()); cs {
	case "", "us-ascii", "utf-8":
	default:
		enc, _ := ianaindex.MIME.Encoding(cs)
		if enc == nil {
			enc, _ = ianaindex.IANA.Encoding(cs)
		}
		if enc == nil {
			bv.IsEncodingProblem = true
		}
	}

	buf, err := io.ReadAll(p.ReaderUTF8OrBinary())
	if err != nil {
		// Decoding errors, e.g. bad base64. We return what we have.
		bv.IsEncodingProblem = true
	}
	buf = bytes.ReplaceAll(buf, []byte("\r\n"), []byte("\n"))
	buf = bytes.ReplaceAll(buf, []byte{0}, nil)
	if !utf8.Valid(buf) {
		bv.IsEncodingProblem = true
		buf = bytes.ToValidUTF8(buf, []byte("�"))
	}
	s := string(buf)

	// Truncate, on a codepoint boundary, and not inside an html tag. ../rfc/8621:2337
	if maxBytes > 0 && int64(len(s)) > maxBytes {
		n := int(maxBytes)
		for n > 0 && !utf8.RuneStart(s[n]) {
			n--
		}
		s = s[:n]
		if bp.Type == "text/html" {
			if i := strings.LastIndexByte(s, '<'); i >= 0 && i > strings.LastIndexByte(s, '>') {
				s = s[:i]
			}
		}
		bv.IsTruncated = true
	}
	bv.Value = s
	return bv
}

// previewText returns the preview cleaned up for JMAP: white space collapsed, at
// most 256 characters. ../rfc/8621:2135
func previewText(s string) string {
	s = strings.Join(strings.Fields(s), " ")
	if utf8.RuneCountInString(s) > 256 {
		r := []rune(s)
		s = string(r[:256])
	}
	return s
}
