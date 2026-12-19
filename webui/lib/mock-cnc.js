'use strict';

/**
 * Embedded mock CnC used by demo mode (--mock).
 *
 * It implements just enough of the admin console protocol for the
 * dashboard to be demonstrated end-to-end without a real CnC, database
 * or any bots: login prompts, the shell prompt, the title heartbeat and
 * the "botcount" status answer. It never performs or relays attacks.
 */
const net = require('net');

const USER_PROMPT = '\x1b[34;1mпользователь\x1b[33;3m: \x1b[0m';
const PASS_PROMPT = '\x1b[34;1mпароль\x1b[33;3m: \x1b[0m';
const FAIL_TEXT =
  '\r\n\x1b[32;1mпроизошла неизвестная ошибка\r\n' +
  '\x1b[31mнажмите любую клавишу для выхода. (any key)\x1b[0m';

function randIp() {
  return `10.0.${Math.floor(Math.random() * 254) + 1}.${Math.floor(Math.random() * 254) + 1}`;
}

function startMock({ feed }) {
  const state = {
    distribution: { Mirai: 47, 'lab-vm': 9, '': 3 },
    users: new Map(), // socket -> { username, timer }
    closed: false,
  };

  const total = () =>
    Object.values(state.distribution).reduce((a, b) => a + b, 0);

  // --- admin console (telnet side) ------------------------------------
  const adminServer = net.createServer((sock) => {
    sock.setNoDelay(true);
    const sess = { username: null, timer: null, buf: '' };
    state.users.set(sock, sess);

    const send = (s) => {
      if (!sock.destroyed) sock.write(s);
    };
    const prompt = () => send(`\x1b[32;1m${sess.username}@botnet# \x1b[0m`);
    const cleanup = () => {
      if (sess.timer) clearInterval(sess.timer);
      sess.timer = null;
      state.users.delete(sock);
    };

    sock.on('error', cleanup);
    sock.on('close', cleanup);

    send('\r\nMIRAI CnC — demo console (mock)\r\n');
    send(USER_PROMPT);

    sock.on('data', (chunk) => {
      sess.buf += chunk.toString('utf8');
      let idx;
      while ((idx = sess.buf.indexOf('\n')) !== -1) {
        const line = sess.buf.slice(0, idx).replace(/\r/g, '');
        sess.buf = sess.buf.slice(idx + 1);
        handleLine(line);
      }
    });

    function handleLine(line) {
      if (sess.username === null) {
        if (!line) {
          send(USER_PROMPT);
          return;
        }
        sess.username = line;
        send(PASS_PROMPT);
        return;
      }

      if (!sess.loggedIn) {
        if (!line) {
          // Mirrors the real CnC: empty password -> failure, any key exits.
          send(FAIL_TEXT);
          sess.loggedIn = false;
          sess.failed = true;
          return;
        }
        sess.loggedIn = true;
        sess.password = line;
        send('\r\n\x1b[0m[+] session ready (mock)\r\n');
        send('\x1b[36;1mReady\r\n');
        prompt();
        sess.timer = setInterval(() => {
          send(`\x1b]0;${total()} Bots Connected | ${sess.username}\x07`);
        }, 1000);
        return;
      }

      if (sess.failed) {
        cleanup();
        sock.destroy();
        return;
      }

      if (line === 'exit' || line === 'quit') {
        cleanup();
        sock.destroy();
        return;
      }

      if (line === 'botcount') {
        for (const [name, n] of Object.entries(state.distribution)) {
          if (n > 0) send(`\x1b[36;1m${name}:\t${n}\x1b[0m\r\n`);
        }
        prompt();
        return;
      }

      if (line === '') {
        prompt();
        return;
      }

      send('\x1b[31;1mmock console is read-only (botcount only)\x1b[0m\r\n');
      prompt();
    }
  });

  // --- API port (only needs to accept connections for the probe) -------
  const apiServer = net.createServer((sock) => sock.destroy());

  // --- simulated population drift + activity lines ---------------------
  const driftTimer = setInterval(() => {
    if (state.closed) return;
    const keys = Object.keys(state.distribution).filter((k) => state.distribution[k] > 0);
    if (keys.length === 0) return;
    const key = keys[Math.floor(Math.random() * keys.length)];
    const down = Math.random() < 0.5;
    if (down) {
      state.distribution[key] = Math.max(0, state.distribution[key] - 1);
      feed.push({
        level: 'info',
        source: 'mock',
        text: `Deleted client 1 - ${key || 'Mirai'} - ${randIp()}:${1024 + Math.floor(Math.random() * 60000)}`,
      });
    } else {
      state.distribution[key] += 1;
      feed.push({
        level: 'success',
        source: 'mock',
        text: `bot connected - ${key || 'Mirai'} ${randIp()} (demo)`,
      });
    }
  }, 6500);
  if (driftTimer.unref) driftTimer.unref();

  return new Promise((resolve, reject) => {
    adminServer.once('error', reject);
    adminServer.listen(0, '127.0.0.1', () => {
      apiServer.listen(0, '127.0.0.1', () => {
        resolve({
          telnet: { host: '127.0.0.1', port: adminServer.address().port },
          api: { host: '127.0.0.1', port: apiServer.address().port },
          close() {
            state.closed = true;
            clearInterval(driftTimer);
            for (const sock of state.users.keys()) {
              try {
                sock.destroy();
              } catch (_) {
                /* ignore */
              }
            }
            adminServer.close();
            apiServer.close();
          },
        });
      });
    });
  });
}

module.exports = { startMock };
