//go:build go1.16
// +build go1.16

package main

// webui_status.go — live status model: backend interfaces, event log,
// status snapshots and the SSE fan-out hub.
//
// Everything here reads the CnC through small interfaces; webui_hook.go
// wires them to the real clientList and database.

import (
	"errors"
	"sync"
	"time"
)

// ---------------------------------------------------------------------------
// Interfaces (implemented in webui_hook.go against the real CnC state)
// ---------------------------------------------------------------------------

// webuiDatabaseStatus is a probe result for the backing MySQL server.
type webuiDatabaseStatus struct {
	Up        bool   `json:"up"`
	LatencyMs int64  `json:"latencyMs,omitempty"`
	Error     string `json:"error,omitempty"`
}

// webuiBackend is the live, read-only view of the CnC the dashboard uses.
type webuiBackend interface {
	BotCount() int
	BotDistribution() map[string]int
	DatabaseStatus() webuiDatabaseStatus
}

// webuiCredentials is the result of a successful console login.
type webuiCredentials struct {
	Username string
	Admin    bool
	MaxBots  int
}

// webuiAuthenticator validates console credentials (users table).
type webuiAuthenticator interface {
	Authenticate(username, password string) (webuiCredentials, error)
}

var (
	webuiErrInvalidCredentials = errors.New("invalid username or password")
	webuiErrAuthUnavailable    = errors.New("authentication backend unavailable")
)

// ---------------------------------------------------------------------------
// Event log
// ---------------------------------------------------------------------------

// webuiEvent is one entry of the dashboard activity feed.
type webuiEvent struct {
	Seq   int64     `json:"seq"`
	Time  time.Time `json:"time"`
	Level string    `json:"level"` // info | success | warn | error
	Text  string    `json:"text"`
}

// webuiEventLog is a bounded, monotonically-sequenced ring of events.
type webuiEventLog struct {
	mu      sync.Mutex
	events  []webuiEvent
	nextSeq int64
	limit   int
}

func newWebuiEventLog(limit int) *webuiEventLog {
	if limit <= 0 {
		limit = 500
	}
	return &webuiEventLog{limit: limit}
}

func (l *webuiEventLog) add(level, text string, at time.Time) webuiEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.nextSeq++
	ev := webuiEvent{Seq: l.nextSeq, Time: at, Level: level, Text: text}
	l.events = append(l.events, ev)
	if len(l.events) > l.limit {
		l.events = l.events[len(l.events)-l.limit:]
	}
	return ev
}

// since returns events with Seq > seq, oldest first, at most limit entries.
func (l *webuiEventLog) since(seq int64, limit int) []webuiEvent {
	l.mu.Lock()
	defer l.mu.Unlock()
	out := make([]webuiEvent, 0, 32)
	for i := len(l.events) - 1; i >= 0; i-- {
		if l.events[i].Seq > seq {
			out = append(out, l.events[i])
		} else {
			break
		}
	}
	// reverse to oldest-first
	for i, j := 0, len(out)-1; i < j; i, j = i+1, j-1 {
		out[i], out[j] = out[j], out[i]
	}
	if limit > 0 && len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out
}

func (l *webuiEventLog) recent(limit int) []webuiEvent {
	return l.since(0, limit)
}

// ---------------------------------------------------------------------------
// Snapshot
// ---------------------------------------------------------------------------

type webuiBotsSnapshot struct {
	Count        int            `json:"count"`
	Distribution map[string]int `json:"distribution"`
	UpdatedAt    time.Time      `json:"updatedAt"`
}

type webuiServerInfo struct {
	Addr            string `json:"addr"`
	PollIntervalSec int    `json:"pollIntervalSec"`
}

type webuiSnapshot struct {
	Time      time.Time            `json:"time"`
	UptimeSec int64                `json:"uptimeSec"`
	Bots      webuiBotsSnapshot    `json:"bots"`
	Database  webuiDatabaseStatus  `json:"database"`
	Server    webuiServerInfo      `json:"server"`
}

// ---------------------------------------------------------------------------
// SSE hub
// ---------------------------------------------------------------------------

// webuiMessage is what the stream pushes: either a fresh status snapshot
// or a new activity event.
type webuiMessage struct {
	Kind     string         `json:"kind"` // status | log
	Snapshot *webuiSnapshot `json:"-"`
	Event    *webuiEvent    `json:"-"`
}

// webuiHub fans messages out to SSE subscribers with latest-wins semantics
// so a slow client never blocks the poller.
type webuiHub struct {
	mu   sync.Mutex
	subs map[chan webuiMessage]struct{}
}

func newWebuiHub() *webuiHub {
	return &webuiHub{subs: make(map[chan webuiMessage]struct{})}
}

func (h *webuiHub) subscribe() chan webuiMessage {
	ch := make(chan webuiMessage, 1)
	h.mu.Lock()
	h.subs[ch] = struct{}{}
	h.mu.Unlock()
	return ch
}

func (h *webuiHub) unsubscribe(ch chan webuiMessage) {
	h.mu.Lock()
	if _, ok := h.subs[ch]; ok {
		delete(h.subs, ch)
		close(ch)
	}
	h.mu.Unlock()
}

func (h *webuiHub) broadcast(msg webuiMessage) {
	h.mu.Lock()
	defer h.mu.Unlock()
	for ch := range h.subs {
		select {
		case ch <- msg:
		default:
			// channel full: drop the stale message, enqueue the fresh one
			select {
			case <-ch:
			default:
			}
			select {
			case ch <- msg:
			default:
			}
		}
	}
}

func (h *webuiHub) subscribers() int {
	h.mu.Lock()
	defer h.mu.Unlock()
	return len(h.subs)
}
