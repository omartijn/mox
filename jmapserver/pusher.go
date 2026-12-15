package jmapserver

import (
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"runtime/debug"
	"slices"
	"sync"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/metrics"
	"github.com/mjl-/mox/mox-"
	"github.com/mjl-/mox/smtp"
	"github.com/mjl-/mox/store"
)

// A pusher runs for each account with push subscriptions, sending state changes
// to verified subscriptions.

var (
	// Changes within this period are sent in a single push message.
	pushCoalesce = time.Second

	// Time to wait before retrying after a failed push, doubled for each failure.
	pushBackoffMin = 30 * time.Second
	pushBackoffMax = time.Hour

	// How long push services should keep a message if they cannot deliver it
	// immediately.
	pushTTL = 24 * time.Hour
)

var pushers = struct {
	sync.Mutex
	m  map[string]*pusher // By account name.
	wg sync.WaitGroup
}{m: map[string]*pusher{}}

type pusher struct {
	accName string
	changed chan struct{} // Subscriptions changed, reload them.
	quit    chan struct{} // For stopping in tests.
}

// pushSubscriptionsChanged must be called when push subscriptions of an account
// are created or changed. It starts a pusher for the account if needed.
func pushSubscriptionsChanged(accName string) {
	pushers.Lock()
	defer pushers.Unlock()
	if p := pushers.m[accName]; p != nil {
		select {
		case p.changed <- struct{}{}:
		default:
		}
		return
	}
	p := &pusher{accName, make(chan struct{}, 1), make(chan struct{})}
	pushers.m[accName] = p
	pushers.wg.Add(1)
	go p.run()
}

// stopPushers stops all pushers and waits until they are done. For tests.
func stopPushers() {
	pushers.Lock()
	for _, p := range pushers.m {
		close(p.quit)
	}
	pushers.Unlock()
	pushers.wg.Wait()
}

// StartPushers starts pushers for accounts with push subscriptions. Called at
// startup.
func StartPushers() {
	go func() {
		defer func() {
			if x := recover(); x != nil {
				pkglog.Error("unhandled panic starting jmap pushers", slog.Any("x", x))
				debug.PrintStack()
				metrics.PanicInc(metrics.Jmap)
			}
		}()

		for _, accName := range mox.Conf.Accounts() {
			acc, err := store.OpenAccount(pkglog, accName, false)
			if err != nil {
				pkglog.Errorx("opening account for jmap push subscriptions", err, slog.String("account", accName))
				continue
			}
			n, err := bstore.QueryDB[store.PushSubscription](context.Background(), acc.DB).Count()
			err2 := acc.Close()
			pkglog.Check(err2, "closing account")
			if err != nil {
				pkglog.Errorx("counting jmap push subscriptions", err, slog.String("account", accName))
			} else if n > 0 {
				pushSubscriptionsChanged(accName)
			}
		}
	}()
}

// subscriber is a verified subscription that we send push messages to.
type subscriber struct {
	sub     store.PushSubscription
	sent    pushStates // States last sent, or current when subscription was verified.
	nextTry time.Time  // After failure, don't send before this time.
	backoff time.Duration
}

func (p *pusher) run() {
	log := pkglog.With(slog.String("account", p.accName))

	defer pushers.wg.Done()
	defer func() {
		x := recover()
		pushers.Lock()
		// A new pusher may have been started after we became idle.
		if pushers.m[p.accName] == p {
			delete(pushers.m, p.accName)
		}
		pushers.Unlock()
		if x != nil {
			log.Error("unhandled panic in jmap pusher", slog.Any("x", x))
			debug.PrintStack()
			metrics.PanicInc(metrics.Jmap)
		}
	}()

	acc, err := store.OpenAccount(log, p.accName, false)
	if err != nil {
		log.Errorx("opening account for jmap pusher", err)
		return
	}
	defer func() {
		err := acc.Close()
		log.Check(err, "closing account")
	}()

	comm := store.RegisterComm(acc)
	defer comm.Unregister()

	var shutdown <-chan struct{}
	if mox.Shutdown != nil {
		shutdown = mox.Shutdown.Done()
	}

	subs := map[int64]*subscriber{}
	var current pushStates
	var nextExpire time.Time

	// load reads the current states and subscriptions, removes subscriptions that
	// are expired or whose credentials are no longer valid, and updates subs.
	// Returns whether there are any subscriptions (including unverified).
	load := func() bool {
		var all []store.PushSubscription
		err := acc.DB.Write(context.Background(), func(tx *bstore.Tx) error {
			current = xpushStates(tx, acc)
			fp := xpasswordFingerprint(tx)
			now := time.Now()
			nextExpire = time.Time{}

			l, err := bstore.QueryTx[store.PushSubscription](tx).List()
			if err != nil {
				return fmt.Errorf("listing push subscriptions: %v", err)
			}
			for _, sub := range l {
				var reason string
				if !now.Before(sub.Expires) {
					reason = "expired"
				} else if string(sub.PasswordFingerprint) != string(fp) {
					// Credentials revoked. ../rfc/8620:3692
					reason = "password changed"
				} else if !loginAddressValid(sub.LoginAddress, acc.Name) {
					reason = "login address no longer valid"
				}
				if reason != "" {
					log.Info("removing push subscription", slog.Int64("pushsubscription", sub.ID), slog.String("reason", reason))
					if err := tx.Delete(&sub); err != nil {
						return fmt.Errorf("removing push subscription: %v", err)
					}
					continue
				}
				all = append(all, sub)
				if nextExpire.IsZero() || sub.Expires.Before(nextExpire) {
					nextExpire = sub.Expires
				}
			}
			return nil
		})
		if err != nil {
			panic(fmt.Errorf("loading push subscriptions: %w", err))
		}

		seen := map[int64]bool{}
		for _, sub := range all {
			if !sub.Verified {
				continue
			}
			seen[sub.ID] = true
			if s, ok := subs[sub.ID]; ok {
				s.sub = sub
			} else {
				// Newly verified, only changes from now on are sent.
				subs[sub.ID] = &subscriber{sub: sub, sent: current}
			}
		}
		for id := range subs {
			if !seen[id] {
				delete(subs, id)
			}
		}
		return len(all) > 0
	}

	// remove removes a subscription from the database, e.g. when the push service
	// says it is gone.
	remove := func(id int64) {
		err := acc.DB.Write(context.Background(), func(tx *bstore.Tx) error {
			err := tx.Delete(&store.PushSubscription{ID: id})
			if err == bstore.ErrAbsent {
				err = nil
			}
			return err
		})
		log.Check(err, "removing push subscription", slog.Int64("pushsubscription", id))
		delete(subs, id)
	}

	// send sends state changes to subscribers, if they are not in a backoff period.
	send := func() {
		if conf, _ := acc.Conf(); conf.LoginDisabled != "" {
			// Credentials can't be used now, don't send anything.
			return
		}
		now := time.Now()
		// Whether messages added since an EmailDelivery state are worth a notification,
		// cached per state.
		notifiableCache := map[string]bool{}
		notifiable := func(state string) bool {
			if v, ok := notifiableCache[state]; ok {
				return v
			}
			since, _ := parseState(state)
			v, err := newNotifiableMessage(context.Background(), acc, since)
			log.Check(err, "checking for new messages to notify about")
			notifiableCache[state] = v
			return v
		}
		for _, id := range slices.Sorted(maps.Keys(subs)) {
			s := subs[id]
			if now.Before(s.nextTry) {
				continue
			}
			var types map[string]bool
			if s.sub.Types != nil {
				types = map[string]bool{}
				for _, t := range s.sub.Types {
					types[t] = true
				}
			}
			changed := current.changed(s.sent, types)
			if len(changed) == 0 {
				continue
			}

			payload, err := json.Marshal(jmap.StateChange{
				Type:    "StateChange",
				Changed: map[string]map[string]string{accountID(p.accName): changed},
			})
			if err != nil {
				panic(fmt.Errorf("marshal state change: %v", err))
			}
			// Messages that clients notify about are pushed with high urgency, so push
			// services wake up idle devices (e.g. FCM high priority on Android) to show a
			// notification. Also for subscriptions without EmailDelivery: many clients only
			// subscribe to Email and Mailbox, and would otherwise only learn of new messages
			// once the device becomes active. Other changes, including new drafts and sent
			// messages saved by clients, are normal urgency: push services can deprioritize
			// apps that are woken up with high priority without showing a notification.
			// ../rfc/8030:705
			urgency := "normal"
			if current["EmailDelivery"] != s.sent["EmailDelivery"] && notifiable(s.sent["EmailDelivery"]) {
				urgency = "high"
			}
			ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
			result, retryAfter := sendPush(ctx, log, s.sub, payload, pushTTL, urgency)
			cancel()
			switch result {
			case pushOK:
				s.sent = maps.Clone(current)
				s.backoff = 0
			case pushGone:
				log.Info("push service says subscription is gone, removing", slog.Int64("pushsubscription", id))
				remove(id)
			default:
				s.backoff = min(max(2*s.backoff, pushBackoffMin, retryAfter), pushBackoffMax)
				s.nextTry = time.Now().Add(s.backoff)
				log.Debug("push failed, backing off", slog.Int64("pushsubscription", id), slog.Duration("backoff", s.backoff))
			}
		}
	}

	// pending returns the earliest time a subscriber with unsent changes can be
	// tried again, for subscribers in backoff.
	pending := func() time.Time {
		var t time.Time
		for _, s := range subs {
			if s.nextTry.IsZero() || len(current.changed(s.sent, nil)) == 0 {
				continue
			}
			if t.IsZero() || s.nextTry.Before(t) {
				t = s.nextTry
			}
		}
		return t
	}

	var coalesceAt time.Time
	if !load() {
		// Subscriptions may have been removed meanwhile.
		if p.exitIfIdle() {
			return
		}
	}

	for {
		// Determine when we need to wake up.
		next := coalesceAt
		for _, t := range []time.Time{pending(), nextExpire} {
			if !t.IsZero() && (next.IsZero() || t.Before(next)) {
				next = t
			}
		}
		var timer *time.Timer
		var timerc <-chan time.Time
		if !next.IsZero() {
			timer = time.NewTimer(max(time.Until(next), 0))
			timerc = timer.C
		}

		select {
		case <-shutdown:
			return
		case <-p.quit:
			return

		case <-comm.Pending:
			_, changes := comm.Get()
			for _, c := range changes {
				if removal, ok := c.(store.ChangeRemoveUIDs); ok {
					comm.RemovalSeen(removal)
				}
			}
			if coalesceAt.IsZero() {
				coalesceAt = time.Now().Add(pushCoalesce)
			}

		case <-p.changed:
			if !load() && p.exitIfIdle() {
				return
			}

		case <-timerc:
			coalesceAt = time.Time{}
			if !load() && p.exitIfIdle() {
				return
			}
			send()
		}
		if timer != nil {
			timer.Stop()
		}
	}
}

// exitIfIdle unregisters the pusher if no change notification is pending, and
// returns whether the pusher should stop. Subscriptions created after this check
// start a new pusher.
func (p *pusher) exitIfIdle() bool {
	pushers.Lock()
	defer pushers.Unlock()
	if len(p.changed) > 0 {
		return false
	}
	delete(pushers.m, p.accName)
	return true
}

// loginAddressValid returns whether the address still belongs to the account.
func loginAddressValid(addr, accName string) bool {
	a, err := smtp.ParseAddress(addr)
	if err != nil {
		return false
	}
	name, _, _, _, err := mox.LookupAddress(a.Localpart, a.Domain, false, false, false)
	return err == nil && name == accName
}

// newNotifiableMessage returns whether a message was added after modseq since,
// that clients would notify the user about: not read, not a draft, and not in a
// Junk, Sent, Drafts or Trash mailbox. Messages added by clients, e.g. drafts and
// copies of sent messages, typically don't need a notification.
func newNotifiableMessage(ctx context.Context, acc *store.Account, since store.ModSeq) (bool, error) {
	var r bool
	err := acc.DB.Read(ctx, func(tx *bstore.Tx) error {
		skip := map[int64]bool{}
		err := bstore.QueryTx[store.Mailbox](tx).FilterEqual("Expunged", false).ForEach(func(mb store.Mailbox) error {
			if mb.Junk || mb.Sent || mb.Draft || mb.Trash {
				skip[mb.ID] = true
			}
			return nil
		})
		if err != nil {
			return fmt.Errorf("listing mailboxes: %v", err)
		}
		q := bstore.QueryTx[store.Message](tx)
		q.FilterGreater("CreateSeq", since)
		q.FilterEqual("Expunged", false)
		q.FilterFn(func(m store.Message) bool {
			return !m.Seen && !m.Draft && !skip[m.MailboxID]
		})
		r, err = q.Exists()
		return err
	})
	return r, err
}
