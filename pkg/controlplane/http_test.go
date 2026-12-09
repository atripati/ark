package controlplane

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// newTestServer returns an httptest server wrapping a fresh control-plane server, plus the server
// (to read status) and a client pointed at it.
func newTestServer(t *testing.T) (*Server, *httptest.Server, *Client) {
	t.Helper()
	srv := NewServer("test-1.0")
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(ts.Close)
	// httptest URL is http://127.0.0.1:PORT — the client wants host:port.
	addr := strings.TrimPrefix(ts.URL, "http://")
	return srv, ts, NewClient(addr)
}

func TestHTTPStatus(t *testing.T) {
	_, ts, _ := newTestServer(t)
	resp, err := http.Get(ts.URL + "/v1/status")
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status code = %d, want 200", resp.StatusCode)
	}
}

func TestHTTPRegisterThenActive(t *testing.T) {
	srv, _, c := newTestServer(t)
	ctx := context.Background()
	sid, err := c.RegisterSession(ctx, "agentco", map[string]string{"env": "test"})
	if err != nil || sid == "" {
		t.Fatalf("register: id=%q err=%v", sid, err)
	}
	if srv.status().ActiveSessions != 1 {
		t.Fatalf("active sessions = %d, want 1", srv.status().ActiveSessions)
	}
}

func TestHTTPPublishThenEventsCount(t *testing.T) {
	srv, _, c := newTestServer(t)
	ctx := context.Background()
	sid, _ := c.RegisterSession(ctx, "x", nil)
	acc, dup, err := c.PublishEvents(ctx, sid, []ReportedEvent{
		{EventID: "e1", Kind: KindAgentObserved, DisplayName: "Triage Agent"},
		{EventID: "e2", Kind: KindHandoffObserved, DisplayName: "Triage Agent"},
		{EventID: "e3", Kind: KindToolCallObserved, DisplayName: "Seat Booking Agent", Tool: "update_seat"},
	})
	if err != nil || acc != 3 || dup != 0 {
		t.Fatalf("publish: accepted=%d duplicate=%d err=%v", acc, dup, err)
	}
	if got := srv.status().Events; got != 3 {
		t.Fatalf("events = %d, want 3", got)
	}
}

func TestHTTPDuplicateEventIDNotCountedTwice(t *testing.T) {
	srv, _, c := newTestServer(t)
	ctx := context.Background()
	sid, _ := c.RegisterSession(ctx, "x", nil)
	c.PublishEvents(ctx, sid, []ReportedEvent{{EventID: "e1", Kind: KindAgentObserved}})
	acc, dup, _ := c.PublishEvents(ctx, sid, []ReportedEvent{{EventID: "e1", Kind: KindAgentObserved}})
	if acc != 0 || dup != 1 {
		t.Fatalf("retry: accepted=%d duplicate=%d, want 0/1", acc, dup)
	}
	if got := srv.status().Events; got != 1 {
		t.Fatalf("events = %d, want 1 after duplicate submit", got)
	}
}

func TestHTTPEndSessionInactiveEventsPreserved(t *testing.T) {
	srv, _, c := newTestServer(t)
	ctx := context.Background()
	sid, _ := c.RegisterSession(ctx, "x", nil)
	c.PublishEvents(ctx, sid, []ReportedEvent{{EventID: "e1", Kind: KindAgentObserved}})
	if err := c.EndSession(ctx, sid); err != nil {
		t.Fatal(err)
	}
	st := srv.status()
	if st.ActiveSessions != 0 {
		t.Fatalf("active = %d, want 0 after end", st.ActiveSessions)
	}
	if st.Events != 1 {
		t.Fatalf("events = %d, want 1 (preserved after end)", st.Events)
	}
}

// postRaw posts an exact body and returns the status code, without going through the typed client.
func postRaw(t *testing.T, url, body string) int {
	t.Helper()
	resp, err := http.Post(url, "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	return resp.StatusCode
}

func TestHTTPMalformedJSONIs400AndDoesNotCount(t *testing.T) {
	srv, ts, _ := newTestServer(t)
	if code := postRaw(t, ts.URL+"/v1/sessions", "{ this is not json"); code != http.StatusBadRequest {
		t.Fatalf("malformed body code = %d, want 400", code)
	}
	if s := srv.status(); s.ActiveSessions != 0 || s.Events != 0 {
		t.Fatalf("malformed request must not change state: %+v", s)
	}
}

func TestHTTPForbiddenAuthorityFieldsRejected(t *testing.T) {
	srv, ts, c := newTestServer(t)
	sid, _ := c.RegisterSession(context.Background(), "x", nil)

	// Every one of these attempts to smuggle an ARK-derived authority field. Strict decoding
	// rejects them all with 400 because these fields do not exist on the ingestion schema.
	forbidden := []string{
		`{"events":[{"event_id":"e","kind":"agent_observed","provenance":"DERIVED"}]}`,
		`{"events":[{"event_id":"e","kind":"agent_observed","origin":"DERIVED"}]}`,
		`{"events":[{"event_id":"e","kind":"agent_observed","verdict":"ALLOW"}]}`,
		`{"events":[{"event_id":"e","kind":"agent_observed","executed":true}]}`,
		`{"events":[{"event_id":"e","kind":"agent_observed","authorization_state":"CONSUMED"}]}`,
		`{"events":[{"event_id":"e","kind":"agent_observed","evidence_trust":"TRUSTED_PROVIDER"}]}`,
		`{"events":[{"event_id":"e","kind":"ark_reject"}]}`, // authoritative kind is not observational
	}
	for _, body := range forbidden {
		code := postRaw(t, ts.URL+"/v1/sessions/"+sid+"/events", body)
		if code != http.StatusBadRequest {
			t.Fatalf("forbidden body %q: code = %d, want 400", body, code)
		}
	}
	if srv.status().Events != 0 {
		t.Fatalf("no forbidden request may increment events; got %d", srv.status().Events)
	}
}

func TestHTTPInvalidKindIs400(t *testing.T) {
	_, ts, c := newTestServer(t)
	sid, _ := c.RegisterSession(context.Background(), "x", nil)
	code := postRaw(t, ts.URL+"/v1/sessions/"+sid+"/events",
		`{"events":[{"event_id":"e","kind":"tool_call_observed"},{"event_id":"f","kind":"nonsense"}]}`)
	if code != http.StatusBadRequest {
		t.Fatalf("invalid kind code = %d, want 400", code)
	}
}

func TestHTTPUnknownSessionIs404(t *testing.T) {
	_, ts, _ := newTestServer(t)
	code := postRaw(t, ts.URL+"/v1/sessions/does-not-exist/events",
		`{"events":[{"event_id":"e","kind":"agent_observed"}]}`)
	if code != http.StatusNotFound {
		t.Fatalf("unknown session code = %d, want 404", code)
	}
}

func TestHTTPMethodNotAllowed(t *testing.T) {
	_, ts, _ := newTestServer(t)
	// POST to a GET-only route.
	if code := postRaw(t, ts.URL+"/v1/status", ""); code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /v1/status code = %d, want 405", code)
	}
	// GET a POST-only route.
	resp, err := http.Get(ts.URL + "/v1/sessions")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Fatalf("GET /v1/sessions code = %d, want 405", resp.StatusCode)
	}
}

func TestHTTPBodyTooLargeIs413(t *testing.T) {
	srv, ts, _ := newTestServer(t)
	srv.maxBody = 64 // shrink the limit for the test
	big := `{"source":"` + strings.Repeat("A", 200) + `"}`
	if code := postRaw(t, ts.URL+"/v1/sessions", big); code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversized body code = %d, want 413", code)
	}
}

func TestHTTPHeartbeatUnknownIs404(t *testing.T) {
	_, ts, _ := newTestServer(t)
	if code := postRaw(t, ts.URL+"/v1/sessions/nope/heartbeat", ""); code != http.StatusNotFound {
		t.Fatalf("heartbeat unknown session code = %d, want 404", code)
	}
}
