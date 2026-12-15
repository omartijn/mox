package jmap

// Capability for JMAP Quotas, RFC 9425. The value is an empty object, both in
// the session and in accountCapabilities. ../rfc/9425:117
const CapabilityQuota = "urn:ietf:params:jmap:quota"

// Quota is a limit on the use of a resource, with its current use. ../rfc/9425:165
type Quota struct {
	ID           string   `json:"id"`
	ResourceType string   `json:"resourceType"` // "count" or "octets".
	Used         int64    `json:"used"`
	HardLimit    int64    `json:"hardLimit"`
	Scope        string   `json:"scope"` // "account", "domain" or "global".
	Name         string   `json:"name"`
	Types        []string `json:"types"` // Data types the quota applies to, e.g. "Email".
}

// QuotaChangesResponse is the response for Quota/changes, with an additional
// field. ../rfc/9425:250
type QuotaChangesResponse struct {
	ChangesResponse

	// If not nil, only these properties of the updated quotas have changed.
	UpdatedProperties []string `json:"updatedProperties"`
}
