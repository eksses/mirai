# CnC Lab Console — Web UI for the Mirai CnC

A clean, professional **read-only monitoring dashboard** for the Mirai CnC in
isolated lab environments. It runs as a **sidecar**: a separate Node.js program
that observes the CnC from the outside.

> **The original source is untouched.** No file in `mirai/`, `loader/`,
> `dlr/` or `scripts/` is modified, rebuilt or replaced — everything lives
> in this `webui/` folder, so the real code keeps working exactly as before.

> ⚠️ **Lab research use only.** This dashboard is intentionally **read-only**:
> it never launches attacks, never relays commands, and exposes no
> command-execution endpoint. The only command it can ever send to the CnC is
> the `botcount` status query. Do not use this against real systems.

---

## What you get

| Area | Contents |
|---|---|
| **KPI row** | Bots online, CnC telnet port health (+ latency), CnC API port health, admin session state |
| **Bot distribution** | Connected bots grouped by source id, as animated bars with counts and percentages |
| **Activity feed** | Live tail of the CnC stdout log plus console/session events |
| **Status banner** | Contextual hints when the CnC is down, credentials are missing, or login fails |

The UI is fully self-hosted (no CDNs, no npm dependencies) so it works in
air-gapped lab networks. Dark, responsive, single page.

```
Browser ──HTTP──> webui/server.js ──probes──> CnC :23 (telnet)  /  CnC :101 (api)
                        │
                        └──admin session──> CnC :23  (login → "botcount" → exit)
```

## Requirements

- Node.js ≥ 18 (no npm install needed — zero dependencies)
- For **live mode**: a running CnC and an admin account in its database
  (`users.admin = 1`), same as you would use for the normal admin console

## Quick start

### Demo mode (no CnC needed)

```bash
cd webui
npm run demo          # or: node server.js --mock
```

Opens on <http://localhost:8080> with an embedded mock CnC and sample data
(the header shows a **DEMO** badge). Nothing real is contacted.

### Live mode (against a running CnC)

```bash
cd webui
ADMIN_USER=root ADMIN_PASS=password \
CNC_HOST=127.0.0.1 CNC_TELNET_PORT=23 CNC_API_PORT=101 \
node server.js
```

Optional: tail the CnC's stdout for the activity feed:

```bash
# terminal 1 (from the directory the CnC runs in)
./cnc 2>&1 | tee /tmp/cnc.log
# terminal 2
CNC_LOG=/tmp/cnc.log ADMIN_USER=... ADMIN_PASS=... node server.js
```

## Configuration

| Env variable | Default | Purpose |
|---|---|---|
| `PORT` | `8080` | Web UI listen port (`--port N` also works) |
| `BIND_HOST` | `0.0.0.0` | Bind address |
| `CNC_HOST` | `127.0.0.1` | CnC host |
| `CNC_TELNET_PORT` | `23` | CnC telnet/admin port |
| `CNC_API_PORT` | `101` | CnC API port |
| `ADMIN_USER` / `ADMIN_PASS` | — | Admin console credentials for the read-only session (account needs `admin=1`) |
| `CNC_LOG` | — | Path to the CnC stdout log to tail |
| `REFRESH_SEC` | `8` | Background refresh interval |
| `WEBUI_USER` / `WEBUI_PASS` | — | Optional basic auth for the dashboard itself |
| `DEMO=1` | — | Same as `--mock` |

## HTTP API

| Endpoint | Returns |
|---|---|
| `GET /api/status` | Snapshot: port probes, session state, bot count + distribution |
| `GET /api/events?limit=N` | Recent activity events (JSON) |

Both are read-only JSON; static assets are served from `public/`.

## Development

```bash
npm test        # node:test suite — protocol client, ANSI/telnet parsing, mock CnC
```

Layout:

```
webui/
├── server.js            # HTTP entry point (static + API + optional basic auth)
├── lib/
│   ├── config.js        # env/flag configuration
│   ├── ansi.js          # telnet IAC / ANSI / OSC stripping, title parsing
│   ├── admin-client.js  # read-only admin console client (login → botcount)
│   ├── monitor.js       # background poller → immutable status snapshot
│   ├── events.js        # activity ring buffer + CnC log tailer
│   └── mock-cnc.js      # embedded mock CnC for demo mode & tests
├── public/              # dashboard (index.html, style.css, app.js, favicon)
└── test/                # node:test suite
```

### How it stays out of the real code's way

- Talks to the CnC **only over the network** (port probes + one admin
  session), exactly like a human operator would — no imports, no patches.
- The admin client hardcodes the single read-only command `botcount`;
  there is no code path that can send anything else.
- The dashboard renders data only through `textContent` (no HTML injection),
  has CSP headers, optional basic auth, and blocks path traversal.

## Scope & disclaimer

Monitoring and lab-education tooling for the leaked Mirai source. It provides
**no attack functionality**. Unauthorized use against networks you do not own
or have permission to test is illegal.
