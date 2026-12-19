'use strict';

/**
 * In-memory ring buffer of activity events shown in the dashboard's
 * "Activity" feed, plus an optional tailer for the CnC's stdout log.
 */
const fs = require('fs');
const { decode } = require('./ansi');

const MAX_LINE_BYTES = 256 * 1024; // cap when re-reading after rotation

class EventFeed {
  constructor(limit = 500) {
    this.limit = limit;
    this.items = [];
  }

  push({ level = 'info', source = 'webui', text, t = Date.now() }) {
    this.items.push({
      t,
      level,
      source,
      text: String(text).slice(0, 500),
    });
    if (this.items.length > this.limit) {
      this.items.splice(0, this.items.length - this.limit);
    }
  }

  list(limit = 150) {
    const n = Math.max(1, Math.min(parseInt(limit, 10) || 150, this.limit));
    return this.items.slice(-n);
  }
}

/**
 * Tails the CnC's stdout (e.g. `./cnc 2>&1 > cnc.log`) and feeds new
 * lines into the EventFeed. Read-only; never writes to the log file.
 */
class LogTailer {
  constructor(filePath, feed, { intervalMs = 2000 } = {}) {
    this.filePath = filePath;
    this.feed = feed;
    this.intervalMs = intervalMs;
    this.pos = null; // start at "last 4 KB" on first sight of the file
    this.timer = null;
    this.warnedMissing = false;
  }

  start() {
    this.timer = setInterval(() => {
      try {
        this.tick();
      } catch (err) {
        this.feed.push({
          level: 'error',
          source: 'webui',
          text: `log tail error: ${err.message}`,
        });
      }
    }, this.intervalMs);
    if (this.timer.unref) this.timer.unref();
  }

  stop() {
    if (this.timer) clearInterval(this.timer);
    this.timer = null;
  }

  tick() {
    let stat;
    try {
      stat = fs.statSync(this.filePath);
    } catch (_) {
      if (!this.warnedMissing) {
        this.warnedMissing = true;
        this.feed.push({
          level: 'warn',
          source: 'webui',
          text: `waiting for CnC log file: ${this.filePath}`,
        });
      }
      return;
    }

    if (this.pos === null) {
      // First sight: replay only the tail for context.
      this.pos = Math.max(0, stat.size - 4096);
      this.warnedMissing = false;
    }
    if (stat.size < this.pos) {
      // Rotation / truncation — jump to (near) the end of the new file.
      this.pos = Math.max(0, stat.size - 4096);
    }
    if (stat.size === this.pos) return;

    let from = this.pos;
    if (stat.size - from > MAX_LINE_BYTES) from = stat.size - MAX_LINE_BYTES;

    const fd = fs.openSync(this.filePath, 'r');
    let buf;
    try {
      const len = stat.size - from;
      buf = Buffer.alloc(len);
      fs.readSync(fd, buf, 0, len, from);
    } finally {
      fs.closeSync(fd);
    }

    // Only consume complete lines; the remainder is re-read next tick.
    const nl = buf.lastIndexOf(0x0a);
    if (nl === -1) return;
    const complete = buf.subarray(0, nl + 1);
    this.pos = from + nl + 1;

    const text = decode(complete).text;
    for (const line of text.split(/\r?\n/)) {
      const trimmed = line.trim();
      if (trimmed) {
        this.feed.push({ level: 'info', source: 'cnc-log', text: trimmed });
      }
    }
  }
}

module.exports = { EventFeed, LogTailer };
