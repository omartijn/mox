package jmapserver

import (
	"encoding/json"
	"errors"
	"fmt"
	"html"
	"io"
	"slices"
	"strings"
	"unicode"

	xhtml "golang.org/x/net/html"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/message"
	"github.com/mjl-/mox/store"
)

// Maximum size of a snippet preview in bytes, including markup. ../rfc/8621:3818
const maxSnippetPreview = 255

// Number of characters of context to show before the first match in a preview.
const snippetContext = 60

// Maximum number of bytes of a text part to search for a match.
const maxSnippetPartSize = 1024 * 1024

// snippetTerms gathers the terms from the filter that can be highlighted in the
// subject and in the body. Terms in NOT conditions are skipped, they can't be in a
// matching message.
func snippetTerms(f *emailFilter, subjectTerms, bodyTerms *[]string) {
	if f == nil || f.Operator == "NOT" {
		return
	}
	for _, sub := range f.Conditions {
		snippetTerms(sub, subjectTerms, bodyTerms)
	}
	if c := f.Cond; c != nil {
		if c.Text != nil {
			l := searchTerms(*c.Text)
			*subjectTerms = append(*subjectTerms, l...)
			*bodyTerms = append(*bodyTerms, l...)
		}
		*subjectTerms = append(*subjectTerms, c.subjectTerms...)
		if c.Body != nil {
			*bodyTerms = append(*bodyTerms, searchTerms(*c.Body)...)
		}
	}
}

// markTerms returns for each rune in text whether it is part of a match of one of
// the terms, case-insensitive.
func markTerms(text []rune, terms []string) (marks []bool, found bool) {
	lower := make([]rune, len(text))
	for i, c := range text {
		lower[i] = unicode.ToLower(c)
	}
	marks = make([]bool, len(text))
	for _, t := range terms {
		term := []rune(t)
		for i, c := range term {
			term[i] = unicode.ToLower(c)
		}
		if len(term) == 0 {
			continue
		}
	next:
		for i := 0; i+len(term) <= len(lower); i++ {
			for j, c := range term {
				if lower[i+j] != c {
					continue next
				}
			}
			for j := range term {
				marks[i+j] = true
			}
			found = true
		}
	}
	return marks, found
}

// renderMarked returns text from start, HTML-escaped and with matching runs
// wrapped in <mark></mark>. If maxSize > 0, the result is at most maxSize bytes,
// with an ellipsis appended when text was cut off.
func renderMarked(text []rune, marks []bool, start, maxSize int) string {
	const ellipsis = "…"
	var b strings.Builder
	inMark := false
	for i := start; i < len(text); i++ {
		var piece string
		if marks[i] && !inMark {
			piece = "<mark>"
		} else if !marks[i] && inMark {
			piece = "</mark>"
		}
		piece += html.EscapeString(string(text[i]))
		if maxSize > 0 {
			need := len(piece) + len(ellipsis)
			if inMark || marks[i] {
				need += len("</mark>")
			}
			if b.Len()+need > maxSize {
				if inMark {
					b.WriteString("</mark>")
				}
				b.WriteString(ellipsis)
				return b.String()
			}
		}
		b.WriteString(piece)
		inMark = marks[i]
	}
	if inMark {
		b.WriteString("</mark>")
	}
	return b.String()
}

// subjectSnippet returns the subject with matches marked, or nil if there are no
// matches.
func subjectSnippet(subject string, terms []string) *string {
	text := []rune(subject)
	marks, found := markTerms(text, terms)
	if !found {
		return nil
	}
	s := renderMarked(text, marks, 0, 0)
	return &s
}

// previewSnippet returns a section of text around the first match, with matches
// marked, or nil if there are no matches.
func previewSnippet(text string, terms []string) *string {
	// Collapse white space, including newlines.
	runes := []rune(strings.Join(strings.Fields(text), " "))
	marks, found := markTerms(runes, terms)
	if !found {
		return nil
	}
	first := slices.Index(marks, true)
	// Start some context before the first match, at the start of a word.
	start := max(0, first-snippetContext)
	if start > 0 {
		if i := slices.Index(runes[start:first], ' '); i >= 0 {
			start += i + 1
		}
	}
	var prefix string
	if start > 0 {
		prefix = "…"
	}
	s := prefix + renderMarked(runes, marks, start, maxSnippetPreview-len(prefix))
	return &s
}

// htmlText returns the text of an HTML document, without the contents of script
// and style elements.
func htmlText(r io.Reader) string {
	z := xhtml.NewTokenizer(r)
	var b strings.Builder
	skip := 0
	for {
		switch tt := z.Next(); tt {
		case xhtml.ErrorToken:
			return b.String()
		case xhtml.StartTagToken, xhtml.EndTagToken:
			name, _ := z.TagName()
			if string(name) == "script" || string(name) == "style" {
				if tt == xhtml.StartTagToken {
					skip++
				} else if skip > 0 {
					skip--
				}
			}
			// Elements typically separate words.
			b.WriteByte(' ')
		case xhtml.TextToken:
			if skip == 0 {
				b.Write(z.Text())
			}
		}
	}
}

// xbodySnippet returns the preview snippet for the first text part with a match,
// or nil.
func (ar *apiRequest) xbodySnippet(p *message.Part, terms []string) *string {
	if len(p.Parts) > 0 {
		for i := range p.Parts {
			if s := ar.xbodySnippet(&p.Parts[i], terms); s != nil {
				return s
			}
		}
		return nil
	}
	if disp, _, err := p.DispositionFilename(); err == nil && strings.EqualFold(disp, "attachment") {
		return nil
	}
	r := io.LimitReader(p.ReaderUTF8OrBinary(), maxSnippetPartSize)
	var text string
	switch p.MediaType + "/" + p.MediaSubType {
	case "TEXT/PLAIN", "/":
		buf, err := io.ReadAll(r)
		if err != nil {
			ar.log.Debugx("reading text part for search snippet", err)
			return nil
		}
		text = string(buf)
	case "TEXT/HTML":
		text = htmlText(r)
	default:
		return nil
	}
	return previewSnippet(text, terms)
}

// methodSearchSnippetGet implements SearchSnippet/get. ../rfc/8621:3849
func methodSearchSnippetGet(ar *apiRequest, args json.RawMessage) any {
	var req struct {
		AccountID string          `json:"accountId"`
		Filter    json.RawMessage `json:"filter"`
		EmailIDs  []string        `json:"emailIds"`
	}
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	if len(req.EmailIDs) > maxObjectsInGet {
		xmethodErrorf(jmap.ErrorRequestTooLarge, "too many ids, max %d", maxObjectsInGet)
	}
	filter := xparseEmailFilter(req.Filter, 0)
	var subjectTerms, bodyTerms []string
	snippetTerms(filter, &subjectTerms, &bodyTerms)

	resp := jmap.SearchSnippetGetResponse{AccountID: ar.accountID, List: []jmap.SearchSnippet{}}
	ar.xdbread(func(tx *bstore.Tx) {
		for _, id := range req.EmailIDs {
			msgID, ok := parseID(prefixEmail, id)
			m := store.Message{ID: msgID}
			if ok {
				if err := tx.Get(&m); errors.Is(err, bstore.ErrAbsent) {
					ok = false
				} else if err != nil {
					panic(fmt.Errorf("get message: %v", err))
				}
			}
			if !ok || !messageVisible(m) {
				resp.NotFound = append(resp.NotFound, id)
				continue
			}

			snippet := jmap.SearchSnippet{EmailID: id}
			if len(subjectTerms) > 0 || len(bodyTerms) > 0 {
				func() {
					qm := &queryMsg{ar: ar, m: m}
					defer qm.close()
					if len(subjectTerms) > 0 {
						snippet.Subject = subjectSnippet(qm.envelope().Subject, subjectTerms)
					}
					if len(bodyTerms) > 0 {
						snippet.Preview = ar.xbodySnippet(qm.xpart(), bodyTerms)
					}
				}()
			}
			resp.List = append(resp.List, snippet)
		}
	})
	return resp
}
