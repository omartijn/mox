package jmapserver

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strconv"
	"syscall"
	"time"

	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promauto"

	"github.com/mjl-/mox/mlog"
	"github.com/mjl-/mox/store"
	"github.com/mjl-/mox/webpush"
)

// For tests, to allow connecting to a local test server.
var pushAllowPrivateIPs = false

var metricPush = promauto.NewCounterVec(
	prometheus.CounterOpts{
		Name: "mox_jmap_push_total",
		Help: "JMAP push messages sent to push services, by result: ok, gone, ratelimited, rejected, error.",
	},
	[]string{"result"},
)

var errPushAddress = errors.New("push url resolves to non-public ip address")

// publicIP returns whether ip is a public unicast address. We only send push
// notifications to public addresses, to prevent requests to the internal network
// (server-side request forgery). ../rfc/8620:4151
func publicIP(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !ip.IsValid() || ip.IsUnspecified() || ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsMulticast() || ip.IsLinkLocalMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	for _, p := range nonPublicPrefixes {
		if p.Contains(ip) {
			return false
		}
	}
	return true
}

// Ranges not covered by the netip.Addr methods.
var nonPublicPrefixes = []netip.Prefix{
	netip.MustParsePrefix("0.0.0.0/8"),
	netip.MustParsePrefix("100.64.0.0/10"), // Carrier-grade NAT.
	netip.MustParsePrefix("192.0.0.0/24"),
	netip.MustParsePrefix("198.18.0.0/15"), // Benchmarking.
	netip.MustParsePrefix("240.0.0.0/4"),
	netip.MustParsePrefix("64:ff9b:1::/48"), // Local-use NAT64.
	netip.MustParsePrefix("2001:db8::/32"),  // Documentation.
}

// pushClient makes requests to push services. The IP address is checked when
// connecting, after DNS resolution, so DNS can't be used to point to internal
// addresses. Redirects are not followed, and proxy settings from the environment
// are not used.
var pushClient = &http.Client{
	Timeout: 30 * time.Second,
	CheckRedirect: func(req *http.Request, via []*http.Request) error {
		return http.ErrUseLastResponse
	},
	Transport: &http.Transport{
		Proxy: nil,
		DialContext: (&net.Dialer{
			Timeout: 15 * time.Second,
			Control: func(network, address string, c syscall.RawConn) error {
				ap, err := netip.ParseAddrPort(address)
				if err != nil {
					return fmt.Errorf("parsing address %q: %v", address, err)
				}
				if !pushAllowPrivateIPs && !publicIP(ap.Addr()) {
					return fmt.Errorf("%w: %s", errPushAddress, ap.Addr())
				}
				return nil
			},
		}).DialContext,
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 15 * time.Second,
		MaxIdleConnsPerHost:   2,
		IdleConnTimeout:       90 * time.Second,
		ForceAttemptHTTP2:     true,
	},
}

// checkPushURL checks a push subscription URL from a client. It must be https,
// with a host. The IP address is checked when sending. ../rfc/8620:3621
func checkPushURL(s string) error {
	u, err := url.Parse(s)
	if err != nil {
		return fmt.Errorf("parsing url: %v", err)
	}
	if u.Scheme != "https" {
		return errors.New("url must start with https://")
	}
	if u.Host == "" || u.Hostname() == "" {
		return errors.New("url must have a host")
	}
	if u.User != nil {
		return errors.New("url cannot have user info")
	}
	if u.Fragment != "" {
		return errors.New("url cannot have a fragment")
	}
	if len(s) > 2048 {
		return errors.New("url too long")
	}
	if ip, err := netip.ParseAddr(u.Hostname()); err == nil && !pushAllowPrivateIPs && !publicIP(ip) {
		return errPushAddress
	}
	return nil
}

// pushResult is the outcome of sending a push notification.
type pushResult int

const (
	pushOK          pushResult = iota
	pushGone                   // Subscription is gone at push service, remove it.
	pushRateLimited            // Push service asks us to slow down.
	pushRejected               // Push service rejected the message, e.g. 403 for a bad VAPID token. Retrying won't help.
	pushFailed                 // Temporary or unknown failure.
)

func (r pushResult) String() string {
	switch r {
	case pushOK:
		return "ok"
	case pushGone:
		return "gone"
	case pushRateLimited:
		return "ratelimited"
	case pushRejected:
		return "rejected"
	case pushFailed:
		return "failed"
	}
	return fmt.Sprintf("pushResult(%d)", int(r))
}

// sendPush sends a push message to the URL of the subscription, encrypted if the
// subscription has keys. TTL is how long the push service should keep the
// message if it cannot deliver it immediately. ../rfc/8620:3675 ../rfc/8030:601
//
// The returned retryAfter is from a Retry-After header, if any.
func sendPush(ctx context.Context, log mlog.Log, sub store.PushSubscription, payload []byte, ttl time.Duration, urgency string) (result pushResult, retryAfter time.Duration) {
	log = log.With(slog.Int64("pushsubscription", sub.ID))

	body := payload
	contentType := "application/json"
	if sub.KeyP256DH != nil {
		var err error
		body, err = webpush.Encrypt(payload, sub.KeyP256DH, sub.KeyAuth)
		if err != nil {
			// Keys were checked when the subscription was created.
			log.Errorx("encrypting push message", err)
			return pushFailed, 0
		}
		contentType = "application/octet-stream"
	}

	req, err := http.NewRequestWithContext(ctx, "POST", sub.URL, bytes.NewReader(body))
	if err != nil {
		log.Debugx("making push request", err)
		return pushFailed, 0
	}
	req.Header.Set("Content-Type", contentType)
	if sub.KeyP256DH != nil {
		req.Header.Set("Content-Encoding", "aes128gcm")
	}
	req.Header.Set("TTL", strconv.FormatInt(int64(ttl/time.Second), 10))
	if urgency != "" {
		req.Header.Set("Urgency", urgency)
	}
	req.Header.Set("User-Agent", "mox")
	// Authenticate with VAPID, required by some push services. We advertise our key
	// in the session, so we must use it for all push messages. ../rfc/9749:109
	if key, pub := vapidKey(log); key != nil {
		auth, err := vapidAuthorization(key, pub, sub.URL, time.Now())
		if err != nil {
			log.Errorx("making vapid authorization", err)
			return pushFailed, 0
		}
		req.Header.Set("Authorization", auth)
	}

	start := time.Now()
	resp, err := pushClient.Do(req)
	if err != nil {
		log.Debugx("sending push message", err, slog.Duration("duration", time.Since(start)))
		metricPush.WithLabelValues("error").Inc()
		return pushFailed, 0
	}
	defer resp.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 16*1024))

	if s := resp.Header.Get("Retry-After"); s != "" {
		if secs, err := strconv.ParseInt(s, 10, 32); err == nil && secs > 0 {
			retryAfter = time.Duration(secs) * time.Second
		} else if t, err := http.ParseTime(s); err == nil {
			retryAfter = time.Until(t)
		}
	}

	log.Debug("push message sent", slog.Int("status", resp.StatusCode), slog.String("urgency", urgency), slog.Duration("duration", time.Since(start)))
	switch {
	case resp.StatusCode/100 == 2:
		metricPush.WithLabelValues("ok").Inc()
		return pushOK, 0
	case resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusGone:
		// Subscription expired or was removed at push service. ../rfc/8030:1145
		metricPush.WithLabelValues("gone").Inc()
		return pushGone, 0
	case resp.StatusCode == http.StatusTooManyRequests:
		// We must reduce the frequency of pushes. ../rfc/8620:3679
		metricPush.WithLabelValues("ratelimited").Inc()
		return pushRateLimited, retryAfter
	case resp.StatusCode/100 == 4:
		metricPush.WithLabelValues("rejected").Inc()
		return pushRejected, 0
	}
	metricPush.WithLabelValues("error").Inc()
	return pushFailed, retryAfter
}
