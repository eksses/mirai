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
	mu     sync.Mutex
	users  map[string]string // username -> password
	limits map[string]int    // username -> maxBots (default -1)
	err    error
	calls  int
}

// fakeController records control-plane calls and returns scripted outcomes.
type fakeController struct {
	mu            sync.Mutex
	pingErr       error
	launchOutcome webuiLaunchOutcome
	launches      []fakeLaunch
	createResult  bool
	creates       []fakeCreate
	users         []webuiUserRow
	history       []webuiHistoryRow
	listErr       error
}

type fakeLaunch struct {
	Username string
	Command  string
	Type     uint8
	BotCount int
	Category string
	Duration uint32
}

type fakeCreate struct {
	Username string
	Password string
	MaxBots  int
	Duration int
	Cooldown int
}

func (f *fakeController) Ping() error {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.pingErr
}

func (f *fakeController) Launch(username, command string, atk *Attack, buf []byte, botCount int, category string) webuiLaunchOutcome {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.launches = append(f.launches, fakeLaunch{
		Username: username,
		Command:  command,
		Type:     atk.Type,
		BotCount: botCount,
		Category: category,
		Duration: atk.Duration,
	})
	if f.launchOutcome.Status != 0 {
		return f.launchOutcome
	}
	return webuiLaunchOutcome{Status: http.StatusOK}
}

func (f *fakeController) CreateUser(username, password string, maxBots, duration, cooldown int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.creates = append(f.creates, fakeCreate{
		Username: username, Password: password,
		MaxBots: maxBots, Duration: duration, Cooldown: cooldown,
	})
	return f.createResult
}

func (f *fakeController) ListUsers() ([]webuiUserRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	return f.users, nil
}

func (f *fakeController) ListHistory(scope string, limit int) ([]webuiHistoryRow, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.listErr != nil {
		return nil, f.listErr
	}
	out := []webuiHistoryRow{}
	for _, h := range f.history {
		if scope != "" && h.Username != scope {
			continue
		}
		out = append(out, h)
		if len(out) >= limit {
			break
		}
	}
	return out, nil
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
	maxBots := -1
	if a.limits != nil {
		if v, ok := a.limits[u]; ok {
			maxBots = v
		}
	}
	return webuiCredentials{Username: u, Admin: u == "admin", MaxBots: maxBots}, nil
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

func newTestServer(t *testing.T, backend webuiBackend, auth webuiAuthenticator) (*webuiServer, *httptest.Server) {
	t.Helper()
	return newTestServerWithController(t, backend, auth, &fakeController{createResult: true})
}

func newTestServerWithController(t *testing.T, backend webuiBackend, auth webuiAuthenticator, ctrl webuiController) (*webuiServer, *httptest.Server) {
	t.Helper()
	srv, err := webuiNewServer(webuiConfig{
		Addr:          "127.0.0.1:0",
		Backend:       backend,
		Authenticator: auth,
		Controller:    ctrl,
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
		Controller:    &fakeController{},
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
		Controller:    &fakeController{},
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

// ---------------------------------------------------------------------------
// Full console: catalog, attack launching, accounts, history
// ---------------------------------------------------------------------------

func TestWebuiAttackCatalog(t *testing.T) {
	backend := &fakeBackend{}
	backend.setCount(2)
	auth := &fakeAuth{users: map[string]string{"admin": "s", "alice": "s"}}
	ctrl := &fakeController{}
	_, ts := newTestServerWithController(t, backend, auth, ctrl)

	// unauthenticated → 401
	code, _, _ := doJSON(t, http.MethodGet, ts.URL+"/api/attacks", nil, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("expected 401, got %d", code)
	}

	// admin sees the full catalog, including the admin-only source flag
	jar := login(t, ts, "admin", "s")
	code, data, _ := doJSON(t, http.MethodGet, ts.URL+"/api/attacks", nil, jar)
	if code != http.StatusOK {
		t.Fatalf("catalog: %d %s", code, data)
	}
	var cat struct {
		Attacks []struct {
			Name        string `json:"name"`
			Description string `json:"description"`
			Flags       []struct {
				Name string `json:"name"`
				ID   uint8  `json:"id"`
			} `json:"flags"`
		} `json:"attacks"`
		Categories []string `json:"categories"`
		User       struct {
			Username string `json:"username"`
			Admin    bool   `json:"admin"`
			MaxBots  int    `json:"maxBots"`
		} `json:"user"`
	}
	if err := json.Unmarshal(data, &cat); err != nil {
		t.Fatalf("catalog json: %v", err)
	}
	if len(cat.Attacks) < 10 {
		t.Fatalf("expected the full attack list, got %d", len(cat.Attacks))
	}
	foundUDP := false
	hasSource := false
	for _, a := range cat.Attacks {
		if a.Name == "udp" {
			foundUDP = true
			if a.Description == "" {
				t.Fatal("udp must carry a description")
			}
			for _, f := range a.Flags {
				if f.Name == "source" {
					hasSource = true
				}
			}
		}
	}
	if !foundUDP {
		t.Fatal("udp missing from catalog")
	}
	if !hasSource {
		t.Fatal("admin should see the source flag on udp")
	}
	if len(cat.Categories) != 1 || cat.Categories[0] != "lab" {
		t.Fatalf("categories: %+v", cat.Categories)
	}
	if !cat.User.Admin || cat.User.MaxBots != -1 {
		t.Fatalf("user block: %+v", cat.User)
	}

	// non-admin: source flag must be hidden
	jar2 := login(t, ts, "alice", "s")
	_, data2, _ := doJSON(t, http.MethodGet, ts.URL+"/api/attacks", nil, jar2)
	if err := json.Unmarshal(data2, &cat); err != nil {
		t.Fatalf("catalog json2: %v", err)
	}
	for _, a := range cat.Attacks {
		for _, f := range a.Flags {
			if f.Name == "source" {
				t.Fatal("non-admin must not see the source flag")
			}
		}
	}
}

func TestWebuiLaunchAttackValidation(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{
		users:  map[string]string{"admin": "s", "limited": "s"},
		limits: map[string]int{"limited": 5},
	}
	ctrl := &fakeController{}
	_, ts := newTestServerWithController(t, backend, auth, ctrl)
	jar := login(t, ts, "admin", "s")

	// unauthenticated → 401
	code, _, _ := doJSON(t, http.MethodPost, ts.URL+"/api/attack",
		map[string]interface{}{"command": "udp 192.0.2.1 60"}, nil)
	if code != http.StatusUnauthorized {
		t.Fatalf("unauth: expected 401, got %d", code)
	}

	// GET → 405
	code, _, _ = doJSON(t, http.MethodGet, ts.URL+"/api/attack", nil, jar)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("GET: expected 405, got %d", code)
	}

	// cross-origin POST → 403
	req, _ := http.NewRequest(http.MethodPost, ts.URL+"/api/attack",
		strings.NewReader(`{"command":"udp 192.0.2.1 60"}`))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", "https://evil.example")
	for k, v := range jar {
		req.AddCookie(&http.Cookie{Name: k, Value: v})
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("origin req: %v", err)
	}
	res.Body.Close()
	if res.StatusCode != http.StatusForbidden {
		t.Fatalf("origin: expected 403, got %d", res.StatusCode)
	}

	// unknown attack type → 400 with the cleaned console message
	code, data, _ := doJSON(t, http.MethodPost, ts.URL+"/api/attack",
		map[string]interface{}{"command": "nope 192.0.2.1 60"}, jar)
	if code != http.StatusBadRequest {
		t.Fatalf("bad type: expected 400, got %d (%s)", code, data)
	}
	if strings.Contains(string(data), "\x1b") {
		t.Fatal("ANSI escapes must be stripped from API errors")
	}

	// missing targets → 400
	code, _, _ = doJSON(t, http.MethodPost, ts.URL+"/api/attack",
		map[string]interface{}{"command": "udp"}, jar)
	if code != http.StatusBadRequest {
		t.Fatalf("missing targets: expected 400, got %d", code)
	}

	// bot count 0 → 400
	code, _, _ = doJSON(t, http.MethodPost, ts.URL+"/api/attack",
		map[string]interface{}{"command": "udp 192.0.2.1 60", "botCount": 0}, jar)
	if code != http.StatusBadRequest {
		t.Fatalf("botCount 0: expected 400, got %d", code)
	}

	// category targeting is admin-only
	limitedJar := login(t, ts, "limited", "s")
	code, _, _ = doJSON(t, http.MethodPost, ts.URL+"/api/attack",
		map[string]interface{}{"command": "udp 192.0.2.1 60", "category": "lab"}, limitedJar)
	if code != http.StatusForbidden {
		t.Fatalf("category as non-admin: expected 403, got %d", code)
	}

	// bot count over the account limit → 400
	code, data, _ = doJSON(t, http.MethodPost, ts.URL+"/api/attack",
		map[string]interface{}{"command": "udp 192.0.2.1 60", "botCount": 10}, limitedJar)
	if code != http.StatusBadRequest {
		t.Fatalf("over limit: expected 400, got %d (%s)", code, data)
	}

	// valid launch: full pipeline reached with the right arguments
	code, data, _ = doJSON(t, http.MethodPost, ts.URL+"/api/attack",
		map[string]interface{}{"command": "udp 192.0.2.1 90 len=512"}, jar)
	if code != http.StatusOK {
		t.Fatalf("valid launch: expected 200, got %d (%s)", code, data)
	}
	var out struct {
		OK       bool     `json:"ok"`
		Type     string   `json:"type"`
		Duration uint32   `json:"duration"`
		Targets  []string `json:"targets"`
		BotCount int      `json:"botCount"`
	}
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatalf("launch json: %v", err)
	}
	if !out.OK || out.Type != "udp" || out.Duration != 90 {
		t.Fatalf("launch response: %+v", out)
	}
	if len(out.Targets) != 1 || out.Targets[0] != "192.0.2.1" {
		t.Fatalf("targets: %+v", out.Targets)
	}
	// default bot count = account limit (-1 = all)
	if out.BotCount != -1 {
		t.Fatalf("default botCount: got %d, want -1", out.BotCount)
	}

	ctrl.mu.Lock()
	if len(ctrl.launches) != 1 {
		ctrl.mu.Unlock()
		t.Fatalf("expected 1 recorded launch, got %d", len(ctrl.launches))
	}
	l := ctrl.launches[0]
	ctrl.mu.Unlock()
	if l.Username != "admin" || l.Command != "udp 192.0.2.1 90 len=512" || l.BotCount != -1 {
		t.Fatalf("recorded launch: %+v", l)
	}

	// limited user with explicit count inside their quota
	code, _, _ = doJSON(t, http.MethodPost, ts.URL+"/api/attack",
		map[string]interface{}{"command": "udp 192.0.2.1 60", "botCount": 5}, limitedJar)
	if code != http.StatusOK {
		t.Fatalf("limited launch: expected 200, got %d", code)
	}

	// the launch must have produced an activity event
	_, data, _ = doJSON(t, http.MethodGet, ts.URL+"/api/events?limit=50", nil, jar)
	var evs struct {
		Events []webuiEvent `json:"events"`
	}
	_ = json.Unmarshal(data, &evs)
	found := false
	for _, ev := range evs.Events {
		if strings.Contains(ev.Text, "attack launched by admin") {
			found = true
		}
	}
	if !found {
		t.Fatalf("expected a launch event, got %+v", evs.Events)
	}
}

func TestWebuiLaunchAttackControllerOutcomes(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "s"}}

	// cooldown → 409
	ctrl := &fakeController{launchOutcome: webuiLaunchOutcome{
		Status: http.StatusConflict, Message: "Please wait 10 seconds before sending another attack",
	}}
	_, ts := newTestServerWithController(t, backend, auth, ctrl)
	jar := login(t, ts, "admin", "s")
	code, data, _ := doJSON(t, http.MethodPost, ts.URL+"/api/attack",
		map[string]interface{}{"command": "udp 192.0.2.1 60"}, jar)
	if code != http.StatusConflict {
		t.Fatalf("cooldown: expected 409, got %d (%s)", code, data)
	}
	if !strings.Contains(string(data), "wait 10 seconds") {
		t.Fatalf("cooldown message missing: %s", data)
	}

	// whitelist → 403
	ctrl2 := &fakeController{launchOutcome: webuiLaunchOutcome{
		Status: http.StatusForbidden, Message: "target matches a whitelisted prefix and was not queued",
	}}
	_, ts2 := newTestServerWithController(t, backend, auth, ctrl2)
	jar2 := login(t, ts2, "admin", "s")
	code, _, _ = doJSON(t, http.MethodPost, ts2.URL+"/api/attack",
		map[string]interface{}{"command": "udp 192.0.2.1 60"}, jar2)
	if code != http.StatusForbidden {
		t.Fatalf("whitelist: expected 403, got %d", code)
	}

	// database down → 503
	ctrl3 := &fakeController{pingErr: fmt.Errorf("dial tcp 127.0.0.1:3306: connection refused")}
	_, ts3 := newTestServerWithController(t, backend, auth, ctrl3)
	jar3 := login(t, ts3, "admin", "s")
	code, _, _ = doJSON(t, http.MethodPost, ts3.URL+"/api/attack",
		map[string]interface{}{"command": "udp 192.0.2.1 60"}, jar3)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("db down: expected 503, got %d", code)
	}
}

func TestWebuiCreateUser(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "s", "alice": "s"}}
	ctrl := &fakeController{createResult: true}
	_, ts := newTestServerWithController(t, backend, auth, ctrl)
	jar := login(t, ts, "admin", "s")

	// non-admin → 403
	aliceJar := login(t, ts, "alice", "s")
	code, _, _ := doJSON(t, http.MethodPost, ts.URL+"/api/users",
		map[string]interface{}{"username": "x", "password": "y"}, aliceJar)
	if code != http.StatusForbidden {
		t.Fatalf("non-admin create: expected 403, got %d", code)
	}

	// validation failures
	for _, tc := range []struct {
		name string
		body map[string]interface{}
	}{
		{"empty username", map[string]interface{}{"username": "", "password": "p"}},
		{"long username", map[string]interface{}{"username": strings.Repeat("u", 33), "password": "p"}},
		{"empty password", map[string]interface{}{"username": "u", "password": ""}},
		{"duration too big", map[string]interface{}{"username": "u", "password": "p", "durationLimit": 5000}},
		{"negative cooldown", map[string]interface{}{"username": "u", "password": "p", "cooldown": -1}},
		{"bots below -1", map[string]interface{}{"username": "u", "password": "p", "maxBots": -2}},
	} {
		code, data, _ := doJSON(t, http.MethodPost, ts.URL+"/api/users", tc.body, jar)
		if code != http.StatusBadRequest {
			t.Fatalf("%s: expected 400, got %d (%s)", tc.name, code, data)
		}
	}

	// valid creation reaches the controller with the right arguments
	code, data, _ := doJSON(t, http.MethodPost, ts.URL+"/api/users",
		map[string]interface{}{
			"username": "bob", "password": "pw",
			"maxBots": 50, "durationLimit": 120, "cooldown": 30,
		}, jar)
	if code != http.StatusOK {
		t.Fatalf("create: expected 200, got %d (%s)", code, data)
	}
	ctrl.mu.Lock()
	if len(ctrl.creates) != 1 {
		ctrl.mu.Unlock()
		t.Fatalf("expected 1 create, got %d", len(ctrl.creates))
	}
	c := ctrl.creates[0]
	ctrl.mu.Unlock()
	if c.Username != "bob" || c.Password != "pw" || c.MaxBots != 50 || c.Duration != 120 || c.Cooldown != 30 {
		t.Fatalf("create args: %+v", c)
	}

	// duplicate / database failure → 409
	ctrl.mu.Lock()
	ctrl.createResult = false
	ctrl.mu.Unlock()
	code, _, _ = doJSON(t, http.MethodPost, ts.URL+"/api/users",
		map[string]interface{}{"username": "bob", "password": "pw"}, jar)
	if code != http.StatusConflict {
		t.Fatalf("duplicate: expected 409, got %d", code)
	}

	// database down → 503
	ctrl.mu.Lock()
	ctrl.pingErr = fmt.Errorf("connection refused")
	ctrl.mu.Unlock()
	code, _, _ = doJSON(t, http.MethodPost, ts.URL+"/api/users",
		map[string]interface{}{"username": "c", "password": "p"}, jar)
	if code != http.StatusServiceUnavailable {
		t.Fatalf("db down: expected 503, got %d", code)
	}
}

func TestWebuiUsersAndHistory(t *testing.T) {
	backend := &fakeBackend{}
	auth := &fakeAuth{users: map[string]string{"admin": "s", "alice": "s"}}
	ctrl := &fakeController{
		users: []webuiUserRow{
			{Username: "admin", MaxBots: -1, Admin: true, DurationLimit: 0, Cooldown: 0},
			{Username: "alice", MaxBots: 100, Admin: false, DurationLimit: 60, Cooldown: 10},
		},
		history: []webuiHistoryRow{
			{Time: 100, Username: "admin", Command: "udp 1.2.3.4 60", Duration: 60, MaxBots: -1},
			{Time: 200, Username: "alice", Command: "syn 5.6.7.8 30", Duration: 30, MaxBots: 10},
		},
	}
	_, ts := newTestServerWithController(t, backend, auth, ctrl)
	jar := login(t, ts, "admin", "s")
	aliceJar := login(t, ts, "alice", "s")

	// users list: admin only
	code, data, _ := doJSON(t, http.MethodGet, ts.URL+"/api/users", nil, jar)
	if code != http.StatusOK {
		t.Fatalf("users: %d %s", code, data)
	}
	var uout struct {
		Users []webuiUserRow `json:"users"`
	}
	if err := json.Unmarshal(data, &uout); err != nil {
		t.Fatalf("users json: %v", err)
	}
	if len(uout.Users) != 2 || uout.Users[0].Username != "admin" || !uout.Users[0].Admin {
		t.Fatalf("users rows: %+v", uout.Users)
	}
	code, _, _ = doJSON(t, http.MethodGet, ts.URL+"/api/users", nil, aliceJar)
	if code != http.StatusForbidden {
		t.Fatalf("non-admin users: expected 403, got %d", code)
	}
	// unsupported method → 405
	code, _, _ = doJSON(t, http.MethodDelete, ts.URL+"/api/users", nil, jar)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("DELETE users: expected 405, got %d", code)
	}

	// history: admin sees all, user sees only their own
	code, data, _ = doJSON(t, http.MethodGet, ts.URL+"/api/history", nil, jar)
	if code != http.StatusOK {
		t.Fatalf("history: %d %s", code, data)
	}
	var hout struct {
		History []webuiHistoryRow `json:"history"`
	}
	if err := json.Unmarshal(data, &hout); err != nil {
		t.Fatalf("history json: %v", err)
	}
	if len(hout.History) != 2 {
		t.Fatalf("admin history: %+v", hout.History)
	}
	code, data, _ = doJSON(t, http.MethodGet, ts.URL+"/api/history", nil, aliceJar)
	if err := json.Unmarshal(data, &hout); err != nil {
		t.Fatalf("history json2: %v", err)
	}
	if len(hout.History) != 1 || hout.History[0].Username != "alice" {
		t.Fatalf("non-admin history should be scoped: %+v", hout.History)
	}
	// method guard
	code, _, _ = doJSON(t, http.MethodPost, ts.URL+"/api/history", nil, jar)
	if code != http.StatusMethodNotAllowed {
		t.Fatalf("POST history: expected 405, got %d", code)
	}
}
