// Package jmap has types for the JSON Meta Application Protocol (JMAP), RFC
// 8620, and its extensions.
//
// The types can be used by both clients and servers. Package jmapserver
// implements the server side for mox.
package jmap

// Capability URIs, used as keys in Session.Capabilities,
// Account.AccountCapabilities and Session.PrimaryAccounts, and in the "using"
// field of requests.
const (
	CapabilityCore = "urn:ietf:params:jmap:core" // ../rfc/8620:511
)

// Session is the JMAP Session resource, returned for an authenticated GET
// request on the session URL. It describes the capabilities of the server, the
// accounts the user has access to, and the URLs for further requests.
//
// ../rfc/8620:489
type Session struct {
	// Keys are capability URIs. Must include CapabilityCore, with a CoreCapabilities
	// value. Other values are capability-specific, and are represented as raw JSON
	// objects by clients.
	Capabilities map[string]any `json:"capabilities"`

	// Accounts the user has access to, keyed by account id.
	Accounts map[string]Account `json:"accounts"`

	// Account id for each capability that is the default for that capability.
	// CapabilityCore should not be present. ../rfc/8620:645
	PrimaryAccounts map[string]string `json:"primaryAccounts"`

	// Username associated with the credentials, can be the empty string.
	Username string `json:"username"`

	// URL for API requests.
	APIURL string `json:"apiUrl"`

	// URI Template (level 1) for downloading blobs, with variables "accountId",
	// "blobId", "type" and "name". ../rfc/8620:679
	DownloadURL string `json:"downloadUrl"`

	// URI Template (level 1) for uploading blobs, with variable "accountId".
	UploadURL string `json:"uploadUrl"`

	// URI Template (level 1) for receiving push events, with variables "types",
	// "closeafter" and "ping". ../rfc/8620:695
	EventSourceURL string `json:"eventSourceUrl"`

	// Opaque value that changes when any other field of the session changes. Also
	// returned in API responses as "sessionState", so clients know when to fetch the
	// session again. ../rfc/8620:702
	State string `json:"state"`
}

// CoreCapabilities is the value for CapabilityCore in Session.Capabilities.
//
// ../rfc/8620:517
type CoreCapabilities struct {
	MaxSizeUpload         int64    `json:"maxSizeUpload"`
	MaxConcurrentUpload   int      `json:"maxConcurrentUpload"`
	MaxSizeRequest        int64    `json:"maxSizeRequest"`
	MaxConcurrentRequests int      `json:"maxConcurrentRequests"`
	MaxCallsInRequest     int      `json:"maxCallsInRequest"`
	MaxObjectsInGet       int      `json:"maxObjectsInGet"`
	MaxObjectsInSet       int      `json:"maxObjectsInSet"`
	CollationAlgorithms   []string `json:"collationAlgorithms"` // From RFC 4790 registry.
}

// Account in a Session.
//
// ../rfc/8620:582
type Account struct {
	// User-friendly name, e.g. an email address.
	Name string `json:"name"`

	// Whether the account belongs to the authenticated user, as opposed to a shared
	// account.
	IsPersonal bool `json:"isPersonal"`

	// Whether the entire account is read-only.
	IsReadOnly bool `json:"isReadOnly"`

	// Capability URIs for methods that can be used with this account, with
	// capability-specific values. ../rfc/8620:604
	AccountCapabilities map[string]any `json:"accountCapabilities"`
}
