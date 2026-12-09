package controlreport

import (
	"encoding/json"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakePlane is a minimal stand-in for the control plane that records what it was sent.
type fakePlane struct {
	mu       sync.Mutex
	paths    []string
	auth     map[string]string // path -> Authorization header
	sessions int
	handler  func(w http.ResponseWriter, r *http.Request) bool // return true if it handled the request
}

func (f *fakePlane) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	f.paths = append(f.paths, r.URL.Path)
	if f.auth == nil {
		f.auth = map[string]string{}
	}
	f.auth[r.URL.Path] = r.Header.Get("Authorization")
	h := f.handler
	f.mu.Unlock()
	if h != nil && h(w, r) {
		return
	}
	if r.URL.Path == "/v1/sessions" {
		f.mu.Lock()
		f.sessions++
		id := "s" + string(rune('0'+f.sessions))
		f.mu.Unlock()
		_ = json.NewEncoder(w).Encode(map[string]string{"session_id": id})
		return
	}
	_, _ = w.Write([]byte(`{"status":"ok"}`))
}

func (f *fakePlane) seen() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.paths...)
}

func addrOf(ts *httptest.Server) string { return strings.TrimPrefix(ts.URL, "http://") }

func TestNilReporterIsSafe(t *testing.T) {
	var r *Reporter
	r.StartTask()
	r.Event(Event{EventID: "e"})
	r.Decision(Decision{DecisionID: "d"})
	r.CompleteTask("completed", false, 0)
	if st := r.Close(time.Second); st.Enabled || st.Sent != 0 || st.Dropped != 0 {
		t.Fatalf("nil reporter must report nothing, got %+v", st)
	}
}

func TestOffByDefault(t *testing.T) {
	t.Setenv(EnvAddr, "")
	if r := FromEnv(Config{}); r != nil {
		t.Fatal("reporting must be off unless " + EnvAddr + " is set")
	}
}

func TestInvalidAddrDisablesReportingAndSaysSo(t *testing.T) {
	r := New(Config{Addr: "not-an-address"})
	r.StartTask() // must not panic or block
	st := r.Close(time.Second)
	if st.Enabled || st.Complete || st.Error == "" {
		t.Fatalf("want disabled with an explanation, got %+v", st)
	}
}

func TestDeliversInOrderWithTokenOnlyWhereRequired(t *testing.T) {
	fp := &fakePlane{}
	ts := httptest.NewServer(fp)
	defer ts.Close()

	r := New(Config{Addr: addrOf(ts), Token: "tok", TaskID: "task/1", AgentID: "a1"})
	r.StartTask()
	r.Event(Event{EventID: "e1", Kind: "tool_call_observed"})
	r.Decision(Decision{DecisionID: "d1", Verdict: "ALLOW"})
	r.CompleteTask("completed", false, 0.5)
	st := r.Close(5 * time.Second)

	if !st.Enabled || !st.Complete || st.Sent != 4 || st.Dropped != 0 || st.Error != "" {
		t.Fatalf("want 4 sent and complete, got %+v", st)
	}
	want := []string{"/v1/sessions", "/v1/sessions/s1/tasks", "/v1/sessions/s1/events",
		"/v1/sessions/s1/decisions", "/v1/sessions/s1/tasks/task%2F1/complete", "/v1/sessions/s1/end"}
	got := fp.seen()
	if len(got) != len(want) {
		t.Fatalf("requests: got %v want %v", got, want)
	}
	for i := range want {
		// r.URL.Path is decoded; compare against the decoded form of the expectation.
		w := strings.ReplaceAll(want[i], "%2F", "/")
		if got[i] != w {
			t.Fatalf("request %d: got %s want %s", i, got[i], w)
		}
	}
	if fp.auth["/v1/sessions/s1/decisions"] != "Bearer tok" || fp.auth["/v1/sessions/s1/tasks"] != "Bearer tok" {
		t.Fatalf("authoritative records must carry the token: %v", fp.auth)
	}
	if fp.auth["/v1/sessions/s1/events"] != "" {
		t.Fatalf("untrusted observations must not carry the control token: %v", fp.auth)
	}
}

func TestDecisionAgentOverrideDoesNotBorrowSessionName(t *testing.T) {
	var body atomic.Value
	fp := &fakePlane{handler: func(w http.ResponseWriter, r *http.Request) bool {
		if strings.HasSuffix(r.URL.Path, "/decisions") {
			var m map[string][]map[string]any
			_ = json.NewDecoder(r.Body).Decode(&m)
			body.Store(m["decisions"][0])
		}
		return false
	}}
	ts := httptest.NewServer(fp)
	defer ts.Close()
	r := New(Config{Addr: addrOf(ts), Token: "tok", AgentID: "planner", AgentName: "Planner"})
	r.Decision(Decision{DecisionID: "d1", Verdict: "REJECT", AgentID: "booker"})
	r.Close(5 * time.Second)
	d := body.Load().(map[string]any)
	if d["agent_id"] != "booker" || d["display_name"] != "" {
		t.Fatalf("want agent booker with no borrowed name, got %v / %v", d["agent_id"], d["display_name"])
	}
}

func TestMissingTokenDropsAuthoritativeRecordsButSendsObservations(t *testing.T) {
	fp := &fakePlane{}
	ts := httptest.NewServer(fp)
	defer ts.Close()

	r := New(Config{Addr: addrOf(ts), TaskID: "t"})
	r.StartTask()
	r.Decision(Decision{DecisionID: "d1", Verdict: "ALLOW"})
	r.Event(Event{EventID: "e1", Kind: "tool_call_observed"})
	r.CompleteTask("completed", false, 0)
	st := r.Close(5 * time.Second)

	if st.Sent != 1 || st.Dropped != 3 || st.Complete {
		t.Fatalf("want 1 sent, 3 dropped, incomplete; got %+v", st)
	}
	if !strings.Contains(st.Error, EnvToken) {
		t.Fatalf("the account must say the token is missing, got %q", st.Error)
	}
	for _, p := range fp.seen() {
		if strings.HasSuffix(p, "/decisions") || strings.Contains(p, "/tasks") {
			t.Fatalf("no authoritative request may be attempted without a token, saw %s", p)
		}
	}
}

// The property the supervision path depends on: with the control plane unreachable, every call
// returns immediately and the loss is counted.
func TestUnreachableServerNeverBlocksAndCountsDrops(t *testing.T) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	addr := l.Addr().String()
	l.Close() // nothing listens here now

	r := New(Config{Addr: addr, Token: "tok", TaskID: "t", CallTimeout: 200 * time.Millisecond})
	start := time.Now()
	r.StartTask()
	for i := 0; i < 500; i++ {
		r.Decision(Decision{DecisionID: "d", Verdict: "REJECT"})
	}
	r.CompleteTask("failed", false, 0)
	if el := time.Since(start); el > 250*time.Millisecond {
		t.Fatalf("enqueueing 502 records took %v; the supervision path must not wait on the network", el)
	}
	st := r.Close(3 * time.Second)
	if st.Sent != 0 || st.Dropped != 502 || st.Complete || st.Error == "" {
		t.Fatalf("want 0 sent, 502 dropped with an error, got %+v", st)
	}
}

// A server that accepts connections but never answers must not hold finish beyond the bound.
func TestHungServerIsBounded(t *testing.T) {
	release := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	}))
	defer ts.Close()
	defer close(release)

	r := New(Config{Addr: addrOf(ts), Token: "tok", TaskID: "t", CallTimeout: 150 * time.Millisecond})
	start := time.Now()
	r.StartTask()
	r.Decision(Decision{DecisionID: "d1", Verdict: "ALLOW"})
	if el := time.Since(start); el > 100*time.Millisecond {
		t.Fatalf("enqueue blocked for %v", el)
	}
	st := r.Close(300 * time.Millisecond)
	if el := time.Since(start); el > 2*time.Second {
		t.Fatalf("Close took %v against a hung server", el)
	}
	if st.Sent != 0 || st.Dropped != 2 || st.Complete {
		t.Fatalf("want everything dropped, got %+v", st)
	}
}

func TestFullQueueDropsInsteadOfBlocking(t *testing.T) {
	gate := make(chan struct{})
	ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-gate
		if r.URL.Path == "/v1/sessions" {
			_, _ = w.Write([]byte(`{"session_id":"s1"}`))
			return
		}
		_, _ = w.Write([]byte(`{}`))
	}))
	defer ts.Close()

	r := New(Config{Addr: addrOf(ts), Token: "tok", TaskID: "t", QueueSize: 4, CallTimeout: 5 * time.Second})
	start := time.Now()
	for i := 0; i < 100; i++ {
		r.Event(Event{EventID: "e", Kind: "tool_call_observed"})
	}
	if el := time.Since(start); el > 200*time.Millisecond {
		t.Fatalf("enqueue against a full queue took %v", el)
	}
	close(gate)
	st := r.Close(5 * time.Second)
	if st.Sent+st.Dropped != 100 {
		t.Fatalf("every record must be accounted for: %+v", st)
	}
	if st.Dropped < 90 || st.Sent == 0 || st.Complete {
		t.Fatalf("want most dropped by the bounded queue and the rest sent, got %+v", st)
	}
}

// A control plane that restarted without durable storage answers 404 for the old session. The
// reporter registers again so later records still arrive; the one that hit the 404 is counted lost.
func TestReRegistersAfterServerForgetsSession(t *testing.T) {
	var forget atomic.Bool
	fp := &fakePlane{}
	fp.handler = func(w http.ResponseWriter, r *http.Request) bool {
		if forget.Load() && strings.HasPrefix(r.URL.Path, "/v1/sessions/s1/") {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"error":"session not found"}`))
			return true
		}
		return false
	}
	ts := httptest.NewServer(fp)
	defer ts.Close()

	r := New(Config{Addr: addrOf(ts), Token: "tok", TaskID: "t", Backoff: time.Millisecond})
	r.Event(Event{EventID: "e1", Kind: "tool_call_observed"})
	waitFor(t, func() bool { return len(fp.seen()) >= 2 })
	forget.Store(true)
	r.Event(Event{EventID: "e2", Kind: "tool_call_observed"}) // hits 404
	r.Event(Event{EventID: "e3", Kind: "tool_call_observed"}) // goes to the fresh session
	st := r.Close(5 * time.Second)

	if st.Sent != 2 || st.Dropped != 1 || st.Complete {
		t.Fatalf("want 2 sent, 1 dropped; got %+v", st)
	}
	var sawNew bool
	for _, p := range fp.seen() {
		if p == "/v1/sessions/s2/events" {
			sawNew = true
		}
	}
	if !sawNew {
		t.Fatalf("expected delivery to a re-registered session, saw %v", fp.seen())
	}
}

func TestRecordsAfterCloseAreCountedNotSent(t *testing.T) {
	fp := &fakePlane{}
	ts := httptest.NewServer(fp)
	defer ts.Close()
	r := New(Config{Addr: addrOf(ts), Token: "tok", TaskID: "t"})
	r.StartTask()
	first := r.Close(5 * time.Second)
	if !first.Complete || first.Sent != 1 {
		t.Fatalf("got %+v", first)
	}
	n := len(fp.seen())
	r.Event(Event{EventID: "late", Kind: "tool_call_observed"})
	again := r.Close(time.Second)
	if len(fp.seen()) != n {
		t.Fatal("nothing may be sent after Close")
	}
	if again.Sent != 1 {
		t.Fatalf("a second Close must return the same account, got %+v", again)
	}
}

func TestConcurrentUseIsSafe(t *testing.T) {
	fp := &fakePlane{}
	ts := httptest.NewServer(fp)
	defer ts.Close()
	r := New(Config{Addr: addrOf(ts), Token: "tok", TaskID: "t"})
	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for i := 0; i < 25; i++ {
				r.Event(Event{EventID: "e", Kind: "tool_call_observed"})
			}
		}()
	}
	wg.Wait()
	st := r.Close(10 * time.Second)
	if st.Sent != 200 || st.Dropped != 0 || !st.Complete {
		t.Fatalf("want 200 sent, got %+v", st)
	}
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatal("condition not reached in time")
}
