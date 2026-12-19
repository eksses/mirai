'use strict';

/**
 * Minimal, read-only client for the CnC admin console (port 23).
 *
 * It performs the same login dance a human would (username / password
 * prompts, spinner, banner) and afterwards ONLY ever issues the
 * read-only "botcount" status command. There is deliberately no way to
 * send arbitrary commands or attack commands through this module.
 */
const net = require('net');
const { decode } = require('./ansi');

class TimeoutError extends Error {
  constructor(msg) {
    super(msg);
    this.name = 'TimeoutError';
  }
}

class LoginError extends Error {
  constructor(msg) {
    super(msg);
    this.name = 'LoginError';
  }
}

// Text the CnC writes when credentials are rejected
const LOGIN_FAIL_RE = /произошла неизвестная ошибка|нажмите любую клавишу/;

function escapeRe(s) {
  return String(s).replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
}

class AdminClient {
  constructor({
    host,
    port,
    username,
    password,
    connectTimeoutMs = 5000,
    loginTimeoutMs = 20000,
    commandTimeoutMs = 15000,
  }) {
    this.host = host;
    this.port = port;
    this.username = username;
    this.password = password;
    this.connectTimeoutMs = connectTimeoutMs;
    this.loginTimeoutMs = loginTimeoutMs;
    this.commandTimeoutMs = commandTimeoutMs;

    this.sock = null;
    this.raw = Buffer.alloc(0);
    this.closed = false;
    this.loggedIn = false;
    this.since = null;
    this.titleCount = null; // last bot count seen in the title heartbeat
  }

  connect() {
    return new Promise((resolve, reject) => {
      const sock = net.connect({ host: this.host, port: this.port });
      sock.setNoDelay(true);
      let settled = false;

      const timer = setTimeout(() => {
        if (settled) return;
        settled = true;
        sock.destroy();
        reject(new TimeoutError(`connection to ${this.host}:${this.port} timed out`));
      }, this.connectTimeoutMs);

      sock.once('connect', () => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        this.sock = sock;
        this.closed = false;
        // Keep-alive handlers: errors while idle must never crash the process.
        sock.on('error', () => {});
        sock.on('close', () => {
          this.closed = true;
        });
        resolve();
      });
      sock.once('error', (err) => {
        if (settled) return;
        settled = true;
        clearTimeout(timer);
        reject(err);
      });
    });
  }

  /**
   * Wait until `pattern` matches the cleaned output stream.
   * Raw bytes accumulate in this.raw (ANSI/telnet/OSC stripped on decode).
   */
  _readUntil(pattern, { timeoutMs = 15000, failPattern = null } = {}) {
    return new Promise((resolve, reject) => {
      if (this.closed || !this.sock || this.sock.destroyed) {
        reject(new Error('connection to CnC is closed'));
        return;
      }

      let done = false;
      let timer = null;

      const cleanup = () => {
        done = true;
        if (timer) clearTimeout(timer);
        this.sock.removeListener('data', onData);
        this.sock.removeListener('error', onError);
        this.sock.removeListener('close', onClose);
      };

      const attempt = () => {
        const { text, titleCount } = decode(this.raw);
        if (titleCount !== null) this.titleCount = titleCount;

        if (failPattern && failPattern.test(text)) {
          cleanup();
          reject(new LoginError('CnC rejected the admin credentials'));
          return;
        }

        const m = pattern.exec(text);
        if (m) {
          cleanup();
          resolve({ text, match: m });
          return;
        }

        // Defensive cap: drop the oldest data if the stream ever runs away
        // (titles arrive every second while a session sits idle).
        if (this.raw.length > 1024 * 1024) {
          this.raw = this.raw.subarray(this.raw.length - 65536);
        }
      };

      const onData = (chunk) => {
        if (done) return;
        this.raw = Buffer.concat([this.raw, chunk]);
        attempt();
      };
      const onError = (err) => {
        if (done) return;
        cleanup();
        reject(err);
      };
      const onClose = () => {
        if (done) return;
        cleanup();
        reject(new Error('connection closed by CnC'));
      };

      timer = setTimeout(() => {
        if (done) return;
        cleanup();
        reject(new TimeoutError(`timed out waiting for ${String(pattern)}`));
      }, timeoutMs);

      this.sock.on('data', onData);
      this.sock.on('error', onError);
      this.sock.on('close', onClose);

      attempt(); // data may already be buffered from a previous wait
    });
  }

  _write(data) {
    if (this.closed || !this.sock || this.sock.destroyed) {
      throw new Error('connection to CnC is closed');
    }
    this.sock.write(data);
  }

  _promptPattern() {
    return new RegExp(escapeRe(this.username) + '@botnet# ');
  }

  /** Perform the admin console login handshake. */
  async login() {
    // Header banner + "пользователь: " prompt
    await this._readUntil(/пользователь/, { timeoutMs: this.loginTimeoutMs });
    this._write(this.username + '\n');

    // "пароль: " prompt
    await this._readUntil(/пароль/, { timeoutMs: 10000 });
    this._write(this.password + '\n');

    // Spinner (~4.5 s) + login result, ending at the shell prompt.
    await this._readUntil(this._promptPattern(), {
      timeoutMs: this.loginTimeoutMs,
      failPattern: LOGIN_FAIL_RE,
    });

    this.raw = Buffer.alloc(0);
    this.loggedIn = true;
    this.since = Date.now();
  }

  /**
   * Issue the read-only "botcount" status command and return the body
   * between the echoed command and the next prompt.
   */
  async botcount() {
    if (!this.loggedIn) throw new Error('admin session is not logged in');
    const cmd = 'botcount'; // hardcoded: this is the only command ever sent
    this._write(cmd + '\n');

    const { text, match } = await this._readUntil(this._promptPattern(), {
      timeoutMs: this.commandTimeoutMs,
    });

    let body = text.slice(0, match.index);
    const echo = cmd + '\r\n';
    if (body.startsWith(echo)) body = body.slice(echo.length);
    else if (body.startsWith(cmd)) body = body.slice(cmd.length);

    this.raw = Buffer.alloc(0);
    return body;
  }

  close() {
    this.loggedIn = false;
    this.closed = true;
    this.raw = Buffer.alloc(0);
    if (this.sock) {
      try {
        this.sock.destroy();
      } catch (_) {
        /* ignore */
      }
      this.sock = null;
    }
  }
}

/**
 * Parse the output of the admin "botcount" command into
 * { distribution: {source: n}, count, error }.
 */
function parseBotcount(body) {
  const distribution = {};
  let count = 0;
  const errors = [];

  for (const rawLine of String(body).split(/\r?\n/)) {
    const line = rawLine.trim();
    if (!line) continue;
    const m = line.match(/^(.*):\s*(\d+)$/);
    if (m) {
      const name = m[1].trim() || '(unnamed)';
      const n = parseInt(m[2], 10);
      if (Number.isFinite(n)) {
        distribution[name] = (distribution[name] || 0) + n;
        count += n;
      }
    } else {
      errors.push(line);
    }
  }

  return {
    distribution,
    count,
    error: errors.length ? errors.join(' ') : null,
  };
}

module.exports = { AdminClient, parseBotcount, TimeoutError, LoginError };
