package jmapserver

import (
	"bytes"
	"context"
	"crypto/ecdh"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/mlog"
	"github.com/mjl-/mox/mox-"
	"github.com/mjl-/mox/store"
)

const prefixPushSubscription = "p"

// Limits for push subscriptions. The RFC requires limiting the number of
// subscriptions and the rate of creation. ../rfc/8620:4172
const (
	maxPushSubscriptions       = 10 // Per account.
	maxPushSubscriptionCreates = 20 // Per account, per pushCreateWindow.
	pushCreateWindow           = 24 * time.Hour
)

// Maximum and default lifetime. Must be at least 48 hours, and should be at least
// 7 days. ../rfc/8620:3714
const pushSubscriptionMaxLifetime = 7 * 24 * time.Hour

// Recent creations of push subscriptions per account, for rate limiting.
var pushCreates = struct {
	sync.Mutex
	times map[string][]time.Time
}{times: map[string][]time.Time{}}

// pushCreateAllowed returns whether a new subscription can be created for the
// account, and registers the creation if so.
func pushCreateAllowed(accName string, now time.Time) bool {
	pushCreates.Lock()
	defer pushCreates.Unlock()
	l := slices.DeleteFunc(pushCreates.times[accName], func(t time.Time) bool {
		return now.Sub(t) > pushCreateWindow
	})
	if len(l) >= maxPushSubscriptionCreates {
		pushCreates.times[accName] = l
		return false
	}
	pushCreates.times[accName] = append(l, now)
	return true
}

// pushTypeValid returns whether name is a type we can send push notifications for.
func pushTypeValid(name string) bool {
	return slices.ContainsFunc(pushTypes, func(pt struct{ name, key string }) bool { return pt.name == name })
}

// passwordFingerprint returns a fingerprint of the current password of the
// account. Push subscriptions are removed when it changes.
func xpasswordFingerprint(tx *bstore.Tx) []byte {
	pw, err := bstore.QueryTx[store.Password](tx).Get()
	if err != nil {
		panic(fmt.Errorf("get password: %v", err))
	}
	h := sha256.Sum256([]byte(pw.Hash))
	return h[:]
}

// Properties of a push subscription. ../rfc/8620:3591
var pushSubscriptionProperties = []string{"id", "deviceClientId", "url", "keys", "verificationCode", "expires", "types"}

// Default properties, the url and keys are never returned. ../rfc/8620:3743
var pushSubscriptionDefaultProperties = []string{"id", "deviceClientId", "verificationCode", "expires", "types"}

func pushSubscriptionProps(sub store.PushSubscription, properties []string) map[string]any {
	r := map[string]any{}
	for _, p := range properties {
		switch p {
		case "id":
			r[p] = formatID(prefixPushSubscription, sub.ID)
		case "deviceClientId":
			r[p] = sub.DeviceClientID
		case "verificationCode":
			// Only returned once verified, the client must get it from the push message.
			if sub.Verified {
				r[p] = sub.VerificationCode
			} else {
				r[p] = nil
			}
		case "expires":
			r[p] = formatUTCDate(sub.Expires)
		case "types":
			r[p] = sub.Types
		}
	}
	return r
}

// xpushSubscriptions returns the subscriptions created with the login address of
// the request.
func (ar *apiRequest) xpushSubscriptions(tx *bstore.Tx) []store.PushSubscription {
	q := bstore.QueryTx[store.PushSubscription](tx)
	q.FilterNonzero(store.PushSubscription{LoginAddress: ar.loginAddress})
	q.SortAsc("ID")
	l, err := q.List()
	if err != nil {
		panic(fmt.Errorf("listing push subscriptions: %v", err))
	}
	return l
}

// methodPushSubscriptionGet implements PushSubscription/get. Like /get, but without
// account id and state. ../rfc/8620:3729
func methodPushSubscriptionGet(ar *apiRequest, args json.RawMessage) any {
	var req struct {
		IDs        []string `json:"ids"` // If null, all subscriptions.
		Properties []string `json:"properties"`
	}
	xparseArgs(args, &req)
	properties := pushSubscriptionDefaultProperties
	if req.Properties != nil {
		properties = xcheckProperties(req.Properties, pushSubscriptionProperties)
		if slices.Contains(properties, "url") || slices.Contains(properties, "keys") {
			// ../rfc/8620:3745
			xmethodErrorf(jmap.ErrorForbidden, "url and keys cannot be fetched")
		}
	}

	resp := struct {
		List     []map[string]any `json:"list"`
		NotFound []string         `json:"notFound"`
	}{[]map[string]any{}, []string{}}
	ar.xdbread(func(tx *bstore.Tx) {
		subs := ar.xpushSubscriptions(tx)
		if req.IDs == nil {
			for _, sub := range subs {
				resp.List = append(resp.List, pushSubscriptionProps(sub, properties))
			}
			return
		}
		for _, id := range xgetIDs(req.IDs) {
			subID, ok := parseID(prefixPushSubscription, id)
			i := slices.IndexFunc(subs, func(s store.PushSubscription) bool { return s.ID == subID })
			if !ok || i < 0 {
				resp.NotFound = append(resp.NotFound, id)
				continue
			}
			resp.List = append(resp.List, pushSubscriptionProps(subs[i], properties))
		}
	})
	return resp
}

// pushSubscriptionCreate is a push subscription to create.
type pushSubscriptionCreate struct {
	DeviceClientID string `json:"deviceClientId"`
	URL            string `json:"url"`
	Keys           *struct {
		P256DH string `json:"p256dh"`
		Auth   string `json:"auth"`
	} `json:"keys"`
	VerificationCode *string  `json:"verificationCode"`
	Expires          *string  `json:"expires"`
	Types            []string `json:"types"`
}

// parseExpires parses a requested expiry time, and limits it. Without expires, the
// maximum lifetime is used. Returns whether the expiry was changed.
func parseExpires(s *string, now time.Time) (time.Time, bool, error) {
	max := now.Add(pushSubscriptionMaxLifetime).Truncate(time.Second)
	if s == nil {
		return max, true, nil
	}
	t, err := time.Parse(time.RFC3339, *s)
	if err != nil {
		return time.Time{}, false, err
	}
	if t.After(max) {
		return max, true, nil
	}
	return t, false, nil
}

func checkPushTypes(types []string) error {
	for _, t := range types {
		if !pushTypeValid(t) {
			return fmt.Errorf("unknown type %q", t)
		}
	}
	return nil
}

// methodPushSubscriptionSet implements PushSubscription/set. Like /set, but
// without account id and states. ../rfc/8620:3759
func methodPushSubscriptionSet(ar *apiRequest, args json.RawMessage) any {
	var req struct {
		Create  map[string]json.RawMessage            `json:"create"`
		Update  map[string]map[string]json.RawMessage `json:"update"`
		Destroy []string                              `json:"destroy"`
	}
	xparseArgs(args, &req)
	xcheckSetSize(req.Create, req.Update, req.Destroy)

	created := map[string]any{}
	updated := map[string]any{}
	var destroyed []string
	notCreated := map[string]jmap.SetError{}
	notUpdated := map[string]jmap.SetError{}
	notDestroyed := map[string]jmap.SetError{}

	// Verification messages to send after the transaction commits.
	var verify []store.PushSubscription

	now := time.Now()

	err := ar.acc.DB.Write(ar.ctx, func(tx *bstore.Tx) error {
		subs := ar.xpushSubscriptions(tx)
		findSub := func(id string) (store.PushSubscription, bool) {
			rid, ok := ar.resolveID(id)
			if !ok {
				return store.PushSubscription{}, false
			}
			subID, ok := parseID(prefixPushSubscription, rid)
			i := slices.IndexFunc(subs, func(s store.PushSubscription) bool { return s.ID == subID })
			if !ok || i < 0 {
				return store.PushSubscription{}, false
			}
			return subs[i], true
		}

		for _, cid := range slices.Sorted(maps.Keys(req.Create)) {
			invalid := func(prop, format string, args ...any) {
				notCreated[cid] = jmap.SetError{Type: jmap.SetErrorInvalidProperties, Properties: []string{prop}, Description: fmt.Sprintf(format, args...)}
			}

			var c pushSubscriptionCreate
			dec := json.NewDecoder(bytes.NewReader(req.Create[cid]))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&c); err != nil {
				notCreated[cid] = jmap.SetError{Type: jmap.SetErrorInvalidProperties, Description: fmt.Sprintf("parsing push subscription: %v", err)}
				continue
			}
			if c.DeviceClientID == "" || len(c.DeviceClientID) > 255 {
				invalid("deviceClientId", "deviceClientId must be non-empty and at most 255 bytes")
				continue
			}
			if err := checkPushURL(c.URL); err != nil {
				invalid("url", "%v", err)
				continue
			}
			sub := store.PushSubscription{
				LoginAddress:        ar.loginAddress,
				PasswordFingerprint: xpasswordFingerprint(tx),
				DeviceClientID:      c.DeviceClientID,
				URL:                 c.URL,
				Types:               c.Types,
			}
			if c.Keys != nil {
				// ../rfc/8620:3625
				pub, err1 := decodeBase64URL(c.Keys.P256DH)
				auth, err2 := decodeBase64URL(c.Keys.Auth)
				if err1 == nil {
					_, err1 = ecdh.P256().NewPublicKey(pub)
				}
				if err1 != nil || err2 != nil || len(auth) != 16 {
					invalid("keys", "keys must have base64url p256dh public key and 16 byte auth secret")
					continue
				}
				sub.KeyP256DH = pub
				sub.KeyAuth = auth
			}
			if c.VerificationCode != nil {
				// ../rfc/8620:3649
				invalid("verificationCode", "verificationCode must be null when creating")
				continue
			}
			expires, changed, err := parseExpires(c.Expires, now)
			if err != nil {
				invalid("expires", "parsing expires: %v", err)
				continue
			}
			sub.Expires = expires
			if err := checkPushTypes(c.Types); err != nil {
				invalid("types", "%v", err)
				continue
			}
			if len(subs) >= maxPushSubscriptions {
				notCreated[cid] = jmap.SetError{Type: jmap.SetErrorOverQuota, Description: fmt.Sprintf("too many push subscriptions, max %d", maxPushSubscriptions)}
				continue
			}
			if !pushCreateAllowed(ar.acc.Name, now) {
				notCreated[cid] = jmap.SetError{Type: jmap.SetErrorRateLimit, Description: "too many push subscriptions created recently"}
				continue
			}

			code := make([]byte, 16)
			if _, err := rand.Read(code); err != nil {
				panic(fmt.Errorf("generating verification code: %v", err))
			}
			sub.VerificationCode = base64.RawURLEncoding.EncodeToString(code)

			if err := tx.Insert(&sub); err != nil {
				panic(fmt.Errorf("inserting push subscription: %v", err))
			}
			subs = append(subs, sub)
			id := formatID(prefixPushSubscription, sub.ID)
			ar.createdIDs[cid] = id
			cr := map[string]any{"id": id}
			if changed {
				cr["expires"] = formatUTCDate(sub.Expires)
			}
			created[cid] = cr
			verify = append(verify, sub)
		}

		destroyIDs := map[int64]bool{}
		for _, id := range req.Destroy {
			sub, ok := findSub(id)
			if !ok {
				notDestroyed[id] = jmap.SetError{Type: jmap.SetErrorNotFound}
				continue
			}
			destroyIDs[sub.ID] = true
		}

		for _, id := range slices.Sorted(maps.Keys(req.Update)) {
			sub, ok := findSub(id)
			if !ok {
				notUpdated[id] = jmap.SetError{Type: jmap.SetErrorNotFound}
				continue
			}
			if destroyIDs[sub.ID] {
				notUpdated[id] = jmap.SetError{Type: jmap.SetErrorWillDestroy}
				continue
			}
			serr, result := xupdatePushSubscription(&sub, req.Update[id], now)
			if serr != nil {
				notUpdated[id] = *serr
				continue
			}
			if err := tx.Update(&sub); err != nil {
				panic(fmt.Errorf("updating push subscription: %v", err))
			}
			updated[id] = result
		}

		for _, id := range req.Destroy {
			sub, ok := findSub(id)
			if !ok || !destroyIDs[sub.ID] {
				continue
			}
			delete(destroyIDs, sub.ID)
			if err := tx.Delete(&sub); err != nil {
				panic(fmt.Errorf("deleting push subscription: %v", err))
			}
			destroyed = append(destroyed, id)
		}
		return nil
	})
	if err != nil {
		panic(fmt.Errorf("database write transaction: %w", err))
	}

	// Clients typically don't show why a push subscription failed, so log it.
	for cid, serr := range notCreated {
		ar.log.Debug("push subscription not created", slog.String("creationid", cid), slog.Any("seterror", serr))
	}
	for id, serr := range notUpdated {
		ar.log.Debug("push subscription not updated", slog.String("id", id), slog.Any("seterror", serr))
	}

	for _, sub := range verify {
		go sendPushVerification(ar.log, ar.acc.Name, sub)
	}
	if len(verify) > 0 || len(updated) > 0 {
		pushSubscriptionsChanged(ar.acc.Name)
	}

	resp := struct {
		Created      map[string]any           `json:"created"`
		Updated      map[string]any           `json:"updated"`
		Destroyed    []string                 `json:"destroyed"`
		NotCreated   map[string]jmap.SetError `json:"notCreated"`
		NotUpdated   map[string]jmap.SetError `json:"notUpdated"`
		NotDestroyed map[string]jmap.SetError `json:"notDestroyed"`
	}{Destroyed: destroyed}
	if len(created) > 0 {
		resp.Created = created
	}
	if len(updated) > 0 {
		resp.Updated = updated
	}
	if len(notCreated) > 0 {
		resp.NotCreated = notCreated
	}
	if len(notUpdated) > 0 {
		resp.NotUpdated = notUpdated
	}
	if len(notDestroyed) > 0 {
		resp.NotDestroyed = notDestroyed
	}
	return resp
}

// xupdatePushSubscription applies a patch. Only verificationCode, expires and
// types can be changed. ../rfc/8620:3766
func xupdatePushSubscription(sub *store.PushSubscription, patch map[string]json.RawMessage, now time.Time) (*jmap.SetError, any) {
	invalid := func(prop, format string, args ...any) (*jmap.SetError, any) {
		return &jmap.SetError{Type: jmap.SetErrorInvalidProperties, Properties: []string{prop}, Description: fmt.Sprintf(format, args...)}, nil
	}

	nsub := *sub
	var expiresChanged bool
	for prop, v := range patch {
		switch prop {
		case "verificationCode":
			var code *string
			if err := json.Unmarshal(v, &code); err != nil || code == nil || *code != sub.VerificationCode {
				// ../rfc/8620:3791
				return invalid(prop, "wrong verification code")
			}
			nsub.Verified = true
		case "expires":
			var s *string
			if err := json.Unmarshal(v, &s); err != nil {
				return invalid(prop, "parsing expires: %v", err)
			}
			t, changed, err := parseExpires(s, now)
			if err != nil {
				return invalid(prop, "parsing expires: %v", err)
			}
			nsub.Expires = t
			expiresChanged = changed
		case "types":
			var types []string
			if err := json.Unmarshal(v, &types); err != nil {
				return invalid(prop, "parsing types: %v", err)
			}
			if err := checkPushTypes(types); err != nil {
				return invalid(prop, "%v", err)
			}
			nsub.Types = types
		case "id", "deviceClientId", "url", "keys":
			// Immutable. ../rfc/8620:3766
			return invalid(prop, "%s cannot be changed", prop)
		default:
			return &jmap.SetError{Type: jmap.SetErrorInvalidPatch, Description: fmt.Sprintf("unknown property %q", prop)}, nil
		}
	}
	*sub = nsub
	if expiresChanged {
		// Server changed the expiry time, tell the client.
		return nil, map[string]any{"expires": formatUTCDate(sub.Expires)}
	}
	return nil, nil
}

// decodeBase64URL decodes URL-safe base64 as used for push subscription keys,
// with or without padding. RFC 4648 includes padding, but web push commonly
// leaves it out. ../rfc/8620:3632
func decodeBase64URL(s string) ([]byte, error) {
	return base64.RawURLEncoding.DecodeString(strings.TrimRight(s, "="))
}

// pushVerification is sent to a new push subscription. ../rfc/8620:3771
type pushVerification struct {
	Type               string `json:"@type"` // "PushVerification"
	PushSubscriptionID string `json:"pushSubscriptionId"`
	VerificationCode   string `json:"verificationCode"`
}

// Delays between attempts to deliver a push verification. Push services may
// reject messages for a new subscription until the device has connected to it,
// e.g. ntfy with "507 Insufficient Storage" for UnifiedPush topics without
// active subscriber, so we retry for a while. Only for temporary failures (5xx,
// 429, network errors): The server must not make further requests to the URL
// before the subscription is verified, and must not retry a rejected
// verification. ../rfc/8620:3788 ../rfc/9749:166 Variable for tests.
var pushVerificationDelays = []time.Duration{0, 5 * time.Second, 15 * time.Second, 30 * time.Second, time.Minute, 2 * time.Minute, 5 * time.Minute}

// sendPushVerification sends the verification code to the subscription URL,
// retrying on failure until the subscription is verified, removed or replaced.
func sendPushVerification(log mlog.Log, accName string, sub store.PushSubscription) {
	defer func() {
		x := recover()
		if x != nil {
			log.Error("unhandled panic sending push verification", slog.Any("x", x))
		}
	}()

	// Note: sendPush adds the pushsubscription attribute to its log lines itself.
	subAttr := slog.Int64("pushsubscription", sub.ID)

	payload, err := json.Marshal(pushVerification{"PushVerification", formatID(prefixPushSubscription, sub.ID), sub.VerificationCode})
	if err != nil {
		log.Errorx("marshal push verification", err, subAttr)
		return
	}

	var shutdown <-chan struct{}
	if mox.Shutdown != nil {
		shutdown = mox.Shutdown.Done()
	}

	for i, delay := range pushVerificationDelays {
		if delay > 0 {
			select {
			case <-time.After(delay):
			case <-shutdown:
				return
			}
			if !pushVerificationPending(log, accName, sub) {
				return
			}
		}

		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		result, retryAfter := sendPush(ctx, log, sub, payload, 24*time.Hour, "normal")
		cancel()
		switch result {
		case pushOK:
			return
		case pushGone, pushRejected:
			log.Debug("push verification rejected by push service, not retrying", subAttr, slog.Any("result", result))
			return
		}
		log.Debug("push verification not delivered", subAttr, slog.Any("result", result), slog.Int("attempt", i+1))
		if retryAfter > 0 && i+1 < len(pushVerificationDelays) && retryAfter > pushVerificationDelays[i+1] {
			// Don't retry before the push service asks. We may skip the remaining attempts.
			select {
			case <-time.After(retryAfter - pushVerificationDelays[i+1]):
			case <-shutdown:
				return
			}
		}
	}
	log.Info("push verification could not be delivered, giving up", subAttr)
}

// pushVerificationPending returns whether the subscription still exists with the
// same verification code and has not been verified yet.
func pushVerificationPending(log mlog.Log, accName string, sub store.PushSubscription) bool {
	acc, err := store.OpenAccount(log, accName, false)
	if err != nil {
		log.Errorx("opening account for push verification", err)
		return false
	}
	defer func() {
		err := acc.Close()
		log.Check(err, "closing account")
	}()
	cur := store.PushSubscription{ID: sub.ID}
	err = acc.DB.Get(context.Background(), &cur)
	if err != nil {
		return false
	}
	return !cur.Verified && cur.VerificationCode == sub.VerificationCode
}
