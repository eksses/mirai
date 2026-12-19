//go:build go1.16
// +build go1.16

package main

// webui_auth.go — server-side sessions, login/logout handlers, login rate
// limiting and the authentication middleware.

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"sync"
	"time"
)

const webuiSessionCookie = "mirai_webui_session"

// ---------------------------------------------------------------------------
// Sessions
// ---------------------------------------------------------------------------

type webuiSession struct {
	Username  string
	Admin     bool
	MaxBots   int
	IP        string
	CreatedAt time.Time
	LastSeen  time.Time
}

type webuiSessionStore struct {
	mu       sync.Mutex
	sessions map[string]*webuiSession
	idleTTL  time.Duration
	absTTL   time.Duration
	now      func() time.Time
}

func newWebuiSessionStore(idleTTL, absTTL time.Duration, now func() time.Time) *webuiSessionStore {
	if now == nil {
		now = time.Now
	}
	return &webuiSessionStore{
		sessions: make(map[string]*webuiSession),
		idleTTL:  idleTTL,
		absTTL:   absTTL,
		now:      now,
	}
}

func (s *webuiSessionStore) create(username string, admin bool, maxBots int, ip string) (string, *webuiSession) {
	raw := make([]byte, 32)
	if _, err := rand.Read(raw); err != nil {
		// crypto/rand failing is fatal for session security; fall back to a
		// time-based token rather than a predictable static one.
		token := fmt.Sprintf("%x", []byte(fmt.Sprintf("%d-%s-%d", s.now().UnixNano(), username, len(s.sessions))))
		return token, s.put(token, username, admin, maxBots, ip)
	}
	token := hex.EncodeToString(raw)
	return token, s.put(token, username, admin, maxBots, ip)
}

func (s *webuiSessionStore) put(token, username string, admin bool, maxBots int, ip string) *webuiSession {
	sess := &webuiSession{
		Username:  username,
		Admin:     admin,
		MaxBots:   maxBots,
		IP:        ip,
		CreatedAt: s.now(),
		LastSeen:  s.now(),
	}
	s.mu.Lock()
	s.sessions[token] = sess
	s.mu.Unlock()
	return sess
}

// get returns the session for token, honouring idle and absolute expiry.
func (s *webuiSessionStore) get(token string) (*webuiSession, bool) {
	if token == "" {
		return nil, false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	sess, ok := s.sessions[token]
	if !ok {
		return nil, false
	}
	now := s.now()
	if now.Sub(sess.LastSeen) > s.idleTTL || now.Sub(sess.CreatedAt) > s.absTTL {
		delete(s.sessions, token)
		return nil, false
	}
	sess.LastSeen = now
	return sess, true
}

func (s *webuiSessionStore) delete(token string) {
	s.mu.Lock()
	delete(s.sessions, token)
	s.mu.Unlock()
}

func (s *webuiSessionStore) reap() {
	s.mu.Lock()
	defer s.mu.Unlock()
	now := s.now()
	for token, sess := range s.sessions {
		if now.Sub(sess.LastSeen) > s.idleTTL || now.Sub(sess.CreatedAt) > s.absTTL {
			delete(s.sessions, token)
		}
	}
}

func (s *webuiSessionStore) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.sessions)
}

// ---------------------------------------------------------------------------
// Login rate limiting (per client IP, sliding window)
// ---------------------------------------------------------------------------

type webuiRateLimiter struct {
	mu     sync.Mutex
	hits   map[string][]time.Time
	limit  int
	window time.Duration
	now    func() time.Time
}

func newWebuiRateLimiter(limit int, window time.Duration, now func() time.Time) *webuiRateLimiter {
	if now == nil {
		now = time.Now
	}
	return &webuiRateLimiter{
		hits:   make(map[string][]time.Time),
		limit:  limit,
		window: window,
		now:    now,
	}
}

// allow records an attempt and reports whether it is within the limit.
func (r *webuiRateLimiter) allow(key string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	now := r.now()
	cutoff := now.Add(-r.window)
	kept := r.hits[key][:0]
	for _, t := range r.hits[key] {
		if t.After(cutoff) {
			kept = append(kept, t)
		}
	}
	if len(kept) >= r.limit {
		r.hits[key] = kept
		return false
	}
	r.hits[key] = append(kept, now)
	// opportunistic cleanup so the map cannot grow unbounded
	if len(r.hits) > 4096 {
		for k, v := range r.hits {
			stale := true
			for _, t := range v {
				if t.After(cutoff) {
					stale = false
					break
				}
			}
			if stale {
				delete(r.hits, k)
			}
		}
	}
	return true
}

// ---------------------------------------------------------------------------
// Request helpers
// ---------------------------------------------------------------------------

func webuiClientIP(r *http.Request) string {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		return r.RemoteAddr
	}
	return host
}

// webuiSameOrigin rejects cross-site state-changing requests. Browsers
// always send Origin on POST; non-browser clients (curl) send none.
func webuiSameOrigin(r *http.Request) bool {
	origin := r.Header.Get("Origin")
	if origin == "" {
		return true
	}
	// origin is like scheme://host[:port]
	i := strings.Index(origin, "://")
	if i < 0 {
		return false
	}
	hostpart := origin[i+3:]
	if h := r.Host; h != "" {
		return hostpart == h || hostpart == stripDefaultPort(h)
	}
	return false
}

func stripDefaultPort(hostport string) string {
	if strings.HasSuffix(hostport, ":80") || strings.HasSuffix(hostport, ":443") {
		if i := strings.LastIndex(hostport, ":"); i > 0 {
			return hostport[:i]
		}
	}
	return hostport
}

func webuiWriteJSON(w http.ResponseWriter, code int, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}

type webuiAPIError struct {
	Error string `json:"error"`
}

// ---------------------------------------------------------------------------
// Handlers
// ---------------------------------------------------------------------------

// handleLogin: POST /api/login  {username, password}
func (s *webuiServer) handleLogin(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		webuiWriteJSON(w, http.StatusMethodNotAllowed, webuiAPIError{"method not allowed"})
		return
	}
	if !webuiSameOrigin(r) {
		webuiWriteJSON(w, http.StatusForbidden, webuiAPIError{"cross-origin request rejected"})
		return
	}

	ip := webuiClientIP(r)
	if !s.limiter.allow(ip) {
		s.noteEvent("warn", fmt.Sprintf("login rate limit triggered for %s", ip))
		w.Header().Set("Retry-After", fmt.Sprintf("%d", int(s.limiter.window.Seconds())))
		webuiWriteJSON(w, http.StatusTooManyRequests, webuiAPIError{"too many login attempts, try again later"})
		return
	}

	var req struct {
		Username string `json:"username"`
		Password string `json:"password"`
	}
	r.Body = http.MaxBytesReader(w, r.Body, 4096)
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		webuiWriteJSON(w, http.StatusBadRequest, webuiAPIError{"invalid request body"})
		return
	}
	req.Username = strings.TrimSpace(req.Username)
	if req.Username == "" || req.Password == "" {
		webuiWriteJSON(w, http.StatusUnauthorized, webuiAPIError{webuiErrInvalidCredentials.Error()})
		return
	}

	creds, err := s.cfg.Authenticator.Authenticate(req.Username, req.Password)
	switch {
	case err == nil:
		// ok
	case errors.Is(err, webuiErrAuthUnavailable):
		s.noteEvent("error", "login rejected: authentication backend unavailable")
		webuiWriteJSON(w, http.StatusServiceUnavailable, webuiAPIError{webuiErrAuthUnavailable.Error()})
		return
	case errors.Is(err, webuiErrInvalidCredentials):
		s.noteEvent("warn", fmt.Sprintf("login failed for '%s' from %s", truncateForLog(req.Username), ip))
		webuiWriteJSON(w, http.StatusUnauthorized, webuiAPIError{webuiErrInvalidCredentials.Error()})
		return
	default:
		s.cfg.Logger.Printf("[webui] authenticate error: %v", err)
		s.noteEvent("error", "login failed: internal authentication error")
		webuiWriteJSON(w, http.StatusInternalServerError, webuiAPIError{"internal error"})
		return
	}

	token, _ := s.sessions.create(creds.Username, creds.Admin, creds.MaxBots, ip)
	cookie := &http.Cookie{
		Name:     webuiSessionCookie,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
		MaxAge:   int(s.sessions.absTTL.Seconds()),
	}
	http.SetCookie(w, cookie)

	level := "info"
	if creds.Admin {
		level = "success"
	}
	s.noteEvent(level, fmt.Sprintf("login succeeded: %s (%s)", creds.Username, ip))
	webuiWriteJSON(w, http.StatusOK, map[string]interface{}{
		"user": map[string]interface{}{
			"username": creds.Username,
			"admin":    creds.Admin,
			"maxBots":  creds.MaxBots,
		},
	})
}

// handleLogout: POST /api/logout
func (s *webuiServer) handleLogout(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		webuiWriteJSON(w, http.StatusMethodNotAllowed, webuiAPIError{"method not allowed"})
		return
	}
	if !webuiSameOrigin(r) {
		webuiWriteJSON(w, http.StatusForbidden, webuiAPIError{"cross-origin request rejected"})
		return
	}
	sess, ok := s.sessionFromRequest(r)
	if ok {
		if c, err := r.Cookie(webuiSessionCookie); err == nil {
			s.sessions.delete(c.Value)
		}
		s.noteEvent("info", fmt.Sprintf("logout: %s", sess.Username))
	}
	http.SetCookie(w, &http.Cookie{
		Name:     webuiSessionCookie,
		Value:    "",
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   r.TLS != nil,
		MaxAge:   -1,
	})
	webuiWriteJSON(w, http.StatusOK, map[string]bool{"ok": true})
}

// handleMe: GET /api/me
func (s *webuiServer) handleMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		webuiWriteJSON(w, http.StatusMethodNotAllowed, webuiAPIError{"method not allowed"})
		return
	}
	sess, ok := s.sessionFromRequest(r)
	if !ok {
		webuiWriteJSON(w, http.StatusUnauthorized, webuiAPIError{"unauthorized"})
		return
	}
	webuiWriteJSON(w, http.StatusOK, map[string]interface{}{
		"user": map[string]interface{}{
			"username": sess.Username,
			"admin":    sess.Admin,
			"maxBots":  sess.MaxBots,
		},
	})
}

func (s *webuiServer) sessionFromRequest(r *http.Request) (*webuiSession, bool) {
	c, err := r.Cookie(webuiSessionCookie)
	if err != nil {
		return nil, false
	}
	return s.sessions.get(c.Value)
}

// requireAuth wraps a JSON API handler with session authentication.
func (s *webuiServer) requireAuth(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if _, ok := s.sessionFromRequest(r); !ok {
			webuiWriteJSON(w, http.StatusUnauthorized, webuiAPIError{"unauthorized"})
			return
		}
		next(w, r)
	}
}

func truncateForLog(v string) string {
	const max = 64
	v = strings.Map(func(r rune) rune {
		if r < 0x20 || r == 0x7f {
			return -1
		}
		return r
	}, v)
	if len(v) > max {
		return v[:max] + "…"
	}
	return v
}
