'use strict';

/**
 * Background monitor: probes the CnC ports, keeps one long-lived
 * read-only admin session open, refreshes the bot statistics, and
 * publishes an immutable snapshot that the HTTP layer serves as JSON.
 */
const net = require('net');
const { AdminClient, parseBotcount } = require('./admin-client');
const { LogTailer } = require('./events');

function sleep(ms) {
  return new Promise((r) => setTimeout(r, ms));
}

function probe(host, port, timeoutMs) {
  return new Promise((resolve) => {
    const start = process.hrtime.bigint();
    const sock = net.connect({ host, port });
    let settled = false;

    const finish = (ok, error) => {
      if (settled) return;
      settled = true;
      try {
        sock.destroy();
      } catch (_) {
        /* ignore */
      }
      const ms = Math.round(Number(process.hrtime.bigint() - start) / 1e6);
      resolve(
        ok
          ? { reachable: true, latencyMs: ms, error: null }
          : { reachable: false, latencyMs: null, error }
      );
    };

    sock.setTimeout(timeoutMs, () => finish(false, 'timeout'));
    sock.once('connect', () => finish(true));
    sock.once('error', (err) => finish(false, err.code || err.message));
  });
}

function initialSnapshot(cfg) {
  return {
    mode: cfg.mock ? 'demo' : 'live',
    now: Date.now(),
    uptimeSec: 0,
    refreshSec: cfg.refreshSec,
    target: {
      host: cfg.cncHost,
      telnetPort: cfg.cncTelnetPort,
      apiPort: cfg.cncApiPort,
    },
    cnc: {
      telnet: { reachable: false, latencyMs: null, error: 'not probed yet' },
      api: { reachable: false, latencyMs: null, error: 'not probed yet' },
    },
    session: {
      loggedIn: false,
      username: cfg.adminUser || null,
      since: null,
      error: null,
    },
    bots: {
      count: null,
      countSource: null,
      distribution: {},
      updatedAt: null,
      error: null,
    },
    logTail: cfg.cncLog ? { path: cfg.cncLog } : null,
  };
}

class Monitor {
  constructor(cfg, feed) {
    this.cfg = cfg;
    this.feed = feed;
    this.startedAt = Date.now();
    this.client = null;
    this.prev = {}; // key -> { ok, at } for state-transition events
    this.snapshot = initialSnapshot(cfg);
    this.stopped = false;
    this.loopPromise = null;
    this.tailer = null;
  }

  start() {
    if (this.cfg.cncLog) {
      this.tailer = new LogTailer(this.cfg.cncLog, this.feed);
      this.tailer.start();
    }
    this.loopPromise = this._loop();
  }

  async stop() {
    this.stopped = true;
    if (this.loopPromise) {
      try {
        await this.loopPromise;
      } catch (_) {
        /* ignore */
      }
    }
    if (this.tailer) this.tailer.stop();
    if (this.client) {
      this.client.close();
      this.client = null;
    }
  }

  getSnapshot() {
    return this.snapshot;
  }

  async _loop() {
    while (!this.stopped) {
      try {
        await this._tick();
      } catch (err) {
        this.feed.push({
          level: 'error',
          source: 'webui',
          text: `monitor error: ${err.message}`,
        });
      }
      await sleep(this.cfg.refreshSec * 1000);
    }
  }

  /** Record a state transition into the feed (never spam repeated states). */
  _note(key, ok, text, level) {
    const prev = this.prev[key];
    this.prev[key] = { ok, at: Date.now() };
    if (prev && prev.ok === ok) return;
    this.feed.push({ level, source: 'webui', text });
  }

  async _tick() {
    const cfg = this.cfg;
    const [telnet, api] = await Promise.all([
      probe(cfg.cncHost, cfg.cncTelnetPort, cfg.probeTimeoutMs),
      probe(cfg.cncHost, cfg.cncApiPort, cfg.probeTimeoutMs),
    ]);

    this._note(
      'telnet',
      telnet.reachable,
      telnet.reachable
        ? `CnC telnet port ${cfg.cncTelnetPort} reachable on ${cfg.cncHost}`
        : `CnC telnet port ${cfg.cncTelnetPort} unreachable (${telnet.error})`,
      telnet.reachable ? 'success' : 'error'
    );
    this._note(
      'api',
      api.reachable,
      api.reachable
        ? `CnC API port ${cfg.cncApiPort} reachable`
        : `CnC API port ${cfg.cncApiPort} unreachable (${api.error})`,
      api.reachable ? 'info' : 'error'
    );

    const session = {
      loggedIn: false,
      username: cfg.adminUser || null,
      since: null,
      error: null,
    };
    const bots = {
      count: null,
      countSource: null,
      distribution: {},
      updatedAt: null,
      error: null,
    };

    if (!cfg.adminUser || !cfg.adminPass) {
      bots.error =
        'Set ADMIN_USER and ADMIN_PASS to read bot statistics (the account must have admin=1).';
      session.error = 'credentials not configured';
    } else {
      try {
        if (!this.client) {
          const c = new AdminClient({
            host: cfg.cncHost,
            port: cfg.cncTelnetPort,
            username: cfg.adminUser,
            password: cfg.adminPass,
          });
          await c.connect();
          await c.login();
          this.client = c;
          this.feed.push({
            level: 'success',
            source: 'webui',
            text: `admin session established (${cfg.adminUser}) — read-only`,
          });
        }

        const body = await this.client.botcount();
        const parsed = parseBotcount(body);

        if (parsed.error) {
          bots.error = parsed.error;
        }
        if (!parsed.error || parsed.count > 0) {
          bots.count = parsed.count;
          bots.countSource = 'distribution';
          bots.distribution = parsed.distribution;
          bots.updatedAt = Date.now();
        } else if (this.client.titleCount !== null) {
          // Fallback: the console title heartbeat carries the (possibly
          // capped) bot count even when "botcount" is not permitted.
          bots.count = this.client.titleCount;
          bots.countSource = 'title';
          bots.updatedAt = Date.now();
        }

        session.loggedIn = true;
        session.since = this.client.since;
        this._note('session', true, 'admin session healthy', 'success');
      } catch (err) {
        if (this.client) {
          this.client.close();
          this.client = null;
        }
        session.error = err.message;
        bots.error = `admin query failed: ${err.message}`;
        this._note('session', false, `admin session problem: ${err.message}`, 'error');
      }
    }

    this.snapshot = {
      mode: cfg.mock ? 'demo' : 'live',
      now: Date.now(),
      uptimeSec: Math.floor((Date.now() - this.startedAt) / 1000),
      refreshSec: cfg.refreshSec,
      target: {
        host: cfg.cncHost,
        telnetPort: cfg.cncTelnetPort,
        apiPort: cfg.cncApiPort,
      },
      cnc: { telnet, api },
      session,
      bots,
      logTail: cfg.cncLog ? { path: cfg.cncLog } : null,
    };
  }
}

module.exports = { Monitor, probe };
