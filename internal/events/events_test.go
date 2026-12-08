package events

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"
)

type core struct {
	mu     sync.Mutex
	status int
	got    []Event
	auth   []string
}

func (c *core) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if r.URL.Path != "/api/v1/events" || r.Method != http.MethodPost || r.Header.Get("Content-Type") != "application/json" {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	var ev Event
	_ = json.NewDecoder(r.Body).Decode(&ev)
	c.auth = append(c.auth, r.Header.Get("Authorization"))
	if c.status != 0 && c.status != http.StatusUnprocessableEntity {
		w.WriteHeader(c.status)
		return
	}
	c.got = append(c.got, ev)
	if c.status != 0 {
		w.WriteHeader(c.status)
		return
	}
	w.WriteHeader(http.StatusAccepted)
}

func TestSeverities(t *testing.T) {
	if len(All) != 9 || len(Severity) != len(All) {
		t.Fatalf("all = %d, severity = %d", len(All), len(Severity))
	}
	want := map[string]string{
		PortInUse: Critical, IPConflict: Critical, Unsynced: Critical,
		SourceUnreachable: Warning, OffsetHigh: Warning,
		Synced: Info, SourceReachable: Info, OffsetOK: Info, Serving: Info,
	}
	for typ, sev := range want {
		if Severity[typ] != sev {
			t.Errorf("%s = %s, want %s", typ, Severity[typ], sev)
		}
	}
}

func TestSenderDelivers(t *testing.T) {
	c := &core{}
	srv := httptest.NewServer(c)
	defer srv.Close()
	s := NewSender(srv.URL+"/", "tok-0123456789abcdef0123456789abcdef")
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	s.Send(Unsynced, "Zeit nicht synchron", "Keine Quelle erreichbar.", map[string]any{"ip": "192.0.2.123"})
	s.Send(Synced, "Zeit synchron", "", nil)
	s.Deliver(context.Background())
	if s.Pending() != 0 || len(c.got) != 2 {
		t.Fatalf("pending = %d, got = %d", s.Pending(), len(c.got))
	}
	ev := c.got[0]
	if ev.Type != Unsynced || ev.Severity != Critical || ev.OccurredAt != "2026-12-08T10:00:00Z" ||
		ev.Data["ip"] != "192.0.2.123" || c.auth[0] != "Bearer tok-0123456789abcdef0123456789abcdef" {
		t.Fatalf("event = %+v auth = %v", ev, c.auth)
	}
	if c.got[1].Data == nil || c.got[1].Severity != Info {
		t.Fatalf("second = %+v", c.got[1])
	}
}

func TestSenderRetriesAndDrops(t *testing.T) {
	c := &core{status: http.StatusServiceUnavailable}
	srv := httptest.NewServer(c)
	defer srv.Close()
	s := NewSender(srv.URL, "tok")
	now := time.Date(2026, 12, 8, 10, 0, 0, 0, time.UTC)
	s.now = func() time.Time { return now }

	s.Send(PortInUse, "Port belegt", "", nil)
	s.Send(Serving, "Server aktiv", "", nil)
	s.Deliver(context.Background())
	if s.Pending() != 2 || len(c.auth) != 1 {
		t.Fatalf("after 503: pending = %d, attempts = %d", s.Pending(), len(c.auth))
	}

	// Core rejects with 422: the event is dropped, the next one is tried.
	c.mu.Lock()
	c.status = http.StatusUnprocessableEntity
	c.mu.Unlock()
	s.Deliver(context.Background())
	if s.Pending() != 0 || len(c.got) != 2 {
		t.Fatalf("after 422: pending = %d, got = %d", s.Pending(), len(c.got))
	}

	// Older than one hour: dropped without a request.
	c.mu.Lock()
	c.status = http.StatusServiceUnavailable
	c.mu.Unlock()
	s.Send(OffsetHigh, "Abweichung hoch", "", nil)
	now = now.Add(61 * time.Minute)
	attempts := len(c.auth)
	s.Deliver(context.Background())
	if s.Pending() != 0 || len(c.auth) != attempts {
		t.Fatalf("expired: pending = %d, attempts = %d", s.Pending(), len(c.auth)-attempts)
	}
}

func TestSenderUnreachable(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	url := srv.URL
	srv.Close()
	s := NewSender(url, "tok")
	s.Send(Synced, "x", "", nil)
	s.Deliver(context.Background())
	if s.Pending() != 1 {
		t.Fatalf("pending = %d", s.Pending())
	}
}

func TestQueueLimit(t *testing.T) {
	s := NewSender("http://192.0.2.1", "tok")
	for i := 0; i < maxQueue+10; i++ {
		s.Send(Synced, "x", "", nil)
	}
	if s.Pending() != maxQueue {
		t.Fatalf("pending = %d", s.Pending())
	}
}
