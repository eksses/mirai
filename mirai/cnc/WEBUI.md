# Mirai CnC Web UI (inbuilt, Go)

A production-quality, **read-only monitoring console** for the CnC, shipped
*inside* the CnC binary. It is written in Go, embeds its own static assets,
talks directly to the in-process CnC state and the real MySQL database, and
adds **zero changes to any existing file** — everything lives in new `webui_*.go`
files under `cnc/`.

> Scope: monitoring only. There are intentionally **no attack-launch controls
> and no arbitrary-command passthrough** — the UI never influences bot
> behaviour. It observes it.

---

## Quick start

```sh
# build exactly like before (the webui is compiled in automatically)
./build.sh                 # → release/cnc

# run with the webui enabled (default address 127.0.0.1:8080)
sudo ./release/cnc

# open the console
xdg-open http://127.0.0.1:8080/
```

Log in with the **real admin credentials** from the `users` table (the same
account the telnet console uses — `database.TryLogin`, no separate password
store).

## Configuration (environment variables)

| Variable        | Default          | Meaning                                              |
|-----------------|------------------|------------------------------------------------------|
| `WEBUI_ENABLED` | `1`              | `0` disables the webui entirely (binary behaves as before). |
| `WEBUI_ADDR`    | `127.0.0.1:8080` | Listen address. Bind `0.0.0.0:8080` to expose it.    |

The webui starts automatically from an `init()` hook (`webui_hook.go`) after
package initialisation, logs one line on startup, and shuts down gracefully on
process exit.

## What you get

* **Login** — real admin credentials (`database.TryLogin`), server-side
  sessions, per-IP rate limiting (10/min → `429` + `Retry-After`), Origin
  checks on state-changing requests.
* **Dashboard** — bot count + distribution (grouped by `Bot.source`), database
  reachability with latency, session console uptime, webui uptime.
* **Activity feed** — structured events: bot count transitions, database
  up/down flaps, login successes/failures/rate-limits, webui lifecycle.
* **Live updates** — Server-Sent Events (`GET /api/stream`) pushing a `status`
  event on every poll tick, with a `log` event for new activity entries; the
  frontend falls back to a 5-second REST poll if the stream drops.
* **Static shell** — fully self-contained (no CDNs, no fonts, no external
  requests), embedded with `go:embed`, served with a strict CSP.

## HTTP API

All endpoints return JSON. `POST` requests require the `Origin` header to match
the request host (else `403`).

| Method | Path            | Auth | Description                                    |
|--------|-----------------|------|------------------------------------------------|
| `POST` | `/api/login`    | –    | `{username,password}` → sets session cookie    |
| `POST` | `/api/logout`   | ✓    | Destroys the session                           |
| `GET`  | `/api/me`       | ✓    | `{user:{username,admin}}`                      |
| `GET`  | `/api/status`   | ✓    | Snapshot: bots, database, server, uptime       |
| `GET`  | `/api/events`   | ✓    | Recent activity events (`?since=<seq>`)        |
| `GET`  | `/api/stream`   | ✓    | SSE stream (`event: status` / `event: log`)    |
| `GET`  | `/` …           | ✓    | SPA shell + assets (extensionless paths fall back to `index.html`) |

Auth failures: `401` (bad credentials / no session), `403` (Origin), `429`
(rate-limited), `503` (database unreachable — reported distinctly so the UI can
say "backend down" instead of "wrong password").

## Security model

* **Sessions** — random 32-byte token (crypto/rand), stored server-side with a
  sliding idle timeout (30 min) and absolute lifetime (12 h). Cookie:
  `HttpOnly`, `SameSite=Strict`, `Secure` when served over TLS, `Path=/`.
* **Rate limiting** — in-memory sliding window per client IP: 10 login
  attempts/minute → `429` with `Retry-After`.
* **CSRF** — same-origin enforcement: any `POST` whose `Origin` header does
  not match the request host is rejected with `403`.
* **Headers** — `Content-Security-Policy: default-src 'self'; …`,
  `X-Content-Type-Options: nosniff`, `X-Frame-Options: DENY`,
  `Referrer-Policy: no-referrer`, `Cross-Origin-Opener-Policy: same-origin`,
  `Permissions-Policy` (camera/mic/geolocation off).
* **No secrets in the browser** — credentials are only exchanged at login; the
  session cookie is opaque and server-validated on every request.
* **Panic isolation** — any panic in a handler is recovered and answered with
  `500`; the process never dies from a bad request.

## Architecture

```
cnc/ (package main — no existing file modified)
├── webui_hook.go     init(): env config, auto-start, Database.Ping(),
│                     adapters to the real clientList + database
├── webui_status.go   snapshot model, bounded event ring, SSE hub
├── webui_auth.go     sessions, rate limiter, login/logout/me, middleware
├── webui_server.go   routes, static serving (go:embed), poll loop
├── webui_dist/       index.html, style.css, app.js, favicon.svg (embedded)
└── webui_test.go     full test suite (12 tests)
```

* `webui_status.go` owns a `webuiEventLog` (bounded ring buffer) and a
  `webuiHub` (SSE broadcaster with latest-wins semantics so a slow client can
  never block the poll loop).
* A poll goroutine ticks every 5 s, reads the live `clientList` via its
  concurrency-safe accessors (`Count()`, `Distribution()`), pings the database
  through the existing `*database` handle, diffs bot counts, and emits events.
* The backend only uses exported, concurrency-safe entry points of the existing
  code: `clientList.Count/Distribution`, `database.TryLogin`, `database.Ping`
  (added by `webui_hook.go`), and the process logger.

## Testing

```sh
go test ./cnc          # or: go test -v -run TestWebui ./cnc
```

The suite covers: login/logout lifecycle, wrong-password `401`, unauthenticated
`401`, database-down `503`, rate-limit `429` + `Retry-After`, Origin `403`,
method guards `405`, status + events after real `clientList` mutations, SSE
frame shape, static asset serving + security headers + SPA fallback, idle
session expiry (fake clock), event-log bounds, and handler panic recovery.

All three build modes are verified to keep working:

```sh
go build ./cnc                     # package build
go build cnc/*.go                  # build.sh file-list style
GO111MODULE=off GOPATH=... go build cnc/*.go   # legacy GOPATH mode
```

## Lab / E2E verification notes

The UI has been exercised end-to-end against the real CnC binary with:

* a **MySQL-protocol test server** (`mysql-mimic`, test-harness only — not part
  of the repository) answering the exact queries `database.go` issues, so
  `TryLogin` runs the real prepared-statement path;
* **simulated devices** speaking the real bot handshake from `bot/main.c`
  (4-byte header + length-prefixed id, 2-byte keepalives), including a pacing
  delay between handshake writes — on loopback the two writes otherwise
  coalesce into one TCP segment, which the CnC's parser (by design, unchanged)
  treats as an admin login attempt rather than a bot registration;
* the **telnet admin console** regression-tested alongside (login + `botcount`
  output matches the webui distribution exactly).

Verified end-to-end: unauthenticated `401` → real-credential login `200` +
session cookie → live dashboard (6 bots, distribution, DB up) → SSE status
events → activity log → logout.
