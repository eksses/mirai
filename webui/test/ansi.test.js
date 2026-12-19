'use strict';

const test = require('node:test');
const assert = require('node:assert/strict');
const { scan, decode, stripText } = require('../lib/ansi');

test('strips CSI color sequences', () => {
  const { text } = decode(Buffer.from('\x1b[36;1mMirai:\t42\x1b[0m\r\n'));
  assert.equal(text, 'Mirai:\t42\r\n');
});

test('extracts bot count from OSC title heartbeat', () => {
  const { text, titleCount } = decode(
    Buffer.from('\x1b]0;42 Bots Connected | root\x07hello')
  );
  assert.equal(titleCount, 42);
  assert.equal(text, 'hello');
});

test('skips telnet IAC negotiation bytes', () => {
  const buf = Buffer.from([
    0xff, 0xfb, 0x01, // IAC WILL ECHO
    0xff, 0xfb, 0x03, // IAC WILL SGA
    0xff, 0xfc, 0x22, // IAC WONT LINEMODE
    0x68, 0x69,       // "hi"
  ]);
  const { text } = decode(buf);
  assert.equal(text, 'hi');
});

test('keeps UTF-8 prompt text intact', () => {
  const { text } = decode(Buffer.from('\x1b[34;1mпользователь\x1b[33;3m: \x1b[0m'));
  assert.equal(text, 'пользователь: ');
});

test('leaves unfinished control sequences for the next chunk', () => {
  const { clean, consumed } = scan(Buffer.from('ab\x1b['));
  assert.equal(clean.toString('utf8'), 'ab');
  assert.equal(consumed, 2);

  const { clean: c2, consumed: n2 } = scan(Buffer.from([0x61, 0xff]));
  assert.equal(c2.toString('utf8'), 'a');
  assert.equal(n2, 1);
});

test('strips colors from log line strings', () => {
  assert.equal(
    stripText('\x1b[31mBlocked attack\x1b[0m by root\r'),
    'Blocked attack by root'
  );
});
