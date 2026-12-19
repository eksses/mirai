//go:build go1.16
// +build go1.16

package main

// Test suite for the built-in dashboard. Uses in-process fake backends
// for the interfaces (standard unit-test doubles) plus a real integration
// test against the CnC's actual clientList.

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"
)

// ---------------------------------------------------------------------------
// Test doubles
// ---------------------------------------------------------------------------

type fakeBackend struct {
	mu    sync.Mutex
	count int
	dist  map[string]int
	db    webuiDatabaseStatus
}

func (f *fakeBackend) BotCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.count
}

func (f *fakeBackend) BotDistribution() map[string]int {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := map[string]int{}
	for k, v := range f.dist {
		out[k] = v
	}
	return out
}

func (f *fakeBackend) DatabaseStatus() webuiDatabaseStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.db
}

func (f *fakeBackend) setCount(n int) {
	f.mu.Lock()
	f.count = n
	if f.dist == nil {
		f.dist = map[string]int{}
	}
	f.dist["lab"] = n
	f.mu.Unlock()
}

type fakeAuth struct {
	mu    sync.Mutex
	users map[string]string // username -> password
	err   error
	calls int
}

func (a *fakeAuth) Authenticate(u, p string) (webuiCredentials, error) {
	a.mu.Lock()
	a.calls++
	err := a.err
	a.mu.Unlock()
	if err != nil {
		return webuiCredentials{}, err
	}
	a.mu.Lock()
	want, ok := a.users[u]
	a.mu.Unlock()
	if !ok || want != p {
		return webuiCredentials{}, webuiErrInvalidCredentials
	}
	return webuiCredentials{Username: u, Admin: u == "admin", MaxBots: -1}, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func newTestServer(t *testing.T, backend webuiBackend, auth webuiAuthenticator) (*webuiServer, *httptest.Server) {
	t.Helper()
	srv, err := webuiNewServer(webuiConfig{
		Addr:          "127.0.0.1:0",
		Backend:       backend,
		Authenticator: auth,
		PollInterval:  100 * time.Millisecond,
		Now:           time.Now,
	})
	if err != nil {
		t.Fatalf("webuiNewServer: %v", err)
	}
	// run the real polling loop against the fake backend
	srv.wg.Add(1)
	go srv.pollLoop()
	ts := httptest.NewServer(srv.Handler())
	t.Cleanup(func() {
		ts.Close()
		_ = srv.Close()
	})
	return srv, ts
}

func doJSON(t *testing.T, method, url string, body interface{}, jar map[string]string) (int, []byte, http.Header) {
	t.Helper()
	var rdr io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			t.Fatalf("marshal: %v", err)
		}
		rdr = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, url, rdr)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Requested-With", "XMLHttpRequest")
	for k, v := range jar {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(res.Body)
	return res.StatusCode, data, res.Header
}

func login(t *testing.T, ts *httptest.Server, user, pass string) map[string]string {
	t.Helper()
	code, data, hdr := doJSON(t, http.MethodPost, ts.URL+"/api/login",
		map[string]string{"username": user, "password": pass}, nil)
	if code != http.StatusOK {
		t.Fatalf("login: code=%d body=%s", code, data)
	}
	for _, c := range (&http.Response{Header: hdr}).Cookies() {
		if c.Name == webuiSessionCookie && c.Value != "" {
			return map[string]string{webuiSessionCookie: c.Value}
		}
	}
	t.Fatal("login: no session cookie")
	return nil
}

// ---------------------------------------------------------------------------
// Auth flow
// ---------------------------------------------------------------------------

func TestWebuiLoginLogoutFlow(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "secret"}}
	_, ts := newTestServer(t, backend, auth)

	// unauthenticated status → 401
	code, _, _ := doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", code)
	}

	// wrong password → 401
	code, data, _ := doJSON(t, http.MethodPost, ts.URL+"/api/login",
		map[string]string{"username": "admin", "password": "nope"}, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 for bad password, got %d (%s)", code, data)
	}

	// good password → 200 + cookie
	jar := login(t, ts, "admin", "secret")

	// /api/me identifies the user
	code, data, _ = doJSON(t, http.MethodGet, ts.URL+"/api/me", nil, jar)
	if code != http.StatusOK {
		t.Fatalf("me: %d", code)
	}
	var me struct {
		User struct {
			Username string `json:"username"`
			Admin    bool   `json:"admin"`
		} `json:"user"`
	}
	if err := json.Unmarshal(data, &me); err != nil {
		t.Fatalf("me json: %v", err)
	}
	if me.User.Username != "admin" || !me.User.Admin {
		t.Fatalf("unexpected identity: %+v", me.User)
	}

	// status works with the cookie
	code, data, _ = doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, jar)
	if code != http.StatusOK {
		t.Fatalf("status: %d", code)
	}
	var snap webuiSnapshot
	if err := json.Unmarshal(data, &snap); err != nil {
		t.Fatalf("status json: %v", err)
	}
	if snap.Bots.Distribution == nil {
		t.Fatal("distribution must not be null")
	}

	// logout invalidates the session
	code, _, _ = doJSON(t, http.MethodPost, ts.URL+"/api/logout", nil, jar)
	if code != http.StatusOK {
		t.Fatalf("logout: %d", code)
	}
	code, _, _ = doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, jar)
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401 after logout, got %d", code)
	}
}

func TestWebuiAuthUnavailableReturns503(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{err: fmt.Errorf("%w: dial tcp 127.0.0.1:3306", webuiErrAuthUnavailable)}
	_, ts := newTestServer(t, backend, auth)

	code, data, _ := doJSON(t, http.MethodPost, ts.URL+"/api/login",
		map[string]string{"username": "x", "password": "y"}, nil)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("expected 503, got %d (%s)", code, data)
	}
}

func TestWebuiLoginRateLimit(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "secret"}}
	_, ts := newTestServer(t, backend, auth)

	// default limit: 10 attempts / minute
	for i := 0; i < webuiLoginRateLimit; i++ {
		doJSON(t, http.MethodPost, ts.URL+"/api/login",
			map[string]string{"username": "admin", "password": "bad"}, nil)
	}
	code, data, hdr := doJSON(t, http.MethodPost, ts.URL+"/api/login",
		map[string]string{"username": "admin", "password": "bad"}, nil)
	if code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 after %d attempts, got %d (%s)", webuiLoginRateLimit, code, data)
	}
	if hdr.Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header")
	}
}

func TestWebuiRejectsCrossOriginLogin(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "secret"}}
	_, ts := newTestServer(t, backend, auth)

	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/login",
		strings.NewReader(`{"username":"admin","password":"secret"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("expected 403 for cross-origin login, got %d", res.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Status, events, SSE
// ---------------------------------------------------------------------------

func TestWebuiStatusReflectsBackendAndEvents(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "secret"}}
	srv, ts := newTestServer(t, backend, auth)
	jar := login(t, ts, "admin", "secret")

	backend.setCount(3)
	deadline := time.Now().Add(3 * time.Second)
	for {
		code, data, _ := doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, jar)
		if code == http.StatusOK {
			var snap webuiSnapshot
			if err := json.Unmarshal(data, &snap); err == nil && snap.Bots.Count == 3 {
				break
			}
		}
		if time.Now().After(deadline) {
			t.Fatal("status never reflected backend count")
		}
		time.Sleep(50 * time.Millisecond)
	}

	// the count change must have produced an activity event
	code, data, _ := doJSON(t, http.MethodGet, ts.URL+"/api/events?limit=50", nil, jar)
	if code != http.StatusOK {
		t.Fatalf("events: %d", code)
	}
	var out struct {
		Events []webuiEvent `json:"events"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("events json: %v", err)
	}
	found := false
	for _, ev := range out.Events {
		if strings.Contains(ev.Text, "bot count") && strings.Contains(ev.Text, "3") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a bot count event, got %+v", out.Events)
	}

	// events must be ordered and sequenced
	var last int64
	for _, ev := range out.Events {
		if ev.Seq <= last {
			t.Fatalf("event sequence went backwards: %d after %d", ev.Seq, last)
		}
		last = ev.Seq
	}
	_ = srv
}

func TestWebuiSSEStreamsStatusAndLog(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "secret"}}
	_, ts := newTestServer(t, backend, auth)
	jar := login(t, ts, "admin", "secret")

	req, _ := http.NewRequest(http.MethodGet, ts.URL+"/api/stream", nil)
	for k, v := range jar {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("stream: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("stream status %d", res.StatusCode)
	}
	if ct := res.Header.Get("Content-Type"); !strings.HasPrefix(ct, "text/event-stream") {
		t.Fatalf("content-type: %s", ct)
	}

	backend.setCount(7)

	reader := bufio.NewReader(res.Body)
	deadline := time.Now().Add(5 * time.Second)
	gotStatus := false
	gotLog := false
	for !gotStatus || !gotLog {
		if time.Now().After(deadline) {
			t.Fatalf("timeout waiting for events (status=%v log=%v)", gotStatus, gotLog)
		}
		line, err := reader.ReadString('\n')
		if err != nil {
			t.Fatalf("read stream: %v", err)
		}
		line = strings.TrimRight(line, "\r\n")
		switch {
		case line == "event: status":
			gotStatus = true
		case line == "event: log":
			gotLog = true
		}
	}
}

// ---------------------------------------------------------------------------
// Static assets & security headers
// ---------------------------------------------------------------------------

func TestWebuiStaticServingAndHeaders(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "secret"}}
	_, ts := newTestServer(t, backend, auth)

	res, err := http.Get(ts.URL + "/")
	if err != nil {
		t.Fatalf("get /: %v", err)
	}
	body, _ := io.ReadAll(res.Body)
	res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("/ status %d", res.StatusCode)
	}
	if !strings.Contains(string(body), "<title>CnC Console") {
		t.Fatal("index.html not served")
	}
	if res.Header.Get("Content-Security-Policy") == "" {
		t.Fatal("missing CSP header")
	}
	if res.Header.Get("X-Content-Type-Options") != "nosniff" {
		t.Fatal("missing nosniff header")
	}

	// asset
	res2, err := http.Get(ts.URL + "/app.js")
	if err != nil {
		t.Fatalf("get app.js: %v", err)
	}
	body2, _ := io.ReadAll(res2.Body)
	res2.Body.Close()
	if res2.StatusCode != http.StatusOK || !strings.Contains(string(body2), "EventSource") {
		t.Fatalf("app.js not served correctly (status %d)", res2.StatusCode)
	}
	if ct := res2.Header.Get("Content-Type"); !strings.Contains(ct, "javascript") {
		t.Fatalf("app.js content-type: %s", ct)
	}

	// missing asset stays a 404 (no silent fallback for files)
	res3, err := http.Get(ts.URL + "/nope.js")
	if err != nil {
		t.Fatalf("get nope.js: %v", err)
	}
	res3.Body.Close()
	if res3.StatusCode != http.StatusNotFound {
		t.Fatalf("missing asset: expected 404, got %d", res3.StatusCode)
	}

	// extension-less unknown path falls back to the SPA shell
	res4, err := http.Get(ts.URL + "/dashboard")
	if err != nil {
		t.Fatalf("get /dashboard: %v", err)
	}
	body4, _ := io.ReadAll(res4.Body)
	res4.Body.Close()
	if res4.StatusCode != http.StatusOK || !strings.Contains(string(body4), "<title>CnC Console") {
		t.Fatalf("SPA fallback failed (status %d)", res4.StatusCode)
	}
}

func TestWebuiMethodEnforcement(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "secret"}}
	_, ts := newTestServer(t, backend, auth)
	jar := login(t, ts, "admin", "secret")

	code, _, _ := doJSON(t, http.MethodPost, ts.URL+"/api/status", nil, jar)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("POST /api/status: expected 405, got %d", code)
	}
	code, _, _ = doJSON(t, http.MethodDelete, ts.URL+"/api/logout", nil, jar)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE /api/logout: expected 405, got %d", code)
	}
	// unknown API route → 404 JSON, not HTML
	code, data, _ := doJSON(t, http.MethodGet, ts.URL+"/api/doesnotexist", nil, jar)
	if code != http.StatusNotFound || !strings.Contains(string(data), "not found") {
		t.Fatalf("unknown api route: %d %s", code, data)
	}
}

func TestWebuiSessionIdleExpiry(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "secret"}}

	now := time.Now()
	srv, err := webuiNewServer(webuiConfig{
		Addr:          "127.0.0.1:0",
		Backend:       backend,
		Authenticator: auth,
		PollInterval:  time.Hour,
		Now:           func() time.Time { return now },
	})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	ts := httptest.NewServer(srv.Handler())
	defer ts.Close()

	jar := login(t, ts, "admin", "secret")
	code, _, _ := doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, jar)
	if code != http.StatusOK {
		t.Fatalf("fresh session should work, got %d", code)
	}

	now = now.Add(webuiSessionIdleTTL + time.Minute)
	code, _, _ = doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, jar)
	if code != http.StatusUnauthorized {
		t.Fatalf("expired session: expected 401, got %d", code)
	}
}

func TestWebuiEventLogBasics(t *testing.T) {
	log := newWebuiEventLog(5)
	base := time.Now()
	for i := 0; i < 8; i++ {
		log.add("info", fmt.Sprintf("e%d", i), base.Add(time.Duration(i)*time.Second))
	}
	// bounded
	if got := len(log.recent(100)); got != 5 {
		t.Fatalf("expected 5 retained, got %d", got)
	}
	// since() returns oldest-first after the cursor
	all := log.recent(100)
	evs := log.since(all[0].Seq-1, 100)
	if len(evs) != 5 {
		t.Fatalf("since: got %d", len(evs))
	}
	for i := 1; i < len(evs); i++ {
		if evs[i].Seq <= evs[i-1].Seq {
			t.Fatal("not ordered")
		}
	}
	// limit
	if got := len(log.since(0, 2)); got != 2 {
		t.Fatalf("limit: got %d", got)
	}
}

func TestWebuiPanicRecovery(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "secret"}}
	srv, err := webuiNewServer(webuiConfig{
		Addr:          "127.0.0.1:0",
		Backend:       backend,
		Authenticator: auth,
		PollInterval:  time.Hour,
	})
	if err != nil {
		t.Fatalf("new: %v", err)
	}
	// mount a panicking route on a copy of the handler chain
	mux := http.NewServeMux()
	mux.HandleFunc("/panic", func(w http.ResponseWriter, r *http.Request) {
		panic("boom")
	})
	ts := httptest.NewServer(srv.withMiddleware(mux))
	defer ts.Close()

	res, err := http.Get(ts.URL + "/panic")
	if err != nil {
		t.Fatalf("get: %v", err)
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", res.StatusCode)
	}
}

// ---------------------------------------------------------------------------
// Integration with the real CnC state
// ---------------------------------------------------------------------------

func TestWebuiWithRealClientList(t *testing.T) {
	// Uses the package-global clientList and the real backend adapter —
	// no fakes for the data path.
	backend := cncWebuiBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "secret"}}
	_, ts := newTestServer(t, backend, auth)
	jar := login(t, ts, "admin", "secret")

	before := clientList.Count()

	// register a bot exactly the way initialHandler would
	botConn, cncConn := net.Pipe()
	go func() {
		// simulate the CnC side handling: just hold the connection open
		buf := make([]byte, 2)
		_, _ = cncConn.Read(buf)
	}()
	bot := NewBot(botConn, 1, "lab-integration")
	clientList.AddClient(bot)
	defer func() {
		clientList.DelClient(bot)
		botConn.Close()
		cncConn.Close()
	}()

	deadline := time.Now().Add(3 * time.Second)
	for {
		code, data, _ := doJSON(t, http.MethodGet, ts.URL+"/api/status", nil, jar)
		if code == http.StatusOK {
			var snap webuiSnapshot
			if err := json.Unmarshal(data, &snap); err == nil && snap.Bots.Count == before+1 {
				if snap.Bots.Distribution["lab-integration"] != 1 {
					t.Fatalf("distribution missing lab-integration: %+v", snap.Bots.Distribution)
				}
				return
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("real clientList count never reached %d", before+1)
		}
		time.Sleep(50 * time.Millisecond)
	}
}

// netPipe gives an in-memory connection pair for tests.
func netPipe() (net.Conn, net.Conn) {
	return net.Pipe()
}
