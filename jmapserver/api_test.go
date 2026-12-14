package jmapserver

import (
	"bytes"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

func TestAPI(t *testing.T) {
	defer testSetup(t)()

	s := NewServer(100*1024, "/jmap/", false).(server)

	request := func(method, contentType string, body []byte) *http.Response {
		t.Helper()
		r := httptest.NewRequest(method, "/api/", bytes.NewReader(body))
		r.Host = "mox.example"
		r.SetBasicAuth("mjl@mox.example", password)
		if contentType != "" {
			r.Header.Set("Content-Type", contentType)
		}
		w := httptest.NewRecorder()
		s.ServeHTTP(w, r)
		return w.Result()
	}

	// Request-level error, with problem details.
	testProblem := func(contentType string, body []byte, expType, expLimit string) {
		t.Helper()
		resp := request("POST", contentType, body)
		tcompare(t, resp.StatusCode, http.StatusBadRequest)
		tcompare(t, resp.Header.Get("Content-Type"), "application/problem+json")
		var p jmap.ProblemDetails
		err := json.NewDecoder(resp.Body).Decode(&p)
		tcheckf(t, err, "decode problem details")
		tcompare(t, p.Type, expType)
		tcompare(t, p.Status, http.StatusBadRequest)
		tcompare(t, p.Limit, expLimit)
	}

	call := func(req string) jmap.Response {
		t.Helper()
		resp := request("POST", "application/json", []byte(req))
		tcompare(t, resp.StatusCode, http.StatusOK)
		tcompare(t, resp.Header.Get("Content-Type"), "application/json; charset=utf-8")
		var r jmap.Response
		err := json.NewDecoder(resp.Body).Decode(&r)
		tcheckf(t, err, "decode response")
		return r
	}

	// Compares responses, with arguments compared as JSON values, not as bytes.
	compareResponses := func(got []jmap.Invocation, exp ...jmap.Invocation) {
		t.Helper()
		if len(got) != len(exp) {
			t.Fatalf("got %d responses, expected %d: %v", len(got), len(exp), got)
		}
		for i := range got {
			var gotArgs, expArgs any
			err := json.Unmarshal(got[i].Arguments, &gotArgs)
			tcheckf(t, err, "parse got arguments")
			err = json.Unmarshal(exp[i].Arguments, &expArgs)
			tcheckf(t, err, "parse expected arguments")
			tcompare(t, got[i].Name, exp[i].Name)
			tcompare(t, gotArgs, expArgs)
			tcompare(t, got[i].CallID, exp[i].CallID)
		}
	}
	inv := func(name, args, callID string) jmap.Invocation {
		return jmap.Invocation{Name: name, Arguments: json.RawMessage(args), CallID: callID}
	}
	errorInv := func(typ, callID string) jmap.Invocation {
		t.Helper()
		return inv("error", `{"type":"`+typ+`"}`, callID)
	}
	// Error responses have a description we don't want to compare.
	stripDescriptions := func(l []jmap.Invocation) []jmap.Invocation {
		t.Helper()
		for i, x := range l {
			if x.Name != "error" {
				continue
			}
			var e jmap.MethodError
			err := json.Unmarshal(x.Arguments, &e)
			tcheckf(t, err, "parse error")
			if e.Description == "" {
				t.Fatalf("missing description in error response %s", x.Arguments)
			}
			l[i] = errorInv(e.Type, x.CallID)
		}
		return l
	}

	// Only POST.
	resp := request("GET", "", nil)
	tcompare(t, resp.StatusCode, http.StatusMethodNotAllowed)

	const core = `"using":["urn:ietf:params:jmap:core"]`

	// Request-level errors.
	testProblem("text/plain", []byte(`{`+core+`, "methodCalls": []}`), jmap.ProblemNotJSON, "")
	testProblem("", []byte(`{`+core+`, "methodCalls": []}`), jmap.ProblemNotJSON, "")
	testProblem("application/json", []byte(`{`), jmap.ProblemNotJSON, "")
	testProblem("application/json", []byte("{\"using\":[\"\xff\"], \"methodCalls\": []}"), jmap.ProblemNotJSON, "")
	testProblem("application/json", []byte(`[]`), jmap.ProblemNotRequest, "")
	testProblem("application/json", []byte(`{"methodCalls": []}`), jmap.ProblemNotRequest, "")
	testProblem("application/json", []byte(`{`+core+`}`), jmap.ProblemNotRequest, "")
	testProblem("application/json", []byte(`{`+core+`, "methodCalls": null}`), jmap.ProblemNotRequest, "")
	testProblem("application/json", []byte(`{`+core+`, "methodCalls": [["Core/echo", {}]]}`), jmap.ProblemNotRequest, "")
	testProblem("application/json", []byte(`{`+core+`, "methodCalls": [["Core/echo", [], "c0"]]}`), jmap.ProblemNotRequest, "")
	testProblem("application/json", []byte(`{`+core+`, "methodCalls": [["Core/echo", null, "c0"]]}`), jmap.ProblemNotRequest, "")
	testProblem("application/json", []byte(`{`+core+`, "methodCalls": [[1, {}, "c0"]]}`), jmap.ProblemNotRequest, "")
	testProblem("application/json", []byte(`{`+core+`, "methodCalls": [["Core/echo", {}, null]]}`), jmap.ProblemNotRequest, "")
	testProblem("application/json", []byte(`{"using":["urn:ietf:params:jmap:core", "https://bogus.example"], "methodCalls": []}`), jmap.ProblemUnknownCapability, "")

	manyCalls := strings.Repeat(`["Core/echo", {}, "c0"],`, maxCallsInRequest)
	testProblem("application/json", []byte(`{`+core+`, "methodCalls": [`+manyCalls+`["Core/echo", {}, "c0"]]}`), jmap.ProblemLimit, "maxCallsInRequest")
	large := `{` + core + `, "methodCalls": [], "padding": "` + strings.Repeat("x", maxSizeRequest) + `"}`
	testProblem("application/json", []byte(large), jmap.ProblemLimit, "maxSizeRequest")

	for range maxConcurrentRequests {
		if !apiLimiter.acquire("mjl") {
			t.Fatalf("acquire failed")
		}
	}
	testProblem("application/json", []byte(`{`+core+`, "methodCalls": []}`), jmap.ProblemLimit, "maxConcurrentRequests")
	for range maxConcurrentRequests {
		apiLimiter.release("mjl")
	}
	tcompare(t, len(apiLimiter.count), 0)

	// Maximum number of calls is fine, and unknown fields in request are ignored.
	r := call(`{` + core + `, "methodCalls": [` + strings.TrimSuffix(manyCalls, ",") + `], "unknown": true}`)
	tcompare(t, len(r.MethodResponses), maxCallsInRequest)

	// Session state is the same as the session resource.
	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	sessionReq := httptest.NewRequest("GET", "/", nil)
	sessionReq.Host = "mox.example"
	session, err := s.session(sessionReq, acc, "mjl@mox.example")
	tcheckf(t, err, "session")
	err = acc.Close()
	tcheckf(t, err, "close account")

	// Echo, with createdIds absent in response if absent in request.
	r = call(`{` + core + `, "methodCalls": [["Core/echo", {"hello": true, "high": 5, "nested": {"a": [1, "b", null]}}, "b3ff"]]}`)
	compareResponses(r.MethodResponses, inv("Core/echo", `{"hello": true, "high": 5, "nested": {"a": [1, "b", null]}}`, "b3ff"))
	tcompare(t, r.SessionState, session.State)
	if r.CreatedIDs != nil {
		t.Fatalf("got createdIds in response, not in request")
	}

	// createdIds in response if in request, also when empty.
	resp = request("POST", "application/json", []byte(`{`+core+`, "methodCalls": [], "createdIds": {}}`))
	var raw map[string]json.RawMessage
	err = json.NewDecoder(resp.Body).Decode(&raw)
	tcheckf(t, err, "decode")
	tcompare(t, string(raw["createdIds"]), "{}")
	r = call(`{` + core + `, "methodCalls": [], "createdIds": {"k1": "a1"}}`)
	tcompare(t, r.CreatedIDs, map[string]string{"k1": "a1"})

	// Unknown method, and method of capability not in using. Later calls are still
	// processed.
	r = call(`{"using": [], "methodCalls": [["Bogus/get", {}, "c0"], ["Core/echo", {}, "c1"]]}`)
	compareResponses(stripDescriptions(r.MethodResponses), errorInv(jmap.ErrorUnknownMethod, "c0"), errorInv(jmap.ErrorUnknownMethod, "c1"))

	// Result references.
	const echoArgs = `{"list": [{"a": [1, 2], "b": "x"}, {"a": [3], "b": "y"}, {"a": 4, "b": "z"}], "o": {"a/b": 1, "m~n": 2, "": 3}}`
	testRef := func(path string, expValue string) {
		t.Helper()
		rr := call(`{` + core + `, "methodCalls": [
			["Core/echo", ` + echoArgs + `, "c0"],
			["Core/echo", {"other": 1, "#v": {"resultOf": "c0", "name": "Core/echo", "path": "` + path + `"}}, "c1"]
		]}`)
		compareResponses(rr.MethodResponses, inv("Core/echo", echoArgs, "c0"), inv("Core/echo", `{"other": 1, "v": `+expValue+`}`, "c1"))
	}
	testRef("", echoArgs)
	testRef("/list/*/a", `[1, 2, 3, 4]`)
	testRef("/list/*/b", `["x", "y", "z"]`)
	testRef("/list/1/b", `"y"`)
	testRef("/list/0/a/1", `2`)
	testRef("/o/a~1b", `1`)
	testRef("/o/m~0n", `2`)
	testRef("/o/", `3`)

	testRefError := func(ref string, expType string) {
		t.Helper()
		rr := call(`{` + core + `, "methodCalls": [
			["Core/echo", ` + echoArgs + `, "c0"],
			["Bogus/method", {}, "c1"],
			["Core/echo", ` + ref + `, "c2"]
		]}`)
		compareResponses(stripDescriptions(rr.MethodResponses), inv("Core/echo", echoArgs, "c0"), errorInv(jmap.ErrorUnknownMethod, "c1"), errorInv(expType, "c2"))
	}
	testRefError(`{"#v": {"resultOf": "c9", "name": "Core/echo", "path": ""}}`, jmap.ErrorInvalidResultReference)
	testRefError(`{"#v": {"resultOf": "c2", "name": "Core/echo", "path": ""}}`, jmap.ErrorInvalidResultReference) // Self.
	testRefError(`{"#v": {"resultOf": "c0", "name": "Other/echo", "path": ""}}`, jmap.ErrorInvalidResultReference)
	testRefError(`{"#v": {"resultOf": "c1", "name": "Bogus/method", "path": ""}}`, jmap.ErrorInvalidResultReference)
	testRefError(`{"#v": {"resultOf": "c0", "name": "Core/echo", "path": "/bogus"}}`, jmap.ErrorInvalidResultReference)
	testRefError(`{"#v": {"resultOf": "c0", "name": "Core/echo", "path": "list"}}`, jmap.ErrorInvalidResultReference)
	testRefError(`{"#v": {"resultOf": "c0", "name": "Core/echo", "path": "/list/3"}}`, jmap.ErrorInvalidResultReference)
	testRefError(`{"#v": {"resultOf": "c0", "name": "Core/echo", "path": "/list/*/a/0"}}`, jmap.ErrorInvalidResultReference) // Element 2 has no array.
	testRefError(`{"v": 1, "#v": {"resultOf": "c0", "name": "Core/echo", "path": ""}}`, jmap.ErrorInvalidArguments)
	testRefError(`{"#v": {"resultOf": "c0", "name": "Core/echo", "path": "", "bogus": 1}}`, jmap.ErrorInvalidArguments)
	testRefError(`{"#v": "c0"}`, jmap.ErrorInvalidArguments)

	// Reference to the error response.
	r = call(`{` + core + `, "methodCalls": [
		["Bogus/method", {}, "c0"],
		["Core/echo", {"#v": {"resultOf": "c0", "name": "error", "path": "/type"}}, "c1"]
	]}`)
	compareResponses(stripDescriptions(r.MethodResponses), errorInv(jmap.ErrorUnknownMethod, "c0"), inv("Core/echo", `{"v": "unknownMethod"}`, "c1"))
}

func TestEvaluatePointer(t *testing.T) {
	doc := map[string]any{
		"a":   []any{json.Number("1"), []any{json.Number("2"), json.Number("3")}},
		"~1":  "tilde-one",
		"b/c": "slash",
	}
	test := func(pointer string, exp any, expErr bool) {
		t.Helper()
		v, err := evaluatePointer(doc, pointer)
		if expErr {
			if err == nil || !errors.Is(err, errPointer) {
				t.Fatalf("pointer %q: got %v, err %v, expected error", pointer, v, err)
			}
			return
		}
		tcheckf(t, err, "pointer %q", pointer)
		tcompare(t, v, exp)
	}
	test("/a/0", json.Number("1"), false)
	test("/a/1/1", json.Number("3"), false)
	test("/a/*", []any{json.Number("1"), json.Number("2"), json.Number("3")}, false) // Flattened.
	test("/~01", "tilde-one", false)
	test("/b~1c", "slash", false)
	test("/a/01", nil, true)
	test("/a/-", nil, true)
	test("/a/", nil, true)
	test("/a/2", nil, true)
	test("/a/99999999999999999999", nil, true)
	test("/~2", nil, true)
	test("/~", nil, true)
	test("a", nil, true)
	test("/a/0/x", nil, true)
}
