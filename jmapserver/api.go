package jmapserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"mime"
	"net/http"
	"runtime/debug"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/metrics"
	"github.com/mjl-/mox/mlog"
	"github.com/mjl-/mox/store"
)

var (
	metricMethodResults = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mox_jmap_method_results_total",
			Help: "JMAP method call results, by method and result (ok or error type). Unknown methods have method (unknown).",
		},
		[]string{"method", "result"},
	)
)

// method is a JMAP method that can be called through the API.
type method struct {
	// Capability the method belongs to. The method can only be used if the request
	// lists the capability in "using".
	capability string

	// fn executes the method call, with result references already resolved. It
	// returns the arguments for the response, which is added with the method name.
	// Errors are returned by panicking with a jmap.MethodError, e.g. through
	// xmethodErrorf.
	fn func(ar *apiRequest, args json.RawMessage) any
}

// methods is initialized in init to prevent an initialization cycle: the method
// functions can call other functions that reference methods.
var methods map[string]method

func init() {
	methods = map[string]method{
		"Core/echo":            {jmap.CapabilityCore, methodCoreEcho},
		"PushSubscription/get": {jmap.CapabilityCore, methodPushSubscriptionGet},
		"PushSubscription/set": {jmap.CapabilityCore, methodPushSubscriptionSet},
		"Mailbox/get":          {jmap.CapabilityMail, methodMailboxGet},
		"Mailbox/changes":      {jmap.CapabilityMail, methodMailboxChanges},
		"Mailbox/set":          {jmap.CapabilityMail, methodMailboxSet},
		"Mailbox/query":        {jmap.CapabilityMail, methodMailboxQuery},
		"Mailbox/queryChanges": {jmap.CapabilityMail, methodMailboxQueryChanges},
		"Email/get":            {jmap.CapabilityMail, methodEmailGet},
		"Email/changes":        {jmap.CapabilityMail, methodEmailChanges},
		"Email/set":            {jmap.CapabilityMail, methodEmailSet},
		"Email/import":         {jmap.CapabilityMail, methodEmailImport},
		"Email/parse":          {jmap.CapabilityMail, methodEmailParse},
		"Email/query":          {jmap.CapabilityMail, methodEmailQuery},
		"Email/queryChanges":   {jmap.CapabilityMail, methodEmailQueryChanges},
		"Thread/get":           {jmap.CapabilityMail, methodThreadGet},
		"Thread/changes":       {jmap.CapabilityMail, methodThreadChanges},
		"SearchSnippet/get":    {jmap.CapabilityMail, methodSearchSnippetGet},
		"Identity/get":         {jmap.CapabilitySubmission, methodIdentityGet},
		"Identity/changes":     {jmap.CapabilitySubmission, methodIdentityChanges},
		"Identity/set":         {jmap.CapabilitySubmission, methodIdentitySet},

		"Quota/get":          {jmap.CapabilityQuota, methodQuotaGet},
		"Quota/changes":      {jmap.CapabilityQuota, methodQuotaChanges},
		"Quota/query":        {jmap.CapabilityQuota, methodQuotaQuery},
		"Quota/queryChanges": {jmap.CapabilityQuota, methodQuotaQueryChanges},

		"EmailSubmission/get":          {jmap.CapabilitySubmission, methodEmailSubmissionGet},
		"EmailSubmission/changes":      {jmap.CapabilitySubmission, methodEmailSubmissionChanges},
		"EmailSubmission/query":        {jmap.CapabilitySubmission, methodEmailSubmissionQuery},
		"EmailSubmission/queryChanges": {jmap.CapabilitySubmission, methodEmailSubmissionQueryChanges},
		"EmailSubmission/set":          {jmap.CapabilitySubmission, methodEmailSubmissionSet},
	}
}

// capabilities are the capabilities the server supports, for checking the
// "using" field of requests. Must match the session resource.
var capabilities = map[string]bool{
	jmap.CapabilityCore:       true,
	jmap.CapabilityMail:       true,
	jmap.CapabilitySubmission: true,
	jmap.CapabilityQuota:      true,
}

// apiLimiter limits the number of API requests in progress per account.
var apiLimiter = newConcurrencyLimiter(maxConcurrentRequests)

// apiRequest holds the state while processing the method calls of an API request.
type apiRequest struct {
	ctx       context.Context
	log       mlog.Log
	acc       *store.Account
	accountID string // JMAP account id of acc.

	// Address used to authenticate. Push subscriptions are tied to it.
	loginAddress string

	// Maximum size of messages and uploads.
	maxMsgSize int64

	// Capabilities from "using" in the request.
	using map[string]bool

	// Map of client-specified creation ids to server-assigned ids, from request and
	// added to while processing method calls. ../rfc/8620:908
	createdIDs map[string]string

	// Responses so far, for the response and for resolving result references.
	responses []jmap.Invocation
}

// writeProblem writes a request-level error. ../rfc/8620:1081
func writeProblem(log mlog.Log, w http.ResponseWriter, endpoint string, p jmap.ProblemDetails) {
	log.Debugx("jmap request-level error", p)
	metricResults.WithLabelValues(endpoint, "problem").Inc()
	w.Header().Set("Content-Type", "application/problem+json")
	w.WriteHeader(p.Status)
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	err := enc.Encode(p)
	log.Check(err, "writing problem details response")
}

// serveAPI handles an API request with method calls. ../rfc/8620:854
func (s server) serveAPI(log mlog.Log, w http.ResponseWriter, r *http.Request, acc *store.Account, loginAddress string) {
	if r.Method != "POST" {
		metricResults.WithLabelValues("api", "error").Inc()
		w.Header().Set("Allow", "POST")
		http.Error(w, "405 - method not allowed - use post", http.StatusMethodNotAllowed)
		return
	}

	problem := func(typ string, status int, limit, format string, args ...any) {
		writeProblem(log, w, "api", jmap.ProblemDetails{Type: typ, Status: status, Limit: limit, Detail: fmt.Sprintf(format, args...)})
	}

	if !apiLimiter.acquire(acc.Name) {
		problem(jmap.ProblemLimit, http.StatusBadRequest, "maxConcurrentRequests", "too many concurrent requests, max %d", maxConcurrentRequests)
		return
	}
	defer apiLimiter.release(acc.Name)

	// Request must be JSON. ../rfc/8620:860
	ct, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || ct != "application/json" {
		problem(jmap.ProblemNotJSON, http.StatusBadRequest, "", "content-type must be application/json")
		return
	}

	buf, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxSizeRequest))
	var maxErr *http.MaxBytesError
	if errors.As(err, &maxErr) {
		problem(jmap.ProblemLimit, http.StatusBadRequest, "maxSizeRequest", "request larger than max size %d", maxSizeRequest)
		return
	} else if err != nil {
		log.Debugx("reading request", err)
		metricResults.WithLabelValues("api", "error").Inc()
		http.Error(w, "400 - bad request - reading request", http.StatusBadRequest)
		return
	}

	// Must be I-JSON, which requires valid UTF-8. Go's JSON parser replaces invalid
	// UTF-8 instead of failing. ../rfc/8620:364 ../rfc/7493:125
	if !utf8.Valid(buf) || !json.Valid(buf) {
		problem(jmap.ProblemNotJSON, http.StatusBadRequest, "", "request is not valid json")
		return
	}

	// Unknown fields in the request object must be ignored, so no DisallowUnknownFields. ../rfc/8620:942
	var req jmap.Request
	if err := json.Unmarshal(buf, &req); err != nil {
		problem(jmap.ProblemNotRequest, http.StatusBadRequest, "", "parsing request: %v", err)
		return
	}
	if req.Using == nil || req.MethodCalls == nil {
		problem(jmap.ProblemNotRequest, http.StatusBadRequest, "", "request must have using and methodCalls")
		return
	}
	for _, c := range req.Using {
		if !capabilities[c] {
			problem(jmap.ProblemUnknownCapability, http.StatusBadRequest, "", "unknown capability %q", c)
			return
		}
	}
	if len(req.MethodCalls) > maxCallsInRequest {
		problem(jmap.ProblemLimit, http.StatusBadRequest, "maxCallsInRequest", "too many method calls, max %d", maxCallsInRequest)
		return
	}

	ar := &apiRequest{
		ctx:          r.Context(),
		log:          log,
		acc:          acc,
		accountID:    accountID(acc.Name),
		loginAddress: loginAddress,
		maxMsgSize:   s.maxMsgSize,
		using:        map[string]bool{},
		createdIDs:   map[string]string{},
	}
	for _, c := range req.Using {
		ar.using[c] = true
	}
	maps.Copy(ar.createdIDs, req.CreatedIDs)

	// Calls are processed in order. ../rfc/8620:906
	for _, inv := range req.MethodCalls {
		ar.process(inv)
	}

	session, err := s.session(r, acc, loginAddress)
	if err != nil {
		log.Errorx("making session for session state", err)
		metricResults.WithLabelValues("api", "error").Inc()
		http.Error(w, "500 - internal server error", http.StatusInternalServerError)
		return
	}
	resp := jmap.Response{
		MethodResponses: ar.responses,
		SessionState:    session.State,
	}
	// Only included if the request had it. ../rfc/8620:986
	if req.CreatedIDs != nil {
		resp.CreatedIDs = ar.createdIDs
	}

	metricResults.WithLabelValues("api", "ok").Inc()
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	err = enc.Encode(resp)
	log.Check(err, "writing api response")
}

// process executes a single method call, adding its response(s), or an error
// response.
func (ar *apiRequest) process(inv jmap.Invocation) {
	log := ar.log.With(slog.String("method", inv.Name), slog.String("callid", inv.CallID))

	metricName := inv.Name
	m, ok := methods[inv.Name]
	if !ok {
		metricName = "(unknown)"
	}

	defer func() {
		x := recover()
		if x == nil {
			return
		}
		merr, isMerr := x.(jmap.MethodError)
		if !isMerr {
			log.Error("unhandled panic in jmap method call", slog.Any("x", x))
			debug.PrintStack()
			metrics.PanicInc(metrics.Jmap)
			merr = jmap.MethodError{Type: jmap.ErrorServerFail, Description: "internal error"}
		}
		log.Debugx("jmap method call error", merr)
		metricMethodResults.WithLabelValues(metricName, merr.Type).Inc()
		// Error responses have name "error". ../rfc/8620:1154
		ar.addResponse("error", merr, inv.CallID)
	}()

	// Methods of capabilities not in "using" are treated as unknown. ../rfc/8620:471
	if !ok || !ar.using[m.capability] {
		xmethodErrorf(jmap.ErrorUnknownMethod, "unknown method %q, or its capability is not in using", inv.Name)
	}

	args := ar.xresolveReferences(inv.Arguments)
	result := m.fn(ar, args)
	ic, isImplicit := result.(implicitCall)
	if isImplicit {
		result = ic.response
	}
	ar.addResponse(inv.Name, result, inv.CallID)
	metricMethodResults.WithLabelValues(metricName, "ok").Inc()
	log.Debug("jmap method call ok")

	// The response for an implicit call follows, with the same call id.
	if isImplicit {
		buf, err := json.Marshal(ic.args)
		if err != nil {
			panic(fmt.Errorf("marshal implicit call arguments: %v", err))
		}
		ar.process(jmap.Invocation{Name: ic.method, Arguments: buf, CallID: inv.CallID})
	}
}

// addResponse marshals v and adds it as response.
func (ar *apiRequest) addResponse(name string, v any, callID string) {
	var b bytes.Buffer
	enc := json.NewEncoder(&b)
	enc.SetEscapeHTML(false)
	if err := enc.Encode(v); err != nil {
		panic(fmt.Errorf("marshal response arguments: %v", err))
	}
	ar.responses = append(ar.responses, jmap.Invocation{Name: name, Arguments: bytes.TrimSpace(b.Bytes()), CallID: callID})
}

// xmethodErrorf aborts the method call with an error response of type typ.
func xmethodErrorf(typ string, format string, args ...any) {
	panic(jmap.MethodError{Type: typ, Description: fmt.Sprintf(format, args...)})
}

// xresolveReferences replaces arguments with a "#" prefix with the value
// referenced by the jmap.ResultReference value. ../rfc/8620:1226
func (ar *apiRequest) xresolveReferences(args json.RawMessage) json.RawMessage {
	var m map[string]json.RawMessage
	if err := json.Unmarshal(args, &m); err != nil {
		xmethodErrorf(jmap.ErrorInvalidArguments, "parsing arguments: %v", err)
	}

	var refNames []string
	for k := range m {
		if strings.HasPrefix(k, "#") {
			refNames = append(refNames, k)
		}
	}
	if len(refNames) == 0 {
		return args
	}
	slices.Sort(refNames)

	// Check for conflicts before resolving, so we only look at the original arguments.
	// ../rfc/8620:1242
	for _, k := range refNames {
		if _, ok := m[k[1:]]; ok {
			xmethodErrorf(jmap.ErrorInvalidArguments, "argument %q present both as regular argument and result reference", k[1:])
		}
	}

	for _, k := range refNames {
		var ref jmap.ResultReference
		dec := json.NewDecoder(bytes.NewReader(m[k]))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&ref); err != nil {
			xmethodErrorf(jmap.ErrorInvalidArguments, "parsing result reference for %q: %v", k, err)
		}
		m[k[1:]] = ar.xresolve(ref)
		delete(m, k)
	}

	buf, err := json.Marshal(m)
	if err != nil {
		panic(fmt.Errorf("marshal arguments after resolving references: %v", err))
	}
	return buf
}

// xresolve returns the value referenced by ref, or aborts the method call with an
// invalidResultReference error. ../rfc/8620:1263
func (ar *apiRequest) xresolve(ref jmap.ResultReference) json.RawMessage {
	// First response for the call id. ../rfc/8620:1265
	i := slices.IndexFunc(ar.responses, func(inv jmap.Invocation) bool { return inv.CallID == ref.ResultOf })
	if i < 0 {
		xmethodErrorf(jmap.ErrorInvalidResultReference, "no response for call id %q", ref.ResultOf)
	}
	resp := ar.responses[i]
	if resp.Name != ref.Name {
		xmethodErrorf(jmap.ErrorInvalidResultReference, "response for call id %q has name %q, not %q", ref.ResultOf, resp.Name, ref.Name)
	}

	var v any
	dec := json.NewDecoder(bytes.NewReader(resp.Arguments))
	dec.UseNumber()
	if err := dec.Decode(&v); err != nil {
		panic(fmt.Errorf("parsing earlier response: %v", err))
	}
	r, err := evaluatePointer(v, ref.Path)
	if err != nil {
		xmethodErrorf(jmap.ErrorInvalidResultReference, "evaluating path %q: %v", ref.Path, err)
	}
	buf, err := json.Marshal(r)
	if err != nil {
		panic(fmt.Errorf("marshal referenced value: %v", err))
	}
	return buf
}

// methodCoreEcho returns its arguments. ../rfc/8620:1540
func methodCoreEcho(ar *apiRequest, args json.RawMessage) any {
	return args
}
