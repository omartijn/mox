package jmapserver

import (
	"testing"

	"github.com/mjl-/mox/jmap"
)

func TestIdentity(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)
	acc := `"accountId": "` + accountID("mjl") + `", `

	var gr jmap.GetResponse[jmap.Identity]
	tcall1(t, s, "Identity/get", `{`+acc+`"ids": null}`, &gr)
	ident := func(name, email string) jmap.Identity {
		return jmap.Identity{ID: identityID(email), Name: name, Email: email}
	}
	exp := []jmap.Identity{
		ident("Mox User", "mjl@mox.example"), // Login address first.
		ident("Mox User", "*@mox2.example"),
		ident("Mox User", "list@mox.example"),
		ident("Møx User", "møx@mox.example"),
	}
	tcompare(t, gr.List, exp)
	tcompare(t, gr.NotFound, []string{})
	state := gr.State

	tcall1(t, s, "Identity/get", `{`+acc+`"ids": ["`+exp[3].ID+`", "i0"], "properties": ["email"]}`, &gr)
	tcompare(t, gr.List, []jmap.Identity{{ID: exp[3].ID, Email: "møx@mox.example"}})
	tcompare(t, gr.NotFound, []string{"i0"})

	var cr jmap.ChangesResponse
	tcall1(t, s, "Identity/changes", `{`+acc+`"sinceState": "`+state+`"}`, &cr)
	tcompare(t, cr, jmap.ChangesResponse{AccountID: accountID("mjl"), OldState: state, NewState: state, Created: []string{}, Updated: []string{}, Destroyed: []string{}})
	tcallErr(t, s, "Identity/changes", `{`+acc+`"sinceState": "other"}`, jmap.ErrorCannotCalculateChanges)

	var sr jmap.SetResponse
	tcall1(t, s, "Identity/set", `{`+acc+`"create": {"c": {"email": "mjl@mox.example"}}, "destroy": ["`+exp[0].ID+`"]}`, &sr)
	tcompare(t, sr.NotCreated["c"].Type, jmap.SetErrorForbidden)
	tcompare(t, sr.NotDestroyed[exp[0].ID].Type, jmap.SetErrorForbidden)
}
