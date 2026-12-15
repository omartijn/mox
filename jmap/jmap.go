// Package jmap has types for the JSON Meta Application Protocol (JMAP), RFC
// 8620, and its extensions.
//
// The types can be used by both clients and servers. Package jmapserver
// implements the server side for mox.
package jmap

import (
	"encoding/json"
	"fmt"
)

// Capability URIs, used as keys in Session.Capabilities,
// Account.AccountCapabilities and Session.PrimaryAccounts, and in the "using"
// field of requests.
const (
	CapabilityCore = "urn:ietf:params:jmap:core" // ../rfc/8620:511

	// Only in the session, with a WebPushVAPIDCapabilities value. ../rfc/9749:88
	CapabilityWebPushVAPID = "urn:ietf:params:jmap:webpush-vapid"
)

// WebPushVAPIDCapabilities is the value for CapabilityWebPushVAPID in the
// session. ../rfc/9749:92
type WebPushVAPIDCapabilities struct {
	// Public key of the server for VAPID, RFC 8292. An uncompressed P-256 point,
	// base64url-encoded. Clients pass it to the push service when getting a push
	// URL, the push service only accepts messages for the URL signed with the
	// corresponding private key.
	ApplicationServerKey string `json:"applicationServerKey"`
}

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

// Request is an API request, POSTed to Session.APIURL. ../rfc/8620:882
type Request struct {
	// Capabilities the client wants to use. Methods of capabilities not listed cannot
	// be used. ../rfc/8620:471
	Using []string `json:"using"`

	// Calls to execute, sequentially.
	MethodCalls []Invocation `json:"methodCalls"`

	// Optional initial map of client-specified creation ids to server-assigned ids.
	// If present, the response includes the map, with created ids added.
	// ../rfc/8620:908
	CreatedIDs map[string]string `json:"createdIds,omitzero"`
}

// Response is the response to a Request. ../rfc/8620:975
type Response struct {
	// Responses for the method calls, in order. A method call can result in multiple
	// responses.
	MethodResponses []Invocation `json:"methodResponses"`

	// Only present if present in the request. ../rfc/8620:986
	CreatedIDs map[string]string `json:"createdIds,omitzero"`

	// Session.State, so clients know when to fetch the session again.
	SessionState string `json:"sessionState"`
}

// Invocation is a method call or method response. In JSON, it is represented as an
// array with name, arguments and call id. ../rfc/8620:865
type Invocation struct {
	// Name of method, e.g. "Core/echo". For responses, the method name or "error".
	Name string

	// Arguments, must be a JSON object.
	Arguments json.RawMessage

	// Client-chosen identifier of the method call, also set on the responses of the
	// call.
	CallID string
}

// MarshalJSON marshals the invocation as JSON array.
func (inv Invocation) MarshalJSON() ([]byte, error) {
	args := inv.Arguments
	if args == nil {
		args = json.RawMessage("{}")
	}
	return json.Marshal([]any{inv.Name, args, inv.CallID})
}

// UnmarshalJSON parses an invocation from a JSON array with a name, arguments
// object and call id.
func (inv *Invocation) UnmarshalJSON(buf []byte) error {
	var l []json.RawMessage
	if err := json.Unmarshal(buf, &l); err != nil {
		return fmt.Errorf("parsing invocation: %w", err)
	}
	if len(l) != 3 {
		return fmt.Errorf("invocation must have 3 elements, got %d", len(l))
	}
	var name, callID string
	if err := json.Unmarshal(l[0], &name); err != nil || l[0][0] != '"' {
		return fmt.Errorf("invocation name must be a string")
	}
	if err := json.Unmarshal(l[2], &callID); err != nil || l[2][0] != '"' {
		return fmt.Errorf("invocation call id must be a string")
	}
	if l[1][0] != '{' {
		return fmt.Errorf("invocation arguments must be an object")
	}
	*inv = Invocation{name, l[1], callID}
	return nil
}

// Problem types for request-level errors. ../rfc/8620:1079
const (
	ProblemUnknownCapability = "urn:ietf:params:jmap:error:unknownCapability"
	ProblemNotJSON           = "urn:ietf:params:jmap:error:notJSON"
	ProblemNotRequest        = "urn:ietf:params:jmap:error:notRequest"
	ProblemLimit             = "urn:ietf:params:jmap:error:limit"
)

// ProblemDetails is the body of an HTTP response for a request-level error, with
// content-type application/problem+json. ../rfc/8620:1081 ../rfc/7807:160
type ProblemDetails struct {
	Type   string `json:"type"` // One of the Problem* constants.
	Status int    `json:"status"`
	Detail string `json:"detail,omitempty"`
	Limit  string `json:"limit,omitempty"` // For ProblemLimit, the name of the limit, e.g. "maxSizeRequest".
}

// Error implements the error interface.
func (p ProblemDetails) Error() string {
	return fmt.Sprintf("%s (status %d): %s", p.Type, p.Status, p.Detail)
}

// Method-level error types. ../rfc/8620:1137
const (
	ErrorServerUnavailable           = "serverUnavailable"
	ErrorServerFail                  = "serverFail"
	ErrorServerPartialFail           = "serverPartialFail"
	ErrorUnknownMethod               = "unknownMethod"
	ErrorInvalidArguments            = "invalidArguments"
	ErrorInvalidResultReference      = "invalidResultReference"
	ErrorForbidden                   = "forbidden"
	ErrorAccountNotFound             = "accountNotFound"
	ErrorAccountNotSupportedByMethod = "accountNotSupportedByMethod"
	ErrorAccountReadOnly             = "accountReadOnly"

	// For /get. ../rfc/8620:1663
	ErrorRequestTooLarge = "requestTooLarge"

	// For /changes. ../rfc/8620:1826
	ErrorCannotCalculateChanges = "cannotCalculateChanges"
	ErrorTooManyChanges         = "tooManyChanges" // ../rfc/8620:2739

	// For /set. ../rfc/8620:2173
	ErrorStateMismatch = "stateMismatch"

	// For /query. ../rfc/8620:2619
	ErrorAnchorNotFound    = "anchorNotFound"
	ErrorUnsupportedSort   = "unsupportedSort"
	ErrorUnsupportedFilter = "unsupportedFilter"
)

// MethodError is the arguments of an "error" method response.
type MethodError struct {
	Type        string `json:"type"` // One of the Error* constants, or a method-specific error.
	Description string `json:"description,omitempty"`
}

// Error implements the error interface.
func (e MethodError) Error() string {
	if e.Description == "" {
		return e.Type
	}
	return e.Type + ": " + e.Description
}

// ResultReference refers to (part of) a response of an earlier method call in
// the same request. Used as value of an argument whose name is prefixed with "#".
// ../rfc/8620:1220
type ResultReference struct {
	ResultOf string `json:"resultOf"` // Call id of earlier method call.
	Name     string `json:"name"`     // Name of the response of that method call.
	Path     string `json:"path"`     // JSON Pointer, RFC 6901, with "*" for mapping over arrays.
}

// GetRequest is the request for a standard /get method, e.g. Mailbox/get.
// ../rfc/8620:1587
type GetRequest struct {
	AccountID  string   `json:"accountId"`
	IDs        []string `json:"ids"`        // If nil, all records are requested.
	Properties []string `json:"properties"` // If nil, all properties are requested. Property "id" is always returned.
}

// GetResponse is the response for a standard /get method. T is the type of the
// record, or a map with only the requested properties.
type GetResponse[T any] struct {
	AccountID string   `json:"accountId"`
	State     string   `json:"state"` // For all data of the type in the account.
	List      []T      `json:"list"`
	NotFound  []string `json:"notFound"`
}

// ChangesRequest is the request for a standard /changes method, e.g.
// Mailbox/changes. ../rfc/8620:1667
type ChangesRequest struct {
	AccountID  string `json:"accountId"`
	SinceState string `json:"sinceState"`
	MaxChanges *int64 `json:"maxChanges"` // If set, must be > 0.
}

// ChangesResponse is the response for a standard /changes method.
type ChangesResponse struct {
	AccountID      string   `json:"accountId"`
	OldState       string   `json:"oldState"`
	NewState       string   `json:"newState"`
	HasMoreChanges bool     `json:"hasMoreChanges"` // If true, call again with NewState as SinceState.
	Created        []string `json:"created"`
	Updated        []string `json:"updated"`
	Destroyed      []string `json:"destroyed"`
}

// StateChange is pushed to clients when the state of data types changes, through
// an event source or a push subscription. ../rfc/8620:3491
type StateChange struct {
	Type string `json:"@type"` // Always "StateChange".

	// Account id to type name (e.g. "Email") to new state, for types whose state
	// changed.
	Changed map[string]map[string]string `json:"changed"`
}

// EventSourcePing is the data for "ping" events on an event source. ../rfc/8620:4017
type EventSourcePing struct {
	Interval int64 `json:"interval"` // In seconds.
}

// Comparator is a sort criterium for a /query request. ../rfc/8620:2405
type Comparator struct {
	Property    string `json:"property"`
	IsAscending *bool  `json:"isAscending,omitempty"` // Default true.
	Collation   string `json:"collation,omitempty"`
	Keyword     string `json:"keyword,omitempty"` // For sorting on keywords in Email/query.
}

// QueryRequest is the request for a /query method. The filter is type-specific.
// ../rfc/8620:2339
type QueryRequest struct {
	AccountID      string          `json:"accountId"`
	Filter         json.RawMessage `json:"filter"`
	Sort           []Comparator    `json:"sort"`
	Position       int64           `json:"position"`
	Anchor         *string         `json:"anchor"`
	AnchorOffset   int64           `json:"anchorOffset"`
	Limit          *int64          `json:"limit"`
	CalculateTotal bool            `json:"calculateTotal"`
}

// QueryResponse is the response for a /query method. ../rfc/8620:2541
type QueryResponse struct {
	AccountID           string   `json:"accountId"`
	QueryState          string   `json:"queryState"`
	CanCalculateChanges bool     `json:"canCalculateChanges"`
	Position            int64    `json:"position"`
	IDs                 []string `json:"ids"`
	Total               *int64   `json:"total,omitempty"`
	Limit               *int64   `json:"limit,omitempty"`
}

// QueryChangesRequest is the request for a /queryChanges method. The filter is
// type-specific. ../rfc/8620:2626
type QueryChangesRequest struct {
	AccountID       string          `json:"accountId"`
	Filter          json.RawMessage `json:"filter"`
	Sort            []Comparator    `json:"sort"`
	SinceQueryState string          `json:"sinceQueryState"`
	MaxChanges      *int64          `json:"maxChanges"`
	UpToID          *string         `json:"upToId"`
	CalculateTotal  bool            `json:"calculateTotal"`
}

// QueryChangesResponse is the response for a /queryChanges method.
// ../rfc/8620:2657
type QueryChangesResponse struct {
	AccountID     string      `json:"accountId"`
	OldQueryState string      `json:"oldQueryState"`
	NewQueryState string      `json:"newQueryState"`
	Total         *int64      `json:"total,omitempty"`
	Removed       []string    `json:"removed"`
	Added         []AddedItem `json:"added"` // Sorted by index.
}

// AddedItem is an id added to query results, at an index. ../rfc/8620:2706
type AddedItem struct {
	ID    string `json:"id"`
	Index int64  `json:"index"`
}

// SetRequest is the request for a /set method. Objects to create and patches
// are type-specific. ../rfc/8620:1864
type SetRequest struct {
	AccountID string                                `json:"accountId"`
	IfInState *string                               `json:"ifInState"`
	Create    map[string]json.RawMessage            `json:"create"`
	Update    map[string]map[string]json.RawMessage `json:"update"`
	Destroy   []string                              `json:"destroy"`
}

// SetResponse is the response for a /set method. Nil maps and slices are sent as
// null, as required. ../rfc/8620:2009
type SetResponse struct {
	AccountID    string              `json:"accountId"`
	OldState     *string             `json:"oldState"`
	NewState     string              `json:"newState"`
	Created      map[string]any      `json:"created"`
	Updated      map[string]any      `json:"updated"`
	Destroyed    []string            `json:"destroyed"`
	NotCreated   map[string]SetError `json:"notCreated"`
	NotUpdated   map[string]SetError `json:"notUpdated"`
	NotDestroyed map[string]SetError `json:"notDestroyed"`
}

// SetError is an error for a single create, update or destroy in a /set
// method. ../rfc/8620:2084
type SetError struct {
	Type        string   `json:"type"` // One of the SetError* constants.
	Description string   `json:"description,omitempty"`
	Properties  []string `json:"properties,omitempty"` // For SetErrorInvalidProperties.
	NotFound    []string `json:"notFound,omitempty"`   // For SetErrorBlobNotFound.

	// For EmailSubmission/set errors. ../rfc/8621:4582 ../rfc/8621:4619
	MaxSize           *int64   `json:"maxSize,omitempty"`           // For SetErrorTooLarge.
	InvalidRecipients []string `json:"invalidRecipients,omitempty"` // For SetErrorInvalidRecipients.
}

// SetError types. ../rfc/8620:2096
const (
	SetErrorForbidden         = "forbidden"
	SetErrorOverQuota         = "overQuota"
	SetErrorTooLarge          = "tooLarge"
	SetErrorRateLimit         = "rateLimit"
	SetErrorNotFound          = "notFound"
	SetErrorInvalidPatch      = "invalidPatch"
	SetErrorWillDestroy       = "willDestroy"
	SetErrorInvalidProperties = "invalidProperties"
	SetErrorSingleton         = "singleton"

	// For Email/set. ../rfc/8621:2932
	SetErrorBlobNotFound     = "blobNotFound"
	SetErrorTooManyKeywords  = "tooManyKeywords"
	SetErrorTooManyMailboxes = "tooManyMailboxes"

	// For Mailbox/set destroy. ../rfc/8621:860
	SetErrorMailboxHasChild = "mailboxHasChild"
	SetErrorMailboxHasEmail = "mailboxHasEmail"
)
