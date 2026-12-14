package jmapserver

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/mjl-/mox/dns"
	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/smtp"
	"github.com/mjl-/mox/store"
)

// Identities are not stored, but derived from the account configuration: each
// address of the account is an identity, a catchall address ("@domain") is an
// identity with localpart "*", and so are aliases that allow sending with the
// alias address in the From header. Identities can't be created, changed or
// destroyed through JMAP.

const prefixIdentity = "i"

var identityProperties = []string{"id", "name", "email", "replyTo", "bcc", "textSignature", "htmlSignature", "mayDelete"}

// identityID returns the id for an identity with the email address. The id stays
// the same as long as the address is configured for the account.
func identityID(email string) string {
	h := sha256.Sum256([]byte(email))
	return prefixIdentity + hex.EncodeToString(h[:8])
}

// identities returns the identities for the account, with the login address
// first, the others sorted by email address.
func identities(acc *store.Account, loginAddress string) ([]jmap.Identity, error) {
	accConf, _ := acc.Conf()

	var l []jmap.Identity
	seen := map[string]bool{}
	add := func(name, email string) {
		if !seen[email] {
			seen[email] = true
			l = append(l, jmap.Identity{
				ID:    identityID(email),
				Name:  name,
				Email: email,
			})
		}
	}

	for a, dest := range accConf.Destinations {
		name := dest.FullName
		if name == "" {
			name = accConf.FullName
		}
		if domain, ok := strings.CutPrefix(a, "@"); ok {
			d, err := dns.ParseDomain(domain)
			if err != nil {
				return nil, fmt.Errorf("parsing catchall domain: %v", err)
			}
			// ../rfc/8621:4000
			add(name, "*@"+d.Name())
			continue
		}
		addr, err := smtp.ParseAddress(a)
		if err != nil {
			return nil, fmt.Errorf("parsing destination address: %v", err)
		}
		add(name, addr.String())
	}
	for _, a := range accConf.Aliases {
		if a.Alias.AllowMsgFrom {
			addr := smtp.NewAddress(smtp.Localpart(a.Alias.LocalpartStr), a.Alias.Domain)
			add(accConf.FullName, addr.String())
		}
	}

	var login string
	if addr, err := smtp.ParseAddress(loginAddress); err == nil {
		login = addr.String()
	}
	slices.SortFunc(l, func(a, b jmap.Identity) int {
		if (a.Email == login) != (b.Email == login) {
			if a.Email == login {
				return -1
			}
			return 1
		}
		return strings.Compare(a.Email, b.Email)
	})
	return l, nil
}

// identityState returns the state for identities, a hash of all identities. It
// changes when the configuration of the account changes the identities.
func identityState(l []jmap.Identity) string {
	buf, err := json.Marshal(l)
	if err != nil {
		panic(fmt.Errorf("marshal identities: %v", err))
	}
	h := sha256.Sum256(buf)
	return base64.RawURLEncoding.EncodeToString(h[:12])
}

func (ar *apiRequest) xidentities() []jmap.Identity {
	l, err := identities(ar.acc, ar.loginAddress)
	if err != nil {
		panic(err)
	}
	return l
}

// ../rfc/8621:4055
func methodIdentityGet(ar *apiRequest, args json.RawMessage) any {
	var req jmap.GetRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	properties := xcheckProperties(req.Properties, identityProperties)

	all := ar.xidentities()
	resp := jmap.GetResponse[map[string]json.RawMessage]{
		AccountID: ar.accountID,
		State:     identityState(all),
		List:      []map[string]json.RawMessage{},
		NotFound:  []string{},
	}
	if req.IDs == nil {
		for _, ident := range all {
			resp.List = append(resp.List, filterProperties(ident, properties))
		}
		return resp
	}
	for _, id := range xgetIDs(req.IDs) {
		i := slices.IndexFunc(all, func(ident jmap.Identity) bool { return ident.ID == id })
		if i < 0 {
			resp.NotFound = append(resp.NotFound, id)
		} else {
			resp.List = append(resp.List, filterProperties(all[i], properties))
		}
	}
	return resp
}

// We don't keep a history of identities, so we can only tell whether something
// changed. ../rfc/8621:4060
func methodIdentityChanges(ar *apiRequest, args json.RawMessage) any {
	var req jmap.ChangesRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)
	if req.MaxChanges != nil && *req.MaxChanges <= 0 {
		xmethodErrorf(jmap.ErrorInvalidArguments, "maxChanges must be positive")
	}
	state := identityState(ar.xidentities())
	if req.SinceState != state {
		xmethodErrorf(jmap.ErrorCannotCalculateChanges, "identities have changed, fetch them again")
	}
	return jmap.ChangesResponse{
		AccountID: ar.accountID,
		OldState:  state,
		NewState:  state,
		Created:   []string{},
		Updated:   []string{},
		Destroyed: []string{},
	}
}

// Identities are managed through the account configuration, so we can't make
// changes. ../rfc/8621:4065
func methodIdentitySet(ar *apiRequest, args json.RawMessage) any {
	var req jmap.SetRequest
	xparseArgs(args, &req)
	ar.xcheckAccount(req.AccountID)

	state := identityState(ar.xidentities())
	if req.IfInState != nil && *req.IfInState != state {
		xmethodErrorf(jmap.ErrorStateMismatch, "state mismatch")
	}
	xcheckSetSize(req.Create, req.Update, req.Destroy)

	resp := jmap.SetResponse{
		AccountID: ar.accountID,
		OldState:  &state,
		NewState:  state,
	}
	setErr := func(m *map[string]jmap.SetError, id string) {
		if *m == nil {
			*m = map[string]jmap.SetError{}
		}
		(*m)[id] = jmap.SetError{Type: jmap.SetErrorForbidden, Description: "identities are managed by the server administrator"}
	}
	for cid := range req.Create {
		setErr(&resp.NotCreated, cid)
	}
	for id := range req.Update {
		setErr(&resp.NotUpdated, id)
	}
	for _, id := range req.Destroy {
		setErr(&resp.NotDestroyed, id)
	}
	return resp
}
