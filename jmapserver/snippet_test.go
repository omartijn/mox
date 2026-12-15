package jmapserver

import (
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestSnippetRender(t *testing.T) {
	str := func(s *string) string {
		if s == nil {
			return "<nil>"
		}
		return *s
	}

	tcompare(t, str(subjectSnippet("The Foosball <competition> & more", []string{"foo", "more"})), "The <mark>Foo</mark>sball &lt;competition&gt; &amp; <mark>more</mark>")
	tcompare(t, str(subjectSnippet("nothing here", []string{"foo"})), "<nil>")
	// Overlapping and adjacent matches form a single mark.
	tcompare(t, str(subjectSnippet("abcd", []string{"abc", "bcd"})), "<mark>abcd</mark>")
	// Case-insensitive, also for non-ASCII.
	tcompare(t, str(subjectSnippet("Ünïcode", []string{"üNÏ"})), "<mark>Ünï</mark>code")

	// White space is collapsed.
	tcompare(t, str(previewSnippet("a\n\n  foo\tb", []string{"foo"})), "a <mark>foo</mark> b")

	// Context before the first match starts at a word, and the preview is limited in
	// size.
	long := strings.Repeat("word ", 100) + "match " + strings.Repeat("<other> ", 100)
	p := str(previewSnippet(long, []string{"match"}))
	if !strings.HasPrefix(p, "…word word") || !strings.Contains(p, "<mark>match</mark> &lt;other&gt;") || !strings.HasSuffix(p, "…") {
		t.Fatalf("bad preview %q", p)
	}
	if len(p) > maxSnippetPreview || !utf8.ValidString(p) {
		t.Fatalf("preview too long or invalid, %d bytes: %q", len(p), p)
	}

	// A cut off inside a match closes the mark.
	p = str(previewSnippet(strings.Repeat("x", 300), []string{"x"}))
	if !strings.HasPrefix(p, "<mark>xxx") || !strings.HasSuffix(p, "</mark>…") || len(p) > maxSnippetPreview {
		t.Fatalf("bad preview %q", p)
	}

	tcompare(t, htmlText(strings.NewReader(`<p>a &amp; b</p><script>foo</script><style>bar</style><div>c</div>`)), " a & b      c ")
}

func TestSearchSnippetGet(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	mplain := tdeliverMsg(t, acc, "Inbox", store.Message{}, "Subject: Foosball match\r\nMessage-Id: <s1@mox.example>\r\n\r\nThe foosball competition will be held in the stadium.\r\n")
	mhtml := tdeliverMsg(t, acc, "Inbox", store.Message{}, "Subject: other\r\nMessage-Id: <s2@mox.example>\r\nContent-Type: text/html\r\n\r\n<p>results &lt;1 widget</p><script>var foo</script><p>Foo/bar</p>\r\n")
	malt := tdeliverMsg(t, acc, "Inbox", store.Message{}, "Subject: alt\r\nMessage-Id: <s3@mox.example>\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=x\r\n\r\n--x\r\nContent-Type: text/plain\r\n\r\nnothing\r\n--x\r\nContent-Type: text/plain\r\nContent-Disposition: attachment; filename=a.txt\r\n\r\nfoo in attachment\r\n--x\r\nContent-Type: text/plain\r\n\r\nsecond foo part\r\n--x--\r\n")
	eplain, ehtml, ealt := formatID(prefixEmail, mplain.ID), formatID(prefixEmail, mhtml.ID), formatID(prefixEmail, malt.ID)

	var resp jmap.SearchSnippetGetResponse
	get := func(filter string, ids ...string) map[string][2]string {
		t.Helper()
		tcall1(t, s, "SearchSnippet/get", `{"accountId": "`+accID+`", "filter": `+filter+`, "emailIds": ["`+strings.Join(ids, `", "`)+`"]}`, &resp)
		m := map[string][2]string{}
		for _, sn := range resp.List {
			var r [2]string
			if sn.Subject != nil {
				r[0] = *sn.Subject
			}
			if sn.Preview != nil {
				r[1] = *sn.Preview
			}
			m[sn.EmailID] = r
		}
		return m
	}

	r := get(`{"text": "foo"}`, eplain, ehtml, ealt, "e999", "bogus")
	tcompare(t, r[eplain], [2]string{"<mark>Foo</mark>sball match", "The <mark>foo</mark>sball competition will be held in the stadium."})
	// Script contents are skipped, entities are decoded and escaped again.
	tcompare(t, r[ehtml], [2]string{"", "results &lt;1 widget <mark>Foo</mark>/bar"})
	// Attachments are skipped.
	tcompare(t, r[ealt], [2]string{"", "second <mark>foo</mark> part"})
	tcompare(t, resp.NotFound, []string{"e999", "bogus"})

	// Subject conditions only mark the subject, body conditions only the body.
	r = get(`{"subject": "match"}`, eplain)
	tcompare(t, r[eplain], [2]string{"Foosball <mark>match</mark>", ""})
	r = get(`{"body": "stadium"}`, eplain)
	tcompare(t, r[eplain], [2]string{"", "The foosball competition will be held in the <mark>stadium</mark>."})

	// Terms in NOT conditions are not marked, terms in OR conditions are.
	r = get(`{"operator": "OR", "conditions": [{"body": "held"}, {"operator": "NOT", "conditions": [{"text": "foosball"}]}]}`, eplain)
	tcompare(t, r[eplain], [2]string{"", "The foosball competition will be <mark>held</mark> in the stadium."})

	// Without text conditions, no snippets.
	r = get(`{"hasKeyword": "$seen"}`, eplain)
	tcompare(t, r[eplain], [2]string{})
	r = get(`null`, eplain)
	tcompare(t, r[eplain], [2]string{})
	tcompare(t, resp.NotFound == nil, true)

	tcallErr(t, s, "SearchSnippet/get", `{"accountId": "`+accID+`", "filter": {"bogus": true}, "emailIds": []}`, jmap.ErrorUnsupportedFilter)
}
