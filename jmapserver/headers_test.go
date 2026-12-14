package jmapserver

import (
	"testing"

	"github.com/mjl-/mox/jmap"
)

func ptr[T any](v T) *T {
	return &v
}

func TestParseHeaderFields(t *testing.T) {
	header := "Received: from a\r\n\tby b; Mon, 14 Dec 2026 10:00:00 +0100\r\nSubject: =?utf-8?q?h=C3=A9llo?=\r\n world\r\nX-Bare: lf\nbogus line\r\nTo:x@y.example\r\n\r\nbody: not a header\r\n"
	tcompare(t, parseHeaderFields([]byte(header)), []headerField{
		{"Received", " from a\r\n\tby b; Mon, 14 Dec 2026 10:00:00 +0100"},
		{"Subject", " =?utf-8?q?h=C3=A9llo?=\r\n world"},
		{"X-Bare", " lf"},
		{"To", "x@y.example"},
	})
	tcompare(t, parseHeaderFields(nil), []headerField(nil))
}

func TestParseHeaderProperty(t *testing.T) {
	good := map[string]headerProperty{
		"header:Subject":                         {"subject", formRaw, false},
		"header:subject:asText":                  {"subject", formText, false},
		"header:Resent-To:asAddresses:all":       {"resent-to", formAddresses, true},
		"header:From:asGroupedAddresses":         {"from", formGroupedAddresses, false},
		"header:X-Custom:asDate":                 {"x-custom", formDate, false},
		"header:X-Custom:all":                    {"x-custom", formRaw, true},
		"header:List-Unsubscribe:asURLs":         {"list-unsubscribe", formURLs, false},
		"header:Resent-Reply-To:asAddresses":     {"resent-reply-to", formAddresses, false},
		"header:List-Id:asText":                  {"list-id", formText, false},
		"header:References:asMessageIds:all":     {"references", formMessageIDs, true},
		"header:Received:asRaw:all":              {"received", formRaw, true},
		"header:Date:asDate":                     {"date", formDate, false},
		"header:Message-ID:asMessageIds":         {"message-id", formMessageIDs, false},
		"header:X-Thing:asGroupedAddresses:all":  {"x-thing", formGroupedAddresses, true},
		"header:Comments:asText":                 {"comments", formText, false},
		"header:List-Post:asURLs:all":            {"list-post", formURLs, true},
		"header:Resent-Message-ID:asMessageIds":  {"resent-message-id", formMessageIDs, false},
		"header:Resent-Date:asDate":              {"resent-date", formDate, false},
		"header:x-weird!#$%&'*+-.^_`|~:asText":   {"x-weird!#$%&'*+-.^_`|~", formText, false},
		"header:Keywords:asText":                 {"keywords", formText, false},
		"header:Sender:asAddresses":              {"sender", formAddresses, false},
		"header:Bcc:asGroupedAddresses:all":      {"bcc", formGroupedAddresses, true},
		"header:Reply-To:asAddresses":            {"reply-to", formAddresses, false},
		"header:In-Reply-To:asMessageIds":        {"in-reply-to", formMessageIDs, false},
		"header:List-Archive:asURLs":             {"list-archive", formURLs, false},
		"header:Cc:asAddresses:all":              {"cc", formAddresses, true},
		"header:Resent-Sender:asAddresses":       {"resent-sender", formAddresses, false},
		"header:To:asRaw":                        {"to", formRaw, false},
		"header:Return-Path":                     {"return-path", formRaw, false},
		"header:Resent-Bcc:asGroupedAddresses":   {"resent-bcc", formGroupedAddresses, false},
		"header:List-Owner:asURLs":               {"list-owner", formURLs, false},
		"header:List-Help:asURLs":                {"list-help", formURLs, false},
		"header:List-Subscribe:asURLs":           {"list-subscribe", formURLs, false},
		"header:Resent-Cc:asAddresses":           {"resent-cc", formAddresses, false},
		"header:Resent-From:asGroupedAddresses":  {"resent-from", formGroupedAddresses, false},
		"header:DKIM-Signature:asMessageIds:all": {"dkim-signature", formMessageIDs, true},
	}
	for s, exp := range good {
		hp, ok := parseHeaderProperty(s)
		if !ok {
			t.Fatalf("property %q: not ok", s)
		}
		tcompare(t, hp, exp)
	}
	for _, s := range []string{
		"header:",
		"header",
		"subject",
		"header:From:asDate",          // Form not allowed for From.
		"header:Subject:asAddresses",  // Not allowed for Subject.
		"header:Date:asText",          // Not allowed for Date.
		"header:Received:asText",      // Defined in RFC 5322, not allowed.
		"header:List-Post:asText",     // Defined in RFC 2369, not allowed.
		"header:X-Custom:asBogus",     // Unknown form.
		"header:X-Custom:all:asText",  // Wrong order.
		"header:X-Custom:asText:all:", // Trailing.
		"header:X Custom",             // Space not allowed.
		"header:X-Custom:bogus",
	} {
		if _, ok := parseHeaderProperty(s); ok {
			t.Fatalf("property %q: ok, expected invalid", s)
		}
	}
}

func TestHeaderForms(t *testing.T) {
	// Example from RFC 8621. ../rfc/8621:1550
	const addrs = " \"  James Smythe\" <james@example.com>, Friends:\r\n  jane@example.com, =?UTF-8?Q?John_Sm=C3=AEth?=\r\n  <john@example.com>;"
	tcompare(t, headerFormValue(addrs, formAddresses), []jmap.EmailAddress{
		{Name: ptr("James Smythe"), Email: "james@example.com"},
		{Email: "jane@example.com"},
		{Name: ptr("John Smîth"), Email: "john@example.com"},
	})
	tcompare(t, headerFormValue(addrs, formGroupedAddresses), []jmap.EmailAddressGroup{
		{Addresses: []jmap.EmailAddress{{Name: ptr("James Smythe"), Email: "james@example.com"}}},
		{Name: ptr("Friends"), Addresses: []jmap.EmailAddress{
			{Email: "jane@example.com"},
			{Name: ptr("John Smîth"), Email: "john@example.com"},
		}},
	})
	// Empty group, comment as name, invalid address handled best effort.
	tcompare(t, headerFormValue(" Undisclosed recipients:;", formGroupedAddresses), []jmap.EmailAddressGroup{
		{Name: ptr("Undisclosed recipients"), Addresses: []jmap.EmailAddress{}},
	})
	tcompare(t, headerFormValue(" jane@example.com (Jane Doe), bogus, Some One <not an address>, \"a, b\" <ab@example.com>", formAddresses), []jmap.EmailAddress{
		{Name: ptr("Jane Doe"), Email: "jane@example.com"},
		{Email: "bogus"},
		{Name: ptr("Some One"), Email: "not an address"},
		{Name: ptr("a, b"), Email: "ab@example.com"},
	})
	tcompare(t, headerFormValue("", formAddresses), []jmap.EmailAddress{})

	// Raw keeps everything, but fixes invalid UTF-8 and removes NUL.
	tcompare(t, headerFormValue(" a\r\n b\x00\xff", formRaw), " a\r\n b�")

	// Text: unfolded, leading space removed, encoded-words decoded, NFC.
	tcompare(t, headerFormValue(" =?utf-8?q?h=C3=A9llo?=\r\n world\t", formText), "héllo world\t")
	tcompare(t, headerFormValue(" é", formText), "é")

	tcompare(t, headerFormValue(" <a@b.example> (comment)\r\n <c@d.example>", formMessageIDs), []string{"a@b.example", "c@d.example"})
	tcompare(t, headerFormValue(" bogus", formMessageIDs), []string(nil))
	tcompare(t, headerFormValue(" ", formMessageIDs), []string(nil))

	tcompare(t, headerFormValue(" Mon, 14 Dec 2026 10:20:30 +0100 (CET)", formDate), ptr("2026-12-14T10:20:30+01:00"))
	tcompare(t, headerFormValue(" Mon, 14 Dec 2026 10:20:30 +0000", formDate), ptr("2026-12-14T10:20:30Z"))
	tcompare(t, headerFormValue(" bogus", formDate), (*string)(nil))

	tcompare(t, headerFormValue(" <mailto:list@example.com?subject=help> (List Instructions),\r\n <https://example.com/help>", formURLs), []string{"mailto:list@example.com?subject=help", "https://example.com/help"})
	tcompare(t, headerFormValue(" mailto:x@y", formURLs), []string(nil))
}

func TestHeaderPropertyValue(t *testing.T) {
	fields := []headerField{
		{"Received", " one"},
		{"received", " two"},
		{"Subject", " hi"},
	}
	tcompare(t, headerProperty{"received", formRaw, false}.value(fields), " two")
	tcompare(t, headerProperty{"received", formRaw, true}.value(fields), []any{" one", " two"})
	tcompare(t, headerProperty{"x-missing", formRaw, false}.value(fields), nil)
	tcompare(t, headerProperty{"x-missing", formRaw, true}.value(fields), []any{})
}
