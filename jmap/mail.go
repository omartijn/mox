package jmap

// Capabilities for JMAP Mail, RFC 8621.
const (
	CapabilityMail = "urn:ietf:params:jmap:mail" // ../rfc/8621:260
)

// MailCapabilities is the value for CapabilityMail in
// Account.AccountCapabilities. In Session.Capabilities, the value is an empty
// object. ../rfc/8621:267
type MailCapabilities struct {
	MaxMailboxesPerEmail       *int64   `json:"maxMailboxesPerEmail"` // Nil means no limit.
	MaxMailboxDepth            *int64   `json:"maxMailboxDepth"`      // Nil means no limit.
	MaxSizeMailboxName         int64    `json:"maxSizeMailboxName"`   // In bytes, at least 100.
	MaxSizeAttachmentsPerEmail int64    `json:"maxSizeAttachmentsPerEmail"`
	EmailQuerySortOptions      []string `json:"emailQuerySortOptions"`
	MayCreateTopLevelMailbox   bool     `json:"mayCreateTopLevelMailbox"`
}

// Mailbox is a named set of emails, like an IMAP mailbox. ../rfc/8621:474
type Mailbox struct {
	ID            string        `json:"id"`
	Name          string        `json:"name"`     // Name of this mailbox, not including the names of parents.
	ParentID      *string       `json:"parentId"` // Nil for top-level mailboxes.
	Role          *string       `json:"role"`     // E.g. "inbox", "sent", "trash", lower case IMAP special-use attribute names.
	SortOrder     int64         `json:"sortOrder"`
	TotalEmails   int64         `json:"totalEmails"`
	UnreadEmails  int64         `json:"unreadEmails"`
	TotalThreads  int64         `json:"totalThreads"`
	UnreadThreads int64         `json:"unreadThreads"`
	MyRights      MailboxRights `json:"myRights"`
	IsSubscribed  bool          `json:"isSubscribed"`
}

// MailboxRights are the rights the user has for a mailbox. ../rfc/8621:627
type MailboxRights struct {
	MayReadItems   bool `json:"mayReadItems"`
	MayAddItems    bool `json:"mayAddItems"`
	MayRemoveItems bool `json:"mayRemoveItems"`
	MaySetSeen     bool `json:"maySetSeen"`
	MaySetKeywords bool `json:"maySetKeywords"`
	MayCreateChild bool `json:"mayCreateChild"`
	MayRename      bool `json:"mayRename"`
	MayDelete      bool `json:"mayDelete"`
	MaySubmit      bool `json:"maySubmit"`
}

// MailboxChangesResponse is the response for Mailbox/changes, with an additional
// field. ../rfc/8621:740
type MailboxChangesResponse struct {
	ChangesResponse

	// If not nil, only these count-related properties of the updated mailboxes have
	// changed.
	UpdatedProperties []string `json:"updatedProperties"`
}

// Thread is a list of emails that belong together, e.g. replies. ../rfc/8621:1102
type Thread struct {
	ID       string   `json:"id"`
	EmailIDs []string `json:"emailIds"` // Sorted by receivedAt, oldest first.
}

// EmailAddress is a parsed address from a header field. ../rfc/8621:1519
type EmailAddress struct {
	Name  *string `json:"name"` // Display name, or comment following the address. Nil if absent.
	Email string  `json:"email"`
}

// EmailAddressGroup is a group of addresses from a header field. Addresses that
// are not in a group are in a group with a nil name. ../rfc/8621:1631
type EmailAddressGroup struct {
	Name      *string        `json:"name"`
	Addresses []EmailAddress `json:"addresses"`
}

// EmailHeader is a header field of a message, with its value in raw form.
// ../rfc/8621:1778
type EmailHeader struct {
	Name  string `json:"name"` // With capitalization as in message.
	Value string `json:"value"`
}

// Capability for identities and email submission. ../rfc/8621:350
const CapabilitySubmission = "urn:ietf:params:jmap:submission"

// SubmissionCapabilities is the value for CapabilitySubmission in
// Account.AccountCapabilities. In Session.Capabilities, the value is an empty
// object. ../rfc/8621:356
type SubmissionCapabilities struct {
	MaxDelayedSend       int64               `json:"maxDelayedSend"`       // In seconds, 0 if delayed send is not supported.
	SubmissionExtensions map[string][]string `json:"submissionExtensions"` // EHLO keywords with their arguments.
}

// Identity is an address, or a domain (with "*" as localpart), the user can send
// email from. ../rfc/8621:3985
type Identity struct {
	ID            string         `json:"id"`
	Name          string         `json:"name"` // For the From header.
	Email         string         `json:"email"`
	ReplyTo       []EmailAddress `json:"replyTo"`
	Bcc           []EmailAddress `json:"bcc"`
	TextSignature string         `json:"textSignature"`
	HTMLSignature string         `json:"htmlSignature"`
	MayDelete     bool           `json:"mayDelete"`
}

// SetError type for Identity/set create. ../rfc/8621:4072
const SetErrorForbiddenFrom = "forbiddenFrom"
