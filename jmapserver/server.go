// Package jmapserver implements a JMAP server, RFC 8620.
//
// Under the configured path (typically /jmap/), the following resources are
// served:
//
//   - / is the session resource, describing capabilities, accounts and the other
//     URLs. Also reachable through /.well-known/jmap, which redirects here.
//   - /api/ for method calls.
//   - /download/{accountId}/{blobId}/{name}?accept={type} for downloading blobs.
//   - /upload/{accountId}/ for uploading blobs, e.g. attachments.
//   - /eventsource/?types={types}&closeafter={closeafter}&ping={ping} for push
//     notifications of state changes.
//
// All requests require HTTP basic authentication with an email address and
// password.
package jmapserver

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"runtime/debug"
	"strings"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/metrics"
	"github.com/mjl-/mox/mlog"
	"github.com/mjl-/mox/mox-"
	"github.com/mjl-/mox/store"
	"github.com/mjl-/mox/webauth"
)

var pkglog = mlog.New("jmap", nil)

var (
	metricResults = promauto.NewCounterVec(
		prometheus.CounterOpts{
			Name: "mox_jmap_results_total",
			Help: "JMAP HTTP request results by endpoint and result.",
		},
		[]string{"endpoint", "result"}, // result: "ok", "badauth", "ratelimited", "error"
	)
)

// Limits announced in the session resource. ../rfc/8620:517
const (
	maxConcurrentUpload   = 4
	maxSizeRequest        = 10 * 1024 * 1024
	maxConcurrentRequests = 4
	maxCallsInRequest     = 64
	maxObjectsInGet       = 500
	maxObjectsInSet       = 500
)

// NewServer returns an http.Handler serving JMAP under path, which must end with
// a slash. The handler must be registered with the path prefix stripped, except
// for the trailing slash. maxMsgSize is used as the maximum size of uploads.
// isForwarded indicates if requests are reverse-proxied, in which case
// X-Forwarded-* headers are used for the remote IP and for determining whether
// the original request used HTTPS.
func NewServer(maxMsgSize int64, path string, isForwarded bool) http.Handler {
	return server{maxMsgSize, path, isForwarded}
}

type server struct {
	maxMsgSize  int64  // Maximum size of uploaded blobs.
	path        string // Path the JMAP service is configured under, e.g. /jmap/.
	isForwarded bool   // Whether incoming requests are reverse-proxied.
}

// ServeHTTP implements http.Handler.
func (s server) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	log := pkglog.WithContext(r.Context()) // Take cid from webserver.

	var endpoint string
	var handle func(log mlog.Log, w http.ResponseWriter, r *http.Request, acc *store.Account, loginAddress string)
	switch r.URL.Path {
	case "/":
		endpoint = "session"
		handle = s.serveSession
	case "/api/":
		endpoint = "api"
		handle = s.serveAPI
	case "/eventsource/":
		endpoint = "eventsource"
		handle = s.serveEventSource
	default:
		if strings.HasPrefix(r.URL.Path, "/download/") {
			endpoint = "download"
			handle = s.serveDownload
			break
		}
		if strings.HasPrefix(r.URL.Path, "/upload/") {
			endpoint = "upload"
			handle = s.serveUpload
			break
		}
		http.NotFound(w, r)
		return
	}
	log = log.With(slog.String("endpoint", endpoint))

	defer func() {
		x := recover()
		if x == nil {
			return
		}
		log.Error("unhandled panic in jmap request", slog.Any("x", x))
		debug.PrintStack()
		metrics.PanicInc(metrics.Jmap)
		metricResults.WithLabelValues(endpoint, "error").Inc()
		// Headers may already have been written, in which case this is a no-op beyond a
		// log line from the http package.
		http.Error(w, "500 - internal server error", http.StatusInternalServerError)
	}()

	acc, loginAddress, ok := s.authenticate(log, w, r, endpoint)
	if !ok {
		return
	}
	defer func() {
		err := acc.Close()
		log.Check(err, "closing account")
	}()
	log = log.With(slog.String("account", acc.Name))

	handle(log, w, r, acc, loginAddress)
}

// authenticate verifies the HTTP basic authentication credentials, with rate
// limiting of failed attempts and recording login attempts. If authentication
// fails, a response has been written and false is returned. On success, the
// account must be closed by the caller.
func (s server) authenticate(log mlog.Log, w http.ResponseWriter, r *http.Request, endpoint string) (acc *store.Account, loginAddress string, ok bool) {
	unauthorized := func(msg string) {
		metricResults.WithLabelValues(endpoint, "badauth").Inc()
		w.Header().Set("WWW-Authenticate", `Basic realm="jmap"`)
		http.Error(w, "401 - unauthorized - "+msg, http.StatusUnauthorized)
	}

	email, password, aok := r.BasicAuth()
	if !aok {
		log.Debug("missing http basic authentication credentials")
		unauthorized("use http basic auth with email address as username")
		return nil, "", false
	}
	log = log.With(slog.String("username", email))

	t0 := time.Now()

	// If client IP/network resulted in too many authentication failures, refuse to serve.
	clientIP := webauth.ClientIP(log, s.isForwarded, r)
	if clientIP == nil {
		metricResults.WithLabelValues(endpoint, "error").Inc()
		log.Debug("cannot find remote ip for rate limiter")
		http.Error(w, "500 - internal server error - cannot find remote ip", http.StatusInternalServerError)
		return nil, "", false
	}
	if !mox.LimiterFailedAuth.CanAdd(clientIP, t0, 1) {
		metrics.AuthenticationRatelimitedInc("jmap")
		metricResults.WithLabelValues(endpoint, "ratelimited").Inc()
		log.Debug("refusing connection due to many auth failures", slog.Any("clientip", clientIP))
		http.Error(w, "429 - too many auth attempts", http.StatusTooManyRequests)
		return nil, "", false
	}

	la := store.LoginAttempt{
		RemoteIP:     clientIP.String(),
		TLS:          store.LoginAttemptTLS(r.TLS),
		Protocol:     "jmap",
		AuthMech:     "httpbasic",
		UserAgent:    r.UserAgent(),
		LoginAddress: email,
		Result:       store.AuthError, // Replaced below.
	}
	defer func() {
		store.LoginAttemptAdd(context.Background(), log, la)
	}()

	var err error
	acc, la.AccountName, err = store.OpenEmailAuth(log, email, password, true)
	if err != nil {
		mox.LimiterFailedAuth.Add(clientIP, t0, 1)
		if errors.Is(err, mox.ErrDomainNotFound) || errors.Is(err, mox.ErrAddressNotFound) || errors.Is(err, store.ErrUnknownCredentials) || errors.Is(err, store.ErrLoginDisabled) {
			log.Debug("bad http basic authentication credentials")
			la.Result = store.AuthBadCredentials
			msg := "use http basic auth with email address as username"
			if errors.Is(err, store.ErrLoginDisabled) {
				la.Result = store.AuthLoginDisabled
				msg = "login is disabled for this account"
			}
			unauthorized(msg)
			return nil, "", false
		}
		log.Errorx("verifying credentials", err)
		metricResults.WithLabelValues(endpoint, "error").Inc()
		http.Error(w, "500 - internal server error - verifying credentials", http.StatusInternalServerError)
		return nil, "", false
	}
	la.AccountName = acc.Name
	la.Result = store.AuthSuccess
	mox.LimiterFailedAuth.Reset(clientIP, t0)
	return acc, email, true
}

// accountID returns the JMAP account id for a mox account name.
//
// Ids may only contain characters from the base64 url alphabet, and should
// start with a letter and not differ only by case. ../rfc/8620:292 ../rfc/8620:317
// We use a fixed "a" prefix and the lower case hex-encoded account name.
func accountID(accountName string) string {
	return "a" + hex.EncodeToString([]byte(accountName))
}

// baseURL returns the absolute URL for the JMAP service, ending with a slash,
// based on the host and scheme of the request.
func (s server) baseURL(r *http.Request) string {
	scheme := "http"
	if s.isForwarded && r.Header.Get("X-Forwarded-Proto") == "https" || !s.isForwarded && r.TLS != nil {
		scheme = "https"
	}
	return scheme + "://" + r.Host + s.path
}

// session returns the session resource for an authenticated account.
func (s server) session(r *http.Request, acc *store.Account, loginAddress string) (jmap.Session, error) {
	base := s.baseURL(r)
	id := accountID(acc.Name)
	one := int64(1)
	session := jmap.Session{
		Capabilities: map[string]any{
			jmap.CapabilityCore: jmap.CoreCapabilities{
				MaxSizeUpload:         s.maxMsgSize,
				MaxConcurrentUpload:   maxConcurrentUpload,
				MaxSizeRequest:        maxSizeRequest,
				MaxConcurrentRequests: maxConcurrentRequests,
				MaxCallsInRequest:     maxCallsInRequest,
				MaxObjectsInGet:       maxObjectsInGet,
				MaxObjectsInSet:       maxObjectsInSet,
				CollationAlgorithms:   collationAlgorithms,
			},
			// Empty object in session. ../rfc/8621:264
			jmap.CapabilityMail: struct{}{},
			// Empty object in session. ../rfc/8621:354
			jmap.CapabilitySubmission: struct{}{},
			// Empty object in session and account. ../rfc/9425:121
			jmap.CapabilityQuota: struct{}{},
		},
		Accounts: map[string]jmap.Account{
			id: {
				Name:       loginAddress,
				IsPersonal: true,
				IsReadOnly: false,
				AccountCapabilities: map[string]any{
					jmap.CapabilityMail: jmap.MailCapabilities{
						// With mox, a message is in a single mailbox.
						MaxMailboxesPerEmail:       &one,
						MaxSizeMailboxName:         maxSizeMailboxName,
						MaxSizeAttachmentsPerEmail: s.maxMsgSize,
						EmailQuerySortOptions:      emailQuerySortOptions,
						MayCreateTopLevelMailbox:   true,
					},
					jmap.CapabilitySubmission: jmap.SubmissionCapabilities{
						SubmissionExtensions: map[string][]string{},
					},
					jmap.CapabilityQuota: struct{}{},
				},
			},
		},
		// No entry for the core capability. ../rfc/8620:654
		PrimaryAccounts: map[string]string{
			jmap.CapabilityMail:       id,
			jmap.CapabilitySubmission: id,
			jmap.CapabilityQuota:      id,
		},
		Username: loginAddress,
		APIURL:   base + "api/",
		// "type" is in the query string, it can contain a slash. ../rfc/8620:685
		DownloadURL:    base + "download/{accountId}/{blobId}/{name}?accept={type}",
		UploadURL:      base + "upload/{accountId}/",
		EventSourceURL: base + "eventsource/?types={types}&closeafter={closeafter}&ping={ping}",
	}

	// Advertise our VAPID key, for push services that require it. ../rfc/9749:88
	if _, pub := vapidKey(pkglog.WithContext(r.Context())); pub != nil {
		session.Capabilities[jmap.CapabilityWebPushVAPID] = jmap.WebPushVAPIDCapabilities{
			ApplicationServerKey: base64.RawURLEncoding.EncodeToString(pub),
		}
	}

	// The state must change when any other field changes. We just hash the session
	// without state. ../rfc/8620:702
	buf, err := json.Marshal(session)
	if err != nil {
		return jmap.Session{}, fmt.Errorf("marshal session for state: %v", err)
	}
	h := sha256.Sum256(buf)
	session.State = base64.RawURLEncoding.EncodeToString(h[:12])
	return session, nil
}

// serveSession serves the session resource. ../rfc/8620:489
func (s server) serveSession(log mlog.Log, w http.ResponseWriter, r *http.Request, acc *store.Account, loginAddress string) {
	if r.Method != "GET" && r.Method != "HEAD" {
		metricResults.WithLabelValues("session", "error").Inc()
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "405 - method not allowed - use get", http.StatusMethodNotAllowed)
		return
	}

	session, err := s.session(r, acc, loginAddress)
	if err != nil {
		log.Errorx("making session", err)
		metricResults.WithLabelValues("session", "error").Inc()
		http.Error(w, "500 - internal server error", http.StatusInternalServerError)
		return
	}

	// Clients should only refetch when the session state changes, prevent caching
	// by http intermediaries. ../rfc/8620:716
	w.Header().Set("Cache-Control", "no-cache, no-store, must-revalidate")
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	metricResults.WithLabelValues("session", "ok").Inc()
	if r.Method == "HEAD" {
		return
	}
	enc := json.NewEncoder(w)
	enc.SetEscapeHTML(false)
	err = enc.Encode(session)
	log.Check(err, "writing session response")
}
