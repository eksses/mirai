//go:build go1.16
// +build go1.16

// webui_server.go — the production HTTP server for the built-in dashboard:
// routing, middleware, static embedding, status polling and SSE streaming.
//
// The CnC's existing code is never modified: this file only reads state
// through the interfaces implemented in webui_hook.go.

package main

import (
	"embed"
	"encoding/json"
	"fmt"
	"io/fs"
	"log"
	"net"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"time"
)

//go:embed webui_dist
var webuiDistRoot embed.FS

const (
	webuiDefaultAddr        = "127.0.0.1:8080"
	webuiDefaultPoll        = 5 * time.Second
	webuiSessionIdleTTL     = 30 * time.Minute
	webuiSessionAbsoluteTTL = 12 * time.Hour
	webuiLoginRateLimit     = 10
	webuiLoginRateWindow    = time.Minute
	webuiShutdownTimeout    = 5 * time.Second
)

// webuiConfig configures the dashboard server.
type webuiConfig struct {
	Addr          string
	Backend       webuiBackend
	Authenticator webuiAuthenticator
	Controller    webuiController
	Logger        *log.Logger
	PollInterval  time.Duration
	Now           func() time.Time // test seam; nil means time.Now
}

// webuiServer serves the built-in monitoring dashboard.
type webuiServer struct {
	cfg       webuiConfig
	handler   http.Handler
	httpS     *http.Server
	sessions  *webuiSessionStore
	limiter   *webuiRateLimiter
	events    *webuiEventLog
	hub       *webuiHub
	static    http.Handler
	startedAt time.Time

	mu        sync.Mutex
	snap      webuiSnapshot
	primed    bool
	lastCount int
	lastDist  map[string]int
	dbUp      bool

	done     chan struct{}
	stopOnce sync.Once
	wg       sync.WaitGroup
}

// webuiNewServer validates configuration and builds the server (without
// listening). Tests use handler(); Run() binds the listener.
func webuiNewServer(cfg webuiConfig) (*webuiServer, error) {
	if cfg.Backend == nil {
		return nil, fmt.Errorf("webui: Backend is required")
	}
	if cfg.Authenticator == nil {
		return nil, fmt.Errorf("webui: Authenticator is required")
	}
	if cfg.Controller == nil {
		return nil, fmt.Errorf("webui: Controller is required")
	}
	if cfg.Addr == "" {
		cfg.Addr = webuiDefaultAddr
	}
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = webuiDefaultPoll
	}
	if cfg.Logger == nil {
		cfg.Logger = log.Default()
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}

	staticFS, err := fs.Sub(webuiDistRoot, "webui_dist")
	if err != nil {
		return nil, fmt.Errorf("webui: embedded assets: %w", err)
	}

	s := &webuiServer{
		cfg:       cfg,
		sessions:  newWebuiSessionStore(webuiSessionIdleTTL, webuiSessionAbsoluteTTL, cfg.Now),
		limiter:   newWebuiRateLimiter(webuiLoginRateLimit, webuiLoginRateWindow, cfg.Now),
		events:    newWebuiEventLog(500),
		hub:       newWebuiHub(),
		static:    webuiStaticHandler(staticFS),
		startedAt: cfg.Now(),
		done:      make(chan struct{}),
	}
	s.snap = s.buildSnapshot()

	mux := http.NewServeMux()
	mux.HandleFunc("/api/login", s.handleLogin)
	mux.HandleFunc("/api/logout", s.handleLogout)
	mux.HandleFunc("/api/me", s.requireAuth(s.handleMe))
	mux.HandleFunc("/api/status", s.requireAuth(s.handleStatus))
	mux.HandleFunc("/api/events", s.requireAuth(s.handleEvents))
	mux.HandleFunc("/api/stream", s.requireAuth(s.handleStream))
	mux.HandleFunc("/api/attacks", s.requireAuth(s.handleAttackCatalog))
	mux.HandleFunc("/api/attack", s.requireAuth(s.handleLaunchAttack))
	mux.HandleFunc("/api/users", s.requireAuth(s.handleUsers))
	mux.HandleFunc("/api/history", s.requireAuth(s.handleHistory))
	mux.HandleFunc("/api/", func(w http.ResponseWriter, r *http.Request) {
		webuiWriteJSON(w, http.StatusNotFound, webuiAPIError{"not found"})
	})
	mux.HandleFunc("/", s.static.ServeHTTP)

	s.handler = s.withMiddleware(mux)
	s.httpS = &http.Server{
		Handler:           s.handler,
		ReadHeaderTimeout: 10 * time.Second,
		IdleTimeout:       60 * time.Second,
		// WriteTimeout stays 0 on purpose: SSE streams are long-lived.
		ErrorLog: cfg.Logger,
	}
	return s, nil
}

// Handler returns the fully-wrapped HTTP handler (used by tests).
func (s *webuiServer) Handler() http.Handler { return s.handler }

// buildSnapshot produces the initial (pre-poll) status payload.
func (s *webuiServer) buildSnapshot() webuiSnapshot {
	return webuiSnapshot{
		Time:      s.cfg.Now(),
		UptimeSec: 0,
		Bots: webuiBotsSnapshot{
			Count:        0,
			Distribution: map[string]int{},
			UpdatedAt:    s.cfg.Now(),
		},
		Database: webuiDatabaseStatus{},
		Server: webuiServerInfo{
			Addr:            s.cfg.Addr,
			PollIntervalSec: int(s.cfg.PollInterval / time.Second),
		},
	}
}

// ---------------------------------------------------------------------------
// Lifecycle
// ---------------------------------------------------------------------------

// Run binds the listener, starts background workers and serves until Close.
func (s *webuiServer) Run() error {
	ln, err := net.Listen("tcp", s.cfg.Addr)
	if err != nil {
		return err
	}
	s.cfg.Logger.Printf("[webui] dashboard listening on http://%s", ln.Addr())

	s.wg.Add(1)
	go s.pollLoop()
	s.wg.Add(1)
	go s.sessionJanitor()

	s.noteEvent("success", fmt.Sprintf("webui started on %s (full console)", ln.Addr()))

	err = s.httpS.Serve(ln)
	if err == http.ErrServerClosed {
		err = nil
	}
	return err
}

// Close stops background workers and shuts the HTTP server down gracefully.
func (s *webuiServer) Close() error {
	var err error
	s.stopOnce.Do(func() {
		close(s.done)
		s.wg.Wait()
		shutdownErr := s.httpS.Close()
		if shutdownErr != nil {
			err = shutdownErr
		}
	})
	return err
}

// Addr returns the bound address ("" before Run).
func (s *webuiServer) Addr() string {
	return s.cfg.Addr
}

// ---------------------------------------------------------------------------
// Middleware
// ---------------------------------------------------------------------------

func (s *webuiServer) withMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		start := time.Now()
		hw := &webuiHeaderWriter{ResponseWriter: w}
		defer func() {
			if rec := recover(); rec != nil {
				s.cfg.Logger.Printf("[webui] panic serving %s %s: %v", r.Method, r.URL.Path, rec)
				if !hw.wrote {
					webuiWriteJSON(hw, http.StatusInternalServerError, webuiAPIError{"internal error"})
				}
			}
		}()

		// security headers on every response
		h := hw.Header()
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("X-Frame-Options", "DENY")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Permissions-Policy", "camera=(), microphone=(), geolocation=()")
		h.Set("Cross-Origin-Opener-Policy", "same-origin")
		h.Set("Content-Security-Policy",
			"default-src 'self'; script-src 'self'; style-src 'self'; "+
				"img-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; "+
				"base-uri 'none'; form-action 'self'")

		next.ServeHTTP(hw, r)

		// compact access log (skip SSE noise after the fact)
		if r.URL.Path != "/api/stream" {
			s.cfg.Logger.Printf("[webui] %s %s %s", r.Method, r.URL.Path, time.Since(start).Round(time.Millisecond))
		}
	})
}

type webuiHeaderWriter struct {
	http.ResponseWriter
	wrote bool
}

func (w *webuiHeaderWriter) WriteHeader(code int) {
	w.wrote = true
	w.ResponseWriter.WriteHeader(code)
}
func (w *webuiHeaderWriter) Write(b []byte) (int, error) {
	w.wrote = true
	return w.ResponseWriter.Write(b)
}
func (w *webuiHeaderWriter) Flush() {
	if f, ok := w.ResponseWriter.(http.Flusher); ok {
		f.Flush()
	}
}

func headerWritten(w http.ResponseWriter) bool {
	if hw, ok := w.(*webuiHeaderWriter); ok {
		return hw.wrote
	}
	return false
}

// ---------------------------------------------------------------------------
// API handlers
// ---------------------------------------------------------------------------

func (s *webuiServer) handleStatus(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		webuiWriteJSON(w, http.StatusMethodNotAllowed, webuiAPIError{"method not allowed"})
		return
	}
	snap := s.snapshot()
	webuiWriteJSON(w, http.StatusOK, snap)
}

func (s *webuiServer) handleEvents(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		webuiWriteJSON(w, http.StatusMethodNotAllowed, webuiAPIError{"method not allowed"})
		return
	}
	q := r.URL.Query()
	var since int64
	if v := q.Get("since"); v != "" {
		fmt.Sscanf(v, "%d", &since)
	}
	limit := 150
	if v := q.Get("limit"); v != "" {
		var n int
		if _, err := fmt.Sscanf(v, "%d", &n); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > 500 {
		limit = 500
	}
	webuiWriteJSON(w, http.StatusOK, map[string]interface{}{
		"events": s.events.since(since, limit),
	})
}

// handleStream: Server-Sent Events. Emits `status` on every poll tick and
// `log` whenever a new activity event is recorded, plus keep-alive pings.
func (s *webuiServer) handleStream(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		webuiWriteJSON(w, http.StatusMethodNotAllowed, webuiAPIError{"method not allowed"})
		return
	}
	flusher, ok := w.(http.Flusher)
	if !ok {
		webuiWriteJSON(w, http.StatusInternalServerError, webuiAPIError{"streaming unsupported"})
		return
	}

	w.Header().Set("Content-Type", "text/event-stream; charset=utf-8")
	w.Header().Set("Cache-Control", "no-cache")
	w.Header().Set("Connection", "keep-alive")
	w.Header().Set("X-Accel-Buffering", "no")
	w.WriteHeader(http.StatusOK)

	ch := s.hub.subscribe()
	defer s.hub.unsubscribe(ch)

	// immediate snapshot so the client renders without waiting a tick
	snap := s.snapshot()
	if err := webuiWriteSSE(w, "status", snap); err != nil {
		return
	}
	flusher.Flush()

	heartbeat := time.NewTicker(15 * time.Second)
	defer heartbeat.Stop()

	for {
		select {
		case msg, ok := <-ch:
			if !ok {
				return
			}
			var err error
			if msg.Kind == "log" && msg.Event != nil {
				err = webuiWriteSSE(w, "log", msg.Event)
			} else if msg.Snapshot != nil {
				err = webuiWriteSSE(w, "status", msg.Snapshot)
			}
			if err != nil {
				return
			}
			flusher.Flush()
		case <-heartbeat.C:
			if _, err := fmt.Fprint(w, ": ping\n\n"); err != nil {
				return
			}
			flusher.Flush()
		case <-r.Context().Done():
			return
		case <-s.done:
			return
		}
	}
}

func webuiWriteSSE(w http.ResponseWriter, event string, v interface{}) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "event: %s\ndata: %s\n\n", event, data)
	return err
}

// ---------------------------------------------------------------------------
// Static assets (SPA)
// ---------------------------------------------------------------------------

func webuiStaticHandler(fsys fs.FS) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			webuiWriteJSON(w, http.StatusMethodNotAllowed, webuiAPIError{"method not allowed"})
			return
		}
		upath := path.Clean("/" + r.URL.Path)
		name := strings.TrimPrefix(upath, "/")
		if name == "" {
			name = "index.html"
		}

		if data, err := fs.ReadFile(fsys, name); err == nil {
			if name == "index.html" {
				w.Header().Set("Cache-Control", "no-cache")
			} else {
				w.Header().Set("Cache-Control", "public, max-age=300")
			}
			http.ServeContent(w, r, name, time.Time{}, strings.NewReader(string(data)))
			return
		}

		// SPA fallback: unknown extension-less paths get the app shell;
		// missing assets stay 404s.
		if path.Ext(name) == "" {
			data, err := fs.ReadFile(fsys, "index.html")
			if err != nil {
				webuiWriteJSON(w, http.StatusNotFound, webuiAPIError{"not found"})
				return
			}
			w.Header().Set("Cache-Control", "no-cache")
			http.ServeContent(w, r, "index.html", time.Time{}, strings.NewReader(string(data)))
			return
		}
		http.NotFound(w, r)
	})
}

// ---------------------------------------------------------------------------
// Polling loop (status snapshot + activity events)
// ---------------------------------------------------------------------------

func (s *webuiServer) pollLoop() {
	defer s.wg.Done()
	ticker := time.NewTicker(s.cfg.PollInterval)
	defer ticker.Stop()
	s.tick()
	for {
		select {
		case <-ticker.C:
			s.tick()
		case <-s.done:
			return
		}
	}
}

func (s *webuiServer) tick() {
	count := s.cfg.Backend.BotCount()
	dist := s.cfg.Backend.BotDistribution()
	if dist == nil {
		dist = map[string]int{}
	}
	db := s.cfg.Backend.DatabaseStatus()
	now := s.cfg.Now()

	s.mu.Lock()
	primed := s.primed
	lastCount := s.lastCount
	lastDist := s.lastDist
	wasDBUp := s.dbUp
	s.primed = true
	s.lastCount = count
	s.lastDist = dist
	s.dbUp = db.Up
	s.snap = webuiSnapshot{
		Time:      now,
		UptimeSec: int64(now.Sub(s.startedAt) / time.Second),
		Bots: webuiBotsSnapshot{
			Count:        count,
			Distribution: dist,
			UpdatedAt:    now,
		},
		Database: db,
		Server: webuiServerInfo{
			Addr:            s.cfg.Addr,
			PollIntervalSec: int(s.cfg.PollInterval / time.Second),
		},
	}
	snap := s.snap
	s.mu.Unlock()

	if primed {
		if count != lastCount {
			delta := count - lastCount
			level := "success"
			verb := "increased"
			if delta < 0 {
				level = "warn"
				verb = "decreased"
			}
			s.noteEvent(level, fmt.Sprintf("bot count %s: %d → %d (%+d)", verb, lastCount, count, delta))
		} else if !webuiDistEqual(lastDist, dist) {
			s.noteEvent("info", "bot distribution changed: "+webuiDistSummary(dist))
		}
		if db.Up != wasDBUp {
			if db.Up {
				s.noteEvent("success", fmt.Sprintf("database reachable again (%d ms)", db.LatencyMs))
			} else {
				s.noteEvent("error", "database unreachable: "+db.Error)
			}
		}
	}

	s.hub.broadcast(webuiMessage{Kind: "status", Snapshot: &snap})
}

func (s *webuiServer) snapshot() webuiSnapshot {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.snap
}

// noteEvent records an activity event and pushes it to stream subscribers.
func (s *webuiServer) noteEvent(level, text string) {
	ev := s.events.add(level, text, s.cfg.Now())
	s.hub.broadcast(webuiMessage{Kind: "log", Event: &ev})
}

func (s *webuiServer) sessionJanitor() {
	defer s.wg.Done()
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		select {
		case <-ticker.C:
			s.sessions.reap()
		case <-s.done:
			return
		}
	}
}

// ---------------------------------------------------------------------------
// Small helpers
// ---------------------------------------------------------------------------

func webuiDistEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if b[k] != v {
			return false
		}
	}
	return true
}

func webuiDistSummary(dist map[string]int) string {
	keys := make([]string, 0, len(dist))
	for k := range dist {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	parts := make([]string, 0, len(keys))
	total := 0
	for _, k := range keys {
		parts = append(parts, fmt.Sprintf("%s=%d", displayName(k), dist[k]))
		total += dist[k]
	}
	return fmt.Sprintf("%d total (%s)", total, strings.Join(parts, ", "))
}

func displayName(source string) string {
	if source == "" {
		return "(unnamed)"
	}
	return source
}
