'use strict';

/* CnC Lab Console — frontend (vanilla JS, no dependencies) */

const STATUS_POLL_MS = 5000;
const EVENTS_POLL_MS = 5000;

const el = (id) => document.getElementById(id);

const state = {
  uiUp: true,
  barEls: new Map(),
  feedPinned: true,
  lastStatus: null,
};

function fmtTime(ms) {
  return new Date(ms).toLocaleTimeString([], { hour12: false });
}

function setChip(id, stateName, text) {
  const chip = el(id);
  chip.dataset.state = stateName;
  chip.textContent = text;
}

function setSub(id, text, isError) {
  const node = el(id);
  node.textContent = text || '';
  node.classList.toggle('error', !!isError);
  node.title = text || '';
}

function fmtDuration(sec) {
  if (sec < 60) return sec + 's';
  if (sec < 3600) return Math.floor(sec / 60) + 'm ' + (sec % 60) + 's';
  return Math.floor(sec / 3600) + 'h ' + Math.floor((sec % 3600) / 60) + 'm';
}

/* ---------------- status rendering ---------------- */

function renderStatus(s) {
  state.lastStatus = s;

  el('mode-badge').hidden = s.mode !== 'demo';

  var bots = s.bots || {};
  var dist = bots.distribution || {};
  var distKeys = Object.keys(dist);
  el('kpi-bots').textContent =
    bots.count === null || bots.count === undefined ? '\u2014' : Number(bots.count).toLocaleString();

  if (bots.error) {
    setSub('kpi-bots-sub', bots.error, true);
  } else if (bots.updatedAt) {
    var srcNote =
      bots.countSource === 'title'
        ? 'via console title'
        : distKeys.length + ' source' + (distKeys.length === 1 ? '' : 's');
    setSub('kpi-bots-sub', 'updated ' + fmtTime(bots.updatedAt) + ' \u00b7 ' + srcNote, false);
  } else {
    setSub('kpi-bots-sub', 'waiting for statistics\u2026', false);
  }

  var tel = (s.cnc && s.cnc.telnet) || {};
  var api = (s.cnc && s.cnc.api) || {};
  var target = s.target || {};

  el('kpi-telnet').textContent = (target.host || '?') + ':' + (target.telnetPort || '?');
  if (tel.reachable) {
    setChip('chip-telnet', 'ok', 'UP');
    setSub('kpi-telnet-sub', 'responding in ' + tel.latencyMs + ' ms', false);
  } else {
    setChip('chip-telnet', 'down', 'DOWN');
    setSub('kpi-telnet-sub', tel.error || 'unreachable', true);
  }

  el('kpi-api').textContent = (target.host || '?') + ':' + (target.apiPort || '?');
  if (api.reachable) {
    setChip('chip-api', 'ok', 'UP');
    setSub('kpi-api-sub', 'responding in ' + api.latencyMs + ' ms', false);
  } else {
    setChip('chip-api', 'down', 'DOWN');
    setSub('kpi-api-sub', api.error || 'unreachable', true);
  }

  var sess = s.session || {};
  if (sess.loggedIn) {
    el('kpi-session').textContent = sess.username || 'admin';
    setChip('chip-session', 'ok', 'LIVE');
    var bits = ['read-only'];
    if (sess.since) bits.push('since ' + fmtTime(sess.since));
    if (s.uptimeSec != null) bits.push('console up ' + fmtDuration(s.uptimeSec));
    setSub('kpi-session-sub', bits.join(' \u00b7 '), false);
  } else {
    el('kpi-session').textContent = 'offline';
    if (sess.error === 'credentials not configured') {
      setChip('chip-session', 'warn', 'N/A');
      setSub('kpi-session-sub', 'set ADMIN_USER / ADMIN_PASS', false);
    } else {
      setChip('chip-session', 'down', 'DOWN');
      setSub('kpi-session-sub', sess.error || 'not connected', true);
    }
  }

  renderDist(dist, bots.count);
  renderBanner(s);
}

function renderBanner(s) {
  var banner = el('banner');
  var level = null;
  var text = '';

  if (!state.uiUp) {
    level = 'danger';
    text = 'Dashboard lost connection to its own backend \u2014 retrying\u2026';
  } else {
    var tel = (s.cnc && s.cnc.telnet) || {};
    var sess = s.session || {};
    var bots = s.bots || {};

    if (!tel.reachable) {
      level = 'danger';
      text =
        'CnC not reachable at ' +
        s.target.host +
        ':' +
        s.target.telnetPort +
        ' \u2014 start the CnC (./cnc) or adjust CNC_HOST / CNC_TELNET_PORT.';
    } else if (sess.error && sess.error !== 'credentials not configured') {
      level = 'danger';
      text =
        'Admin session problem: ' +
        sess.error +
        ' \u2014 check ADMIN_USER / ADMIN_PASS (the account needs admin=1 and a reachable MySQL).';
    } else if (bots.error) {
      level = 'warn';
      text = bots.error;
    }
  }

  if (!level) {
    banner.hidden = true;
    return;
  }
  banner.hidden = false;
  banner.dataset.level = level;
  banner.textContent = text;
}

/* ---------------- distribution bars ---------------- */

function renderDist(dist, totalCount) {
  var root = el('dist');
  var empty = el('dist-empty');
  var entries = Object.entries(dist)
    .filter(function (e) {
      return e[1] > 0;
    })
    .sort(function (a, b) {
      return b[1] - a[1];
    });

  el('dist-meta').textContent =
    totalCount != null ? Number(totalCount).toLocaleString() + ' total' : '';

  if (entries.length === 0) {
    root.querySelectorAll('.bar-row').forEach(function (n) {
      n.remove();
    });
    empty.hidden = false;
    empty.textContent = totalCount === 0 ? 'No bots connected' : 'No data yet';
    state.barEls.clear();
    return;
  }
  empty.hidden = true;

  var max = entries[0][1] || 1;
  var seen = new Set();

  entries.forEach(function (pair) {
    var name = pair[0];
    var n = pair[1];
    seen.add(name);
    var refs = state.barEls.get(name);
    if (!refs) {
      var row = document.createElement('div');
      row.className = 'bar-row';

      var nameEl = document.createElement('span');
      nameEl.className = 'bar-name';
      nameEl.textContent = name;
      nameEl.title = name;

      var track = document.createElement('div');
      track.className = 'bar-track';
      var fill = document.createElement('div');
      fill.className = 'bar-fill';
      track.appendChild(fill);

      var countEl = document.createElement('span');
      countEl.className = 'bar-count';

      row.append(nameEl, track, countEl);
      root.appendChild(row);
      refs = { fill: fill, countEl: countEl, row: row };
      state.barEls.set(name, refs);
    }
    refs.fill.style.width = Math.max(3, Math.round((n / max) * 100)) + '%';
    var pct = totalCount ? Math.round((n / totalCount) * 100) : 0;
    refs.countEl.textContent = '';
    var b = document.createElement('b');
    b.textContent = Number(n).toLocaleString();
    refs.countEl.append(b, document.createTextNode(' \u00b7 ' + pct + '%'));
  });

  Array.from(state.barEls.entries()).forEach(function (entry) {
    if (!seen.has(entry[0])) {
      entry[1].row.remove();
      state.barEls.delete(entry[0]);
    }
  });
}

/* ---------------- activity feed ---------------- */

function renderEvents(events) {
  var root = el('feed');
  el('feed-meta').textContent = events.length + ' shown';

  if (events.length === 0) {
    if (!root.querySelector('.empty')) {
      root.textContent = '';
      var e = document.createElement('div');
      e.className = 'empty';
      e.textContent = 'Waiting for events\u2026';
      root.appendChild(e);
    }
    return;
  }

  var headKey = events
    .map(function (e) {
      return e.t + '|' + e.text;
    })
    .join('\u0000');
  if (root.dataset.head === headKey) return;
  root.dataset.head = headKey;

  var atBottom =
    state.feedPinned || root.scrollHeight - root.scrollTop - root.clientHeight < 40;

  root.textContent = '';
  var frag = document.createDocumentFragment();
  events.forEach(function (e) {
    var row = document.createElement('div');
    row.className = 'feed-row';
    row.dataset.level = e.level || 'info';

    var time = document.createElement('span');
    time.className = 'feed-time';
    time.textContent = fmtTime(e.t);

    var dot = document.createElement('span');
    dot.className = 'feed-dot';

    var text = document.createElement('span');
    text.className = 'feed-text';
    text.textContent = e.text;

    row.append(time, dot, text);
    frag.appendChild(row);
  });
  root.appendChild(frag);
  if (atBottom) root.scrollTop = root.scrollHeight;
}

el('feed').addEventListener('scroll', function () {
  var root = el('feed');
  state.feedPinned = root.scrollHeight - root.scrollTop - root.clientHeight < 40;
});

/* ---------------- polling ---------------- */

async function fetchJSON(url) {
  var res = await fetch(url, { cache: 'no-store' });
  if (!res.ok) throw new Error('HTTP ' + res.status);
  return res.json();
}

function setConn(up) {
  var pill = el('ui-conn');
  pill.dataset.state = up ? 'ok' : 'down';
  el('ui-conn-text').textContent = up ? 'connected' : 'reconnecting';
}

async function pollStatus() {
  try {
    var s = await fetchJSON('/api/status');
    if (!state.uiUp) {
      state.uiUp = true;
      setConn(true);
    }
    renderStatus(s);
  } catch (err) {
    state.uiUp = false;
    setConn(false);
    renderBanner(state.lastStatus || {});
  }
}

async function pollEvents() {
  try {
    var data = await fetchJSON('/api/events?limit=150');
    renderEvents(data.events || []);
  } catch (err) {
    /* status polling owns the connection banner */
  }
}

function tickClock() {
  el('clock').textContent = fmtTime(Date.now());
}

/* ---------------- boot ---------------- */

tickClock();
setInterval(tickClock, 1000);
pollStatus();
pollEvents();
setInterval(pollStatus, STATUS_POLL_MS);
setInterval(pollEvents, EVENTS_POLL_MS);
