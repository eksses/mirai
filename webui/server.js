#!/usr/bin/env node
'use strict';

/**
 * CnC Lab Console — read-only monitoring web UI (sidecar).
 *
 * This program is completely independent of the original source: it
 * never modifies, rebuilds or replaces any existing file. It observes
 * the CnC from the outside (port probes + one read-only admin session)
 * and serves a clean dashboard over HTTP.
 */
const http = require('http');
const fs = require('fs');
const path = require('path');
const crypto = require('crypto');

const { loadConfig, HELP } = require('./lib/config');
const { EventFeed } = require('./lib/events');
const { Monitor } = require('./lib/monitor');
const { startMock } = require('./lib/mock-cnc');

const MIME = {
  '.html': 'text/html; charset=utf-8',
  '.css': 'text/css; charset=utf-8',
  '.js': 'text/javascript; charset=utf-8',
  '.svg': 'image/svg+xml',
  '.png': 'image/png',
  '.ico': 'image/x-icon',
  '.json': 'application/json; charset=utf-8',
  '.woff2': 'font/woff2',
};

function sha(s) {
  return crypto.createHash('sha256').update(String(s)).digest();
}

function checkAuth(req, cfg) {
  if (!cfg.webuiUser || !cfg.webuiPass) return true;
  const h = req.headers.authorization || '';
  if (!h.startsWith('Basic ')) return false;
  let decoded;
  try {
    decoded = Buffer.from(h.slice(6), 'base64').toString('utf8');
  } catch (_) {
    return false;
  }
  const sep = decoded.indexOf(':');
  if (sep === -1) return false;
  const user = decoded.slice(0, sep);
  const pass = decoded.slice(sep + 1);
  const userOk = crypto.timingSafeEqual(sha(user), sha(cfg.webuiUser));
  const passOk = crypto.timingSafeEqual(sha(pass), sha(cfg.webuiPass));
  return userOk && passOk;
}

function sendJSON(res, code, obj) {
  const body = JSON.stringify(obj);
  res.writeHead(code, {
    'Content-Type': 'application/json; charset=utf-8',
    'Cache-Control': 'no-store',
    'X-Content-Type-Options': 'nosniff',
  });
  res.end(body);
}

function serveStatic(req, res, cfg) {
  let urlPath;
  try {
    urlPath = decodeURIComponent((req.url || '/').split('?')[0]);
  } catch (_) {
    res.writeHead(400);
    res.end('Bad request');
    return;
  }
  if (urlPath === '/') urlPath = '/index.html';

  const rel = path.normalize(urlPath).replace(/^([/\\])+/, '');
  const filePath = path.join(cfg.publicDir, rel);
  if (filePath !== cfg.publicDir && !filePath.startsWith(cfg.publicDir + path.sep)) {
    res.writeHead(403);
    res.end('Forbidden');
    return;
  }

  fs.readFile(filePath, (err, data) => {
    if (err) {
      res.writeHead(404, { 'Content-Type': 'text/plain; charset=utf-8' });
      res.end('Not found');
      return;
    }
    res.writeHead(200, {
      'Content-Type': MIME[path.extname(filePath).toLowerCase()] || 'application/octet-stream',
      'Cache-Control': 'no-cache',
      'X-Content-Type-Options': 'nosniff',
      'Content-Security-Policy':
        "default-src 'self'; style-src 'self'; script-src 'self'; img-src 'self' data:; connect-src 'self'; base-uri 'none'; form-action 'none'",
    });
    res.end(data);
  });
}

async function main() {
  const cfg = loadConfig();
  if (cfg.help) {
    console.log(HELP);
    return;
  }

  const feed = new EventFeed(500);
  let mock = null;

  if (cfg.mock) {
    mock = await startMock({ feed });
    cfg.cncHost = mock.telnet.host;
    cfg.cncTelnetPort = mock.telnet.port;
    cfg.cncApiPort = mock.api.port;
    cfg.cncLog = '';
    if (!cfg.adminUser) cfg.adminUser = 'demo';
    if (!cfg.adminPass) cfg.adminPass = 'demo';
    feed.push({
      level: 'info',
      source: 'webui',
      text: 'demo mode: embedded mock CnC started (no real services involved)',
    });
  }

  const monitor = new Monitor(cfg, feed);
  monitor.start();

  const server = http.createServer((req, res) => {
    const urlPath = (req.url || '/').split('?')[0];

    if (req.method !== 'GET' && req.method !== 'HEAD') {
      res.writeHead(405, { Allow: 'GET, HEAD' });
      res.end();
      return;
    }

    if (!checkAuth(req, cfg)) {
      res.writeHead(401, {
        'WWW-Authenticate': 'Basic realm="CnC Lab Console", charset="UTF-8"',
        'Content-Type': 'text/plain; charset=utf-8',
      });
      res.end('Authentication required');
      return;
    }

    if (urlPath === '/api/status') {
      sendJSON(res, 200, monitor.getSnapshot());
      return;
    }

    if (urlPath === '/api/events') {
      let limit = 150;
      const m = (req.url || '').match(/[?&]limit=(\d+)/);
      if (m) limit = parseInt(m[1], 10);
      sendJSON(res, 200, { events: feed.list(limit) });
      return;
    }

    if (urlPath.startsWith('/api/')) {
      sendJSON(res, 404, { error: 'not found' });
      return;
    }

    serveStatic(req, res, cfg);
  });

  await new Promise((resolve, reject) => {
    server.once('error', reject);
    server.listen(cfg.port, cfg.bindHost, resolve);
  });

  console.log('');
  console.log('  CnC Lab Console — read-only monitoring web UI');
  console.log('  ------------------------------------------------');
  console.log(`  mode:      ${cfg.mock ? 'demo (embedded mock CnC)' : 'live (read-only admin session)'}`);
  console.log(`  listening: http://${cfg.bindHost}:${cfg.port}`);
  console.log(`  target:    ${cfg.cncHost}:${cfg.cncTelnetPort} (telnet) / ${cfg.cncHost}:${cfg.cncApiPort} (api)`);
  if (!cfg.mock) {
    console.log(`  admin:     ${cfg.adminUser ? cfg.adminUser + ' (read-only botcount)' : 'not configured — set ADMIN_USER / ADMIN_PASS'}`);
    if (cfg.cncLog) console.log(`  log tail:  ${cfg.cncLog}`);
  }
  if (cfg.webuiUser) console.log('  auth:      dashboard basic auth enabled');
  console.log('  scope:     monitoring only — no attack controls, no command execution');
  console.log('');

  const shutdown = async () => {
    console.log('\nshutting down...');
    try {
      await monitor.stop();
    } catch (_) {
      /* ignore */
    }
    if (mock) mock.close();
    server.close();
    setTimeout(() => process.exit(0), 200).unref();
  };
  process.on('SIGINT', shutdown);
  process.on('SIGTERM', shutdown);
}

main().catch((err) => {
  console.error(`fatal: ${err.message}`);
  process.exit(1);
});
