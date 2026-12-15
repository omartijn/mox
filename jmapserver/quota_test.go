package jmapserver

import (
	"encoding/json"
	"fmt"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/mox-"
	"github.com/mjl-/mox/store"
)

func TestQuota(t *testing.T) {
	defer testSetup(t)()

	origCoalesce := eventSourceCoalesce
	eventSourceCoalesce = 10 * time.Millisecond
	origQuota := mox.Conf.Static.QuotaMessageSize
	defer func() {
		eventSourceCoalesce = origCoalesce
		mox.Conf.Static.QuotaMessageSize = origQuota
	}()

	s := NewServer(100*1024, "/jmap/", false).(server)
	hs := httptest.NewServer(s)
	defer hs.Close()
	accID := accountID("mjl")

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	var getResp jmap.GetResponse[jmap.Quota]
	get := func(ids string) jmap.GetResponse[jmap.Quota] {
		t.Helper()
		tcall1(t, s, "Quota/get", `{"accountId": "`+accID+`", "ids": `+ids+`}`, &getResp)
		return getResp
	}
	var chResp jmap.QuotaChangesResponse
	changes := func(since string) jmap.QuotaChangesResponse {
		t.Helper()
		tcall1(t, s, "Quota/changes", `{"accountId": "`+accID+`", "sinceState": "`+since+`"}`, &chResp)
		return chResp
	}

	// Without a configured limit, there is no quota.
	get(`null`)
	tcompare(t, getResp.List, []jmap.Quota{})
	state0 := getResp.State
	tcompare(t, state0, "0-0")
	get(`["messagesize"]`)
	tcompare(t, getResp.NotFound, []string{"messagesize"})

	mox.Conf.Static.QuotaMessageSize = 1000000
	get(`null`)
	tcompare(t, getResp.List, []jmap.Quota{{ID: "messagesize", ResourceType: "octets", Used: 0, HardLimit: 1000000, Scope: "account", Name: "mjl", Types: []string{"Email"}}})
	state1 := getResp.State
	changes(state0)
	tcompare(t, chResp.Created, []string{"messagesize"})
	tcompare(t, chResp.NewState, state1)

	// Event source for quota changes.
	es := newTestEventSource(t, hs.URL, "types=Quota&closeafter=no&ping=0", "")
	defer es.close()
	es.expectNone()

	m := tdeliver(t, acc, "Inbox", store.Flags{})
	state2 := fmt.Sprintf("%d-1000000", m.Size)
	es.expectState(map[string]string{"Quota": state2})
	get(`["messagesize"]`)
	tcompare(t, getResp.List[0].Used, m.Size)
	tcompare(t, getResp.State, state2)
	changes(state1)
	tcompare(t, chResp.Updated, []string{"messagesize"})
	tcompare(t, chResp.UpdatedProperties, []string{"used"})
	changes(state2)
	tcompare(t, chResp.Updated, []string{})
	tcompare(t, chResp.Created, []string{})

	// Limit changes are not only "used".
	mox.Conf.Static.QuotaMessageSize = 2000000
	changes(state2)
	tcompare(t, chResp.Updated, []string{"messagesize"})
	tcompare(t, chResp.UpdatedProperties == nil, true)

	// Removed quota.
	mox.Conf.Static.QuotaMessageSize = 0
	changes(state2)
	tcompare(t, chResp.Destroyed, []string{"messagesize"})
	mox.Conf.Static.QuotaMessageSize = 1000000

	tcallErr(t, s, "Quota/changes", `{"accountId": "`+accID+`", "sinceState": "5"}`, jmap.ErrorCannotCalculateChanges)
	tcallErr(t, s, "Quota/changes", `{"accountId": "`+accID+`", "sinceState": "01-0"}`, jmap.ErrorCannotCalculateChanges)

	// Quotas are only returned for types the client knows, Email needs the mail
	// capability. ../rfc/9425:203
	l := tcallUsing(t, s, `"using": ["urn:ietf:params:jmap:core", "urn:ietf:params:jmap:quota"]`, `[["Quota/get", {"accountId": "`+accID+`", "ids": null}, "c0"]]`)
	tcompare(t, l[0].Name, "Quota/get")
	var noMail jmap.GetResponse[jmap.Quota]
	err = json.Unmarshal(l[0].Arguments, &noMail)
	tcheckf(t, err, "parse response")
	tcompare(t, noMail.List, []jmap.Quota{})

	// Quota/query.
	var qResp jmap.QueryResponse
	query := func(args string, exp ...string) {
		t.Helper()
		tcall1(t, s, "Quota/query", `{"accountId": "`+accID+`"`+args+`}`, &qResp)
		if exp == nil {
			exp = []string{}
		}
		tcompare(t, qResp.IDs, exp)
	}
	query(``, "messagesize")
	query(`, "filter": {"type": "Email", "scope": "account", "resourceType": "octets", "name": "mj"}, "sort": [{"property": "used"}, {"property": "name"}]`, "messagesize")
	query(`, "filter": {"type": "Calendar"}`)
	query(`, "filter": {"resourceType": "count"}`)
	query(`, "position": 1`)
	query(`, "anchor": "messagesize", "calculateTotal": true`, "messagesize")
	tcompare(t, *qResp.Total, int64(1))
	query(`, "limit": 0`)
	tcallErr(t, s, "Quota/query", `{"accountId": "`+accID+`", "anchor": "bogus"}`, jmap.ErrorAnchorNotFound)
	tcallErr(t, s, "Quota/query", `{"accountId": "`+accID+`", "sort": [{"property": "hardLimit"}]}`, jmap.ErrorUnsupportedSort)
	tcallErr(t, s, "Quota/query", `{"accountId": "`+accID+`", "filter": {"operator": "AND", "conditions": []}}`, jmap.ErrorUnsupportedFilter)
	tcallErr(t, s, "Quota/queryChanges", `{"accountId": "`+accID+`", "sinceQueryState": "`+state2+`"}`, jmap.ErrorCannotCalculateChanges)
}
