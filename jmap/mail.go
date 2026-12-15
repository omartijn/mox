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

// EmailSubmission is the submission of an email for delivery. ../rfc/8621:4131
type EmailSubmission struct {
	ID             string                    `json:"id"`
	IdentityID     string                    `json:"identityId"`
	EmailID        string                    `json:"emailId"`
	ThreadID       string                    `json:"threadId"`
	Envelope       *Envelope                 `json:"envelope"`
	SendAt         string                    `json:"sendAt"`
	UndoStatus     string                    `json:"undoStatus"` // "pending", "final" or "canceled".
	DeliveryStatus map[string]DeliveryStatus `json:"deliveryStatus"`
	DSNBlobIDs     []string                  `json:"dsnBlobIds"`
	MDNBlobIDs     []string                  `json:"mdnBlobIds"`
}

// Envelope is the SMTP envelope for an email submission. ../rfc/8621:4162
type Envelope struct {
	MailFrom Address   `json:"mailFrom"`
	RcptTo   []Address `json:"rcptTo"`
}

// Address is an SMTP address with parameters, for MAIL FROM or RCPT TO.
// ../rfc/8621:4185
type Address struct {
	Email      string             `json:"email"`
	Parameters map[string]*string `json:"parameters"`
}

// DeliveryStatus is the delivery status of an email submission for a recipient.
// ../rfc/8621:4285
type DeliveryStatus struct {
	SMTPReply string `json:"smtpReply"`
	Delivered string `json:"delivered"` // "queued", "yes", "no" or "unknown".
	Displayed string `json:"displayed"` // "unknown" or "yes".
}

// SetError types for EmailSubmission/set. ../rfc/8621:4601
const (
	SetErrorInvalidEmail      = "invalidEmail"
	SetErrorTooManyRecipients = "tooManyRecipients"
	SetErrorNoRecipients      = "noRecipients"
	SetErrorInvalidRecipients = "invalidRecipients"
	SetErrorForbiddenMailFrom = "forbiddenMailFrom"
	SetErrorForbiddenToSend   = "forbiddenToSend"
	SetErrorCannotUnsend      = "cannotUnsend"
)

// SearchSnippet has the parts of an email that match the text of a filter, with
// HTML-escaped text and matches wrapped in <mark></mark>. ../rfc/8621:3786
type SearchSnippet struct {
	EmailID string  `json:"emailId"`
	Subject *string `json:"subject"` // Nil if the subject doesn't match.
	Preview *string `json:"preview"` // Section of the body with a match, nil if no match. At most 255 bytes.
}

// SearchSnippetGetResponse is the response for SearchSnippet/get. ../rfc/8621:3849
type SearchSnippetGetResponse struct {
	AccountID string          `json:"accountId"`
	List      []SearchSnippet `json:"list"`
	NotFound  []string        `json:"notFound"` // Nil if all were found.
}
