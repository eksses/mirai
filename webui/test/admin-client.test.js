'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const { startMock } = require('../lib/mock-cnc');
const { AdminClient, parseBotcount, LoginError } = require('../lib/admin-client');

const silentFeed = { push() {} };

async function withMock(fn) {
  const mock = await startMock({ feed: silentFeed });
  try {
    await fn(mock);
  } finally {
    mock.close();
  }
}

test('logs in and reads the botcount status', async () => {
  await withMock(async (mock) => {
    const c = new AdminClient({
      host: mock.telnet.host,
      port: mock.telnet.port,
      username: 'researcher',
      password: 'lab-pass',
    });
    await c.connect();
    await c.login();
    assert.equal(c.loggedIn, true);

    const body = await c.botcount();
    const parsed = parseBotcount(body);

    assert.equal(parsed.error, null);
    assert.ok(parsed.count > 0, 'expected a positive bot count');
    assert.ok(Object.keys(parsed.distribution).length >= 2, 'expected several sources');
    assert.ok(
      Object.values(parsed.distribution).reduce((a, b) => a + b, 0) === parsed.count,
      'distribution must sum to the total'
    );

    // A second query on the same session must work too.
    const body2 = await c.botcount();
    assert.equal(parseBotcount(body2).error, null);

    c.close();
    assert.equal(c.loggedIn, false);
  });
});

test('reads the bot count from the title heartbeat fallback', async () => {
  await withMock(async (mock) => {
    const c = new AdminClient({
      host: mock.telnet.host,
      port: mock.telnet.port,
      username: 'researcher',
      password: 'lab-pass',
    });
    await c.connect();
    await c.login();
    // The mock writes a title heartbeat every second; give it a moment.
    await new Promise((r) => setTimeout(r, 1200));
    await c.botcount(); // drain + refresh titleCount
    assert.ok(c.titleCount === null || c.titleCount > 0);
    c.close();
  });
});

test('rejects invalid credentials with LoginError', async () => {
  await withMock(async (mock) => {
    const c = new AdminClient({
      host: mock.telnet.host,
      port: mock.telnet.port,
      username: 'researcher',
      password: '', // mock console rejects empty passwords, like a strict server
      loginTimeoutMs: 5000,
    });
    await c.connect();
    await assert.rejects(() => c.login(), LoginError);
    c.close();
  });
});

test('fails cleanly when the CnC is not reachable', async () => {
  const c = new AdminClient({
    host: '127.0.0.1',
    port: 1, // reserved port — connection refused
    username: 'x',
    password: 'y',
    connectTimeoutMs: 2000,
  });
  await assert.rejects(() => c.connect());
});

test('parseBotcount handles empty and error output', () => {
  assert.deepEqual(parseBotcount(''), {
    distribution: {},
    count: 0,
    error: null,
  });

  const err = parseBotcount('Failed parsing botcount "abc"');
  assert.equal(err.count, 0);
  assert.ok(err.error && err.error.includes('Failed parsing botcount'));

  // Empty source id (bots may connect without one) still parses.
  const unnamed = parseBotcount(':\t3\r\nMirai:\t10\r\n');
  assert.equal(unnamed.count, 13);
  assert.equal(unnamed.distribution['(unnamed)'], 3);
  assert.equal(unnamed.distribution.Mirai, 10);
});
