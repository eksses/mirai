'use strict';

/* CnC Console — frontend application (vanilla JS, no dependencies).
 *
 * Authentication: cookie session via /api/login.
 * Live data:      SSE stream /api/stream (status + log events),
 *                 with REST polling as a fallback bridge.
 */

var state = {
  user: null,
  snap: null,
  events: [],
  eventsSeq: 0,
  es: null,
  streamAlive: false,
  fallbackTimer: null,
  barEls: new Map(),
  feedPinned: true,
  loginBusy: false
};

function el(id) { return document.getElementById(id); }

/* ------------------------- helpers ------------------------- */

function fmtTime(ms) {
  return new Date(ms).toLocaleTimeString([], { hour12: false });
}

function fmtDuration(sec) {
  sec = Math.max(0, Math.floor(sec));
  if (sec < 60) return sec + 's';
  if (sec < 3600) return Math.floor(sec / 60) + 'm ' + (sec % 60) + 's';
  if (sec < 86400) return Math.floor(sec / 3600) + 'h ' + Math.floor((sec % 3600) / 60) + 'm';
  return Math.floor(sec / 86400) + 'd ' + Math.floor((sec % 86400) / 3600) + 'h';
}

function setChip(id, stateName, text) {
  var chip = el(id);
  chip.dataset.state = stateName;
  chip.textContent = text;
}

function setSub(id, text, isError) {
  var node = el(id);
  node.textContent = text || '';
  node.classList.toggle('error', !!isError);
  node.title = text || '';
}

async function api(path, opts) {
  opts = opts || {};
  var headers = { 'X-Requested-With': 'XMLHttpRequest' };
  if (opts.body) {
    headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(opts.body);
  }
  opts.headers = headers;
  opts.credentials = 'same-origin';
  var res = await fetch(path, opts);
  var data = null;
  try { data = await res.json(); } catch (_) { /* non-JSON */ }
  return { status: res.status, data: data };
}

/* ------------------------- views ------------------------- */

function showLogin(msg) {
  el('view-dashboard').hidden = true;
  el('view-login').hidden = false;
  var err = el('login-error');
  if (msg) {
    err.textContent = msg;
    err.hidden = false;
  } else {
    err.hidden = true;
  }
  if (state.es) { state.es.close(); state.es = null; }
  if (state.fallbackTimer) { clearInterval(state.fallbackTimer); state.fallbackTimer = null; }
}

function showDashboard(user) {
  state.user = user;
  el('view-login').hidden = true;
  el('view-dashboard').hidden = false;
  el('user-name').textContent = user.username;
  el('user-role').hidden = !user.admin;
  connectStream();
}

/* ------------------------- login / logout ------------------------- */

el('login-form').addEventListener('submit', async function (ev) {
  ev.preventDefault();
  if (state.loginBusy) return;
  state.loginBusy = true;
  var btn = el('login-btn');
  btn.disabled = true;
  btn.textContent = 'Signing in…';
  try {
    var res = await api('/api/login', {
      method: 'POST',
      body: {
        username: el('login-user').value,
        password: el('login-pass').value
      }
    });
    if (res.status === 200 && res.data && res.data.user) {
      el('login-pass').value = '';
      showDashboard(res.data.user);
      bootstrapData();
      return;
    }
    var msg = (res.data && res.data.error) || 'Login failed';
    if (res.status === 429) msg = 'Too many attempts — wait a moment and retry.';
    if (res.status === 503) msg = 'Authentication backend unavailable (database down).';
    if (res.status === 403) msg = 'Request rejected.';
    showLogin(msg);
  } catch (_) {
    showLogin('Cannot reach the console backend.');
  } finally {
    state.loginBusy = false;
    btn.disabled = false;
    btn.textContent = 'Sign in';
  }
});

el('logout-btn').addEventListener('click', async function () {
  try { await api('/api/logout', { method: 'POST' }); } catch (_) { /* ignore */ }
  state.user = null;
  state.events = [];
  state.eventsSeq = 0;
  showLogin(null);
});

/* ------------------------- data: status + events ------------------------- */

function renderStatus(s) {
  state.snap = s;
  var bots = s.bots || {};
  var dist = bots.distribution || {};
  var distKeys = Object.keys(dist);

  el('kpi-bots').textContent =
    typeof bots.count === 'number' ? bots.count.toLocaleString() : '—';
  if (bots.updatedAt) {
    var srcNote = distKeys.length + ' source' + (distKeys.length === 1 ? '' : 's');
    setSub('kpi-bots-sub', 'updated ' + fmtTime(bots.updatedAt) + ' · ' + srcNote, false);
  } else {
    setSub('kpi-bots-sub', 'waiting for statistics…', false);
  }

  var db = s.database || {};
  if (db.up) {
    el('kpi-db').textContent = 'MySQL';
    setChip('chip-db', 'ok', 'UP');
    setSub('kpi-db-sub', 'reachable in ' + (db.latencyMs || 0) + ' ms', false);
  } else {
    el('kpi-db').textContent = 'MySQL';
    setChip('chip-db', 'down', 'DOWN');
    setSub('kpi-db-sub', db.error || 'unreachable', true);
  }

  el('kpi-uptime').textContent = fmtDuration(s.uptimeSec || 0);
  var srv = s.server || {};
  setSub('kpi-uptime-sub',
    'dashboard on ' + (srv.addr || '—') +
    (srv.pollIntervalSec ? ' · refresh ' + srv.pollIntervalSec + 's' : ''), false);

  if (state.user) {
    el('kpi-session').textContent = state.user.username;
    setChip('chip-session', 'ok', state.user.admin ? 'ADMIN' : 'LIVE');
    setSub('kpi-session-sub', state.user.admin ? 'full console account' : 'standard account', false);
  }

  renderDist(dist, bots.count);
  renderBanner(s);
}

function renderBanner(s) {
  var banner = el('banner');
  var level = null;
  var text = '';

  if (!state.streamAlive && state.snap) {
    level = 'warn';
    text = 'Live stream interrupted — reconnecting… (status still refreshing)';
  }
  if (!level && s && s.database && !s.database.up) {
    level = 'warn';
    text = 'MySQL is unreachable — logins and attack-history checks will fail until it is back.';
  }

  if (!level) { banner.hidden = true; return; }
  banner.hidden = false;
  banner.dataset.level = level;
  banner.textContent = text;
}

/* ------------------------- distribution ------------------------- */

function renderDist(dist, totalCount) {
  var root = el('dist');
  var empty = el('dist-empty');
  var entries = Object.keys(dist)
    .map(function (k) { return [k, dist[k]]; })
    .filter(function (e) { return e[1] > 0; })
    .sort(function (a, b) { return b[1] - a[1]; });

  el('dist-meta').textContent =
    typeof totalCount === 'number' ? totalCount.toLocaleString() + ' total' : '';

  if (entries.length === 0) {
    Array.prototype.forEach.call(root.querySelectorAll('.bar-row'), function (n) { n.remove(); });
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
      nameEl.textContent = name || '(unnamed)';
      nameEl.title = name || '(unnamed)';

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
    b.textContent = n.toLocaleString();
    refs.countEl.append(b, document.createTextNode(' · ' + pct + '%'));
  });

  Array.from(state.barEls.entries()).forEach(function (entry) {
    if (!seen.has(entry[0])) {
      entry[1].row.remove();
      state.barEls.delete(entry[0]);
    }
  });
}

/* ------------------------- activity feed ------------------------- */

function appendEvent(ev) {
  if (!ev || typeof ev.seq !== 'number') return;
  if (ev.seq <= state.eventsSeq) return;
  state.eventsSeq = ev.seq;
  state.events.push(ev);
  if (state.events.length > 150) {
    state.events = state.events.slice(-150);
  }
  renderFeed(true);
}

function renderFeed(scroll) {
  var root = el('feed');
  el('feed-meta').textContent = state.events.length + ' shown';

  if (state.events.length === 0) {
    root.textContent = '';
    var e = document.createElement('div');
    e.className = 'empty';
    e.textContent = 'Waiting for events…';
    root.appendChild(e);
    return;
  }

  var atBottom = scroll && (state.feedPinned ||
    root.scrollHeight - root.scrollTop - root.clientHeight < 40);

  root.textContent = '';
  var frag = document.createDocumentFragment();
  state.events.forEach(function (ev) {
    var row = document.createElement('div');
    row.className = 'feed-row';
    row.dataset.level = ev.level || 'info';

    var time = document.createElement('span');
    time.className = 'feed-time';
    time.textContent = fmtTime(new Date(ev.time).getTime());

    var dot = document.createElement('span');
    dot.className = 'feed-dot';

    var text = document.createElement('span');
    text.className = 'feed-text';
    text.textContent = ev.text;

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

/* ------------------------- streaming ------------------------- */

function setConn(mode) {
  var pill = el('ui-conn');
  pill.dataset.state = mode;
  el('ui-conn-text').textContent =
    mode === 'ok' ? 'live' : mode === 'warn' ? 'reconnecting' : 'offline';
}

function connectStream() {
  if (state.es) { state.es.close(); state.es = null; }

  var es = new EventSource('/api/stream');
  state.es = es;

  es.addEventListener('status', function (e) {
    try {
      state.streamAlive = true;
      setConn('ok');
      renderStatus(JSON.parse(e.data));
    } catch (_) { /* ignore malformed frame */ }
  });

  es.addEventListener('log', function (e) {
    try { appendEvent(JSON.parse(e.data)); } catch (_) { /* ignore */ }
  });

  es.onopen = function () {
    state.streamAlive = true;
    setConn('ok');
  };
  es.onerror = function () {
    state.streamAlive = false;
    setConn('warn');
    renderBanner(state.snap);
    // EventSource retries on its own; add a polling bridge so data keeps
    // flowing even while the stream is down.
    if (!state.fallbackTimer) {
      state.fallbackTimer = setInterval(pollOnce, 5000);
    }
  };

  // stop the bridge once the stream is healthy again
  var healthy = setInterval(function () {
    if (state.streamAlive && state.fallbackTimer) {
      clearInterval(state.fallbackTimer);
      state.fallbackTimer = null;
      clearInterval(healthy);
    }
  }, 3000);
}

async function pollOnce() {
  try {
    var res = await api('/api/status');
    if (res.status === 200) {
      state.streamAlive = true;
      setConn('ok');
      renderStatus(res.data);
    } else if (res.status === 401) {
      showLogin('Session expired — please sign in again.');
    }
  } catch (_) { /* keep trying */ }
}

async function bootstrapData() {
  try {
    var res = await api('/api/status');
    if (res.status === 401) { showLogin('Session expired — please sign in again.'); return; }
    if (res.status === 200) renderStatus(res.data);
  } catch (_) { /* stream will fill in */ }

  try {
    var ev = await api('/api/events?limit=150');
    if (ev.status === 200 && ev.data && ev.data.events) {
      ev.data.events.forEach(function (e) {
        if (e.seq > state.eventsSeq) {
          state.eventsSeq = e.seq;
          state.events.push(e);
        }
      });
      state.events.sort(function (a, b) { return a.seq - b.seq; });
      if (state.events.length > 150) state.events = state.events.slice(-150);
      renderFeed(false);
      var root = el('feed');
      root.scrollTop = root.scrollHeight;
    }
  } catch (_) { /* ignore */ }
}

/* ------------------------- boot ------------------------- */

function tickClock() {
  el('clock').textContent = fmtTime(Date.now());
}
tickClock();
setInterval(tickClock, 1000);

(async function boot() {
  try {
    var res = await api('/api/me');
    if (res.status === 200 && res.data && res.data.user) {
      showDashboard(res.data.user);
      bootstrapData();
      return;
    }
  } catch (_) { /* fall through to login */ }
  showLogin(null);
})();
