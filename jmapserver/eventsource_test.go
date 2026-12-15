package jmapserver

import (
	"bufio"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"xmjl.nl/bstore"

	"github.com/mjl-/mox/jmap"
	"github.com/mjl-/mox/store"
)

type testEvent struct {
	name, id, data string
}

// testEventSource is a connection to an event source, with a goroutine reading
// events.
type testEventSource struct {
	t      *testing.T
	resp   *http.Response
	events chan testEvent // Closed when the connection is closed.
}

func newTestEventSource(t *testing.T, baseURL, params, lastEventID string) *testEventSource {
	t.Helper()
	req, err := http.NewRequest("GET", baseURL+"/eventsource/?"+params, nil)
	tcheckf(t, err, "new request")
	req.SetBasicAuth("mjl@mox.example", password)
	if lastEventID != "" {
		req.Header.Set("Last-Event-ID", lastEventID)
	}
	resp, err := http.DefaultClient.Do(req)
	tcheckf(t, err, "event source request")
	tcompare(t, resp.StatusCode, http.StatusOK)
	tcompare(t, resp.Header.Get("Content-Type"), "text/event-stream")

	es := &testEventSource{t, resp, make(chan testEvent, 10)}
	go func() {
		defer close(es.events)
		br := bufio.NewReader(resp.Body)
		var ev testEvent
		for {
			line, err := br.ReadString('\n')
			if err != nil {
				return
			}
			line = strings.TrimSuffix(line, "\n")
			switch {
			case line == "":
				if ev.name != "" {
					es.events <- ev
				}
				ev = testEvent{}
			case strings.HasPrefix(line, ":"):
				// Comment.
			case strings.HasPrefix(line, "event: "):
				ev.name = line[len("event: "):]
			case strings.HasPrefix(line, "id: "):
				ev.id = line[len("id: "):]
			case strings.HasPrefix(line, "data: "):
				ev.data = line[len("data: "):]
			default:
				panic("unexpected line " + line)
			}
		}
	}()
	return es
}

func (es *testEventSource) close() {
	err := es.resp.Body.Close()
	tcheckf(es.t, err, "close event source")
}

// expectState waits for a state event with the expected changed types and states,
// returning the event id.
func (es *testEventSource) expectState(exp map[string]string) string {
	es.t.Helper()
	select {
	case ev, ok := <-es.events:
		if !ok {
			es.t.Fatalf("event source closed, expected state event")
		}
		tcompare(es.t, ev.name, "state")
		var sc jmap.StateChange
		err := json.Unmarshal([]byte(ev.data), &sc)
		tcheckf(es.t, err, "parse state change")
		tcompare(es.t, sc, jmap.StateChange{Type: "StateChange", Changed: map[string]map[string]string{accountID("mjl"): exp}})
		return ev.id
	case <-time.After(5 * time.Second):
		es.t.Fatalf("timeout waiting for state event")
	}
	return ""
}

// expectNone checks that no event arrives within a short time.
func (es *testEventSource) expectNone() {
	es.t.Helper()
	select {
	case ev, ok := <-es.events:
		if ok {
			es.t.Fatalf("unexpected event %#v", ev)
		}
		es.t.Fatalf("unexpected close of event source")
	case <-time.After(20 * eventSourceCoalesce):
	}
}

// expectClosed checks the server ends the response.
func (es *testEventSource) expectClosed() {
	es.t.Helper()
	select {
	case ev, ok := <-es.events:
		if ok {
			es.t.Fatalf("unexpected event %#v, expected close", ev)
		}
	case <-time.After(5 * time.Second):
		es.t.Fatalf("timeout waiting for close")
	}
}

func TestEventSource(t *testing.T) {
	defer testSetup(t)()

	origCoalesce, origPingMin := eventSourceCoalesce, eventSourcePingMin
	eventSourceCoalesce = 10 * time.Millisecond
	eventSourcePingMin = 1
	defer func() {
		eventSourceCoalesce, eventSourcePingMin = origCoalesce, origPingMin
	}()

	s := NewServer(100*1024, "/jmap/", false).(server)
	hs := httptest.NewServer(s)
	defer hs.Close()

	acc, err := store.OpenAccount(pkglog, "mjl", false)
	tcheckf(t, err, "open account")
	defer func() {
		err := acc.Close()
		tcheckf(t, err, "close account")
	}()

	states := func() pushStates {
		t.Helper()
		var ps pushStates
		err := acc.DB.Read(ctxbg, func(tx *bstore.Tx) error {
			ps = xpushStates(tx, acc)
			return nil
		})
		tcheckf(t, err, "read states")
		return ps
	}

	// Bad requests.
	testStatus := func(method, params string, expStatus int) {
		t.Helper()
		req, err := http.NewRequest(method, hs.URL+"/eventsource/?"+params, nil)
		tcheckf(t, err, "new request")
		req.SetBasicAuth("mjl@mox.example", password)
		resp, err := http.DefaultClient.Do(req)
		tcheckf(t, err, "request")
		_, err = io.Copy(io.Discard, resp.Body)
		tcheckf(t, err, "read body")
		resp.Body.Close()
		tcompare(t, resp.StatusCode, expStatus)
	}
	testStatus("POST", "types=*&closeafter=no&ping=0", http.StatusMethodNotAllowed)
	testStatus("GET", "closeafter=no&ping=0", http.StatusBadRequest)
	testStatus("GET", "types=*&closeafter=bogus&ping=0", http.StatusBadRequest)
	testStatus("GET", "types=*&closeafter=no&ping=-1", http.StatusBadRequest)
	testStatus("GET", "types=*&closeafter=no&ping=x", http.StatusBadRequest)

	// Too many connections.
	for range maxEventSourceConnections {
		eventSourceLimiter.acquire("mjl")
	}
	testStatus("GET", "types=*&closeafter=no&ping=0", http.StatusTooManyRequests)
	for range maxEventSourceConnections {
		eventSourceLimiter.release("mjl")
	}

	// All types except Quota: message removals lower the used size when the
	// message is erased in the background, so the timing of Quota changes is not
	// predictable here. Quota is tested in TestQuota.
	const allTypes = "types=Mailbox,Email,Thread,EmailDelivery"
	allTypesMap := map[string]bool{"Mailbox": true, "Email": true, "Thread": true, "EmailDelivery": true}

	all := newTestEventSource(t, hs.URL, allTypes+"&closeafter=no&ping=0", "")
	defer all.close()
	delivery := newTestEventSource(t, hs.URL, "types=EmailDelivery,Bogus&closeafter=no&ping=0", "")
	defer delivery.close()
	all.expectNone()
	delivery.expectNone()
	ps0 := states()

	// New message changes all types.
	m := tdeliver(t, acc, "Inbox", store.Flags{})
	ps1 := states()
	id1 := all.expectState(map[string]string(ps1.changed(ps0, allTypesMap)))
	tcompare(t, id1, ps1.eventID())
	delivery.expectState(map[string]string{"EmailDelivery": ps1["EmailDelivery"]})

	// Flag change, no new delivery.
	testXOps.MessageFlagsAdd(ctxbg, pkglog, acc, []int64{m.ID}, []string{`\Seen`})
	ps2 := states()
	all.expectState(map[string]string{"Mailbox": ps2["Mailbox"], "Email": ps2["Email"], "Thread": ps2["Thread"]})
	delivery.expectNone()

	// Close after state.
	once := newTestEventSource(t, hs.URL, "types=Email&closeafter=state&ping=0", "")
	once.expectNone()
	testXOps.MessageDelete(ctxbg, pkglog, acc, []int64{m.ID})
	ps3 := states()
	once.expectState(map[string]string{"Email": ps3["Email"]})
	once.expectClosed()
	once.close()
	// Removal changes the delivery state too, because the latest message is gone.
	all.expectState(map[string]string(ps3.changed(ps2, allTypesMap)))
	delivery.expectState(map[string]string{"EmailDelivery": ps0["EmailDelivery"]})

	// Reconnect with Last-Event-ID, missed changes are sent immediately.
	missed := newTestEventSource(t, hs.URL, allTypes+"&closeafter=no&ping=0", id1)
	missed.expectState(map[string]string(ps3.changed(ps1, allTypesMap)))
	missed.close()
	// With current id, nothing to send.
	current := newTestEventSource(t, hs.URL, allTypes+"&closeafter=state&ping=0", ps3.eventID())
	current.expectNone()
	current.close()
	// Invalid ids are ignored.
	bogus := newTestEventSource(t, hs.URL, allTypes+"&closeafter=state&ping=0", "x1.y2")
	bogus.expectNone()
	bogus.close()

	// Pings, interval is clamped to the minimum (lowered for the test).
	ping := newTestEventSource(t, hs.URL, "types=Email&closeafter=no&ping=1", "")
	defer ping.close()
	select {
	case ev := <-ping.events:
		tcompare(t, ev, testEvent{name: "ping", data: `{"interval":1}`})
	case <-time.After(5 * time.Second):
		t.Fatalf("timeout waiting for ping")
	}
}

func TestEventID(t *testing.T) {
	ps := pushStates{"Mailbox": "5", "Email": "9", "Thread": "9", "EmailDelivery": "8", "Quota": "1234-0"}
	tcompare(t, ps.eventID(), "m5.e9.t9.d8.q1234-0")
	xps, ok := parseEventID("m5.e9.t9.d8.q1234-0")
	tcompare(t, ok, true)
	tcompare(t, xps, ps)
	for _, s := range []string{"", "m5.e9.t9.d8", "m5.e9.t9.d8.q1-0.x1", "m5.e9.t9.d08.q1-0", "m5..e9.t9.d8.q1-0", "m5.e9.t9.dx.q1-0", "m5.e9.t9.d8.q1", "m5.e9.t9.d8.q01-0", "m5.e9.t9.d8.q1-"} {
		_, ok := parseEventID(s)
		tcompare(t, ok, false)
	}
}
