'use strict';

/**
 * Byte-level cleanup of terminal output.
 *
 * The CnC admin console speaks raw telnet with ANSI colors, and pushes a
 * window-title heartbeat ("N Bots Connected") as an OSC sequence every
 * second. This module strips all of that so callers only ever see clean
 * UTF-8 text — while still recovering the bot count from the heartbeat.
 *
 * Handles:
 *   - telnet IAC negotiations (0xFF ...)
 *   - OSC sequences, e.g. ESC ] 0 ; N Bots Connected ... BEL
 *   - CSI sequences (colors / cursor)  ESC [ ... final
 *   - other two-byte ESC sequences
 *
 * Plain bytes (including multi-byte UTF-8 such as the Russian prompts)
 * pass through untouched.
 */
function scan(buf) {
  const out = [];
  let i = 0;
  let titleCount = null;
  const len = buf.length;

  while (i < len) {
    const b = buf[i];

    // --- telnet IAC -------------------------------------------------
    if (b === 0xff) {
      if (i + 1 >= len) break; // incomplete — wait for more bytes
      const cmd = buf[i + 1];
      if (cmd === 0xff) {
        out.push(0xff);
        i += 2;
        continue;
      }
      if (cmd === 0xfa) {
        // IAC SB ... IAC SE — skip sub-negotiation payload
        let j = i + 2;
        let end = -1;
        while (j + 1 < len) {
          if (buf[j] === 0xff && buf[j + 1] === 0xf0) {
            end = j + 1;
            break;
          }
          j++;
        }
        if (end === -1) break; // incomplete
        i = end + 1;
        continue;
      }
      if (cmd >= 0xfb && cmd <= 0xfe) {
        // WILL / WONT / DO / DONT + option byte
        if (i + 2 >= len) break;
        i += 3;
        continue;
      }
      i += 2; // NOP / GA / EL / EC / AYT / ... two-byte commands
      continue;
    }

    // --- escape sequences -------------------------------------------
    if (b === 0x1b) {
      if (i + 1 >= len) break;
      const n = buf[i + 1];

      if (n === 0x5d) {
        // OSC: ESC ] ... BEL  (or ESC ] ... ESC \)
        let j = i + 2;
        let end = -1;
        while (j < len) {
          if (buf[j] === 0x07) {
            end = j;
            break;
          }
          if (buf[j] === 0x1b && j + 1 < len && buf[j + 1] === 0x5c) {
            end = j + 1;
            break;
          }
          j++;
        }
        if (end === -1) break; // incomplete
        const seg = buf.subarray(i + 2, end).toString('latin1');
        const m = seg.match(/^0;(\d+) Bots Connected/);
        if (m) titleCount = parseInt(m[1], 10);
        i = end + 1;
        continue;
      }

      if (n === 0x5b) {
        // CSI: ESC [ params/intermediates final-byte
        let j = i + 2;
        let end = -1;
        while (j < len) {
          const c = buf[j];
          if (c >= 0x40 && c <= 0x7e) {
            end = j;
            break;
          }
          j++;
        }
        if (end === -1) break; // incomplete
        i = end + 1;
        continue;
      }

      // Any other two-byte escape (ESC + final char)
      i += 2;
      continue;
    }

    out.push(b);
    i++;
  }

  return { clean: Buffer.from(out), titleCount, consumed: i };
}

function decode(buf) {
  const { clean, titleCount } = scan(buf);
  return { text: clean.toString('utf8'), titleCount };
}

/**
 * Text-level cleanup for log lines that are already strings
 * (used when tailing the CnC's stdout log).
 */
function stripText(s) {
  return String(s)
    .replace(/\x1b\][^\x07]*(?:\x07|\x1b\\)?/g, '')
    .replace(/\x1b\[[0-9;?]*[ -/]*[@-~]/g, '')
    .replace(/\x1b[@-Z\\^_]/g, '')
    .replace(/[\x00-\x08\x0b-\x1f\x7f]/g, '');
}

module.exports = { scan, decode, stripText };
