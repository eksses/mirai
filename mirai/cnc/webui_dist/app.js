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
  loginBusy: false,
  catalog: null,          // {attacks:[], categories:[], user:{}}
  flagValues: {},         // flag name -> current input value
  activeTab: 'monitor',
  usersLoaded: false,
  historyLoaded: false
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
  el('tab-accounts').hidden = !user.admin;
  el('field-category').hidden = !user.admin;
  var quota = el('atk-quota');
  if (user.maxBots === -1) {
    quota.textContent = 'your quota: full net';
  } else if (typeof user.maxBots === 'number') {
    quota.textContent = 'your quota: ' + user.maxBots + ' bots';
  } else {
    quota.textContent = '';
  }
  connectStream();
  loadCatalog();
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
  state.catalog = null;
  state.flagValues = {};
  state.usersLoaded = false;
  state.historyLoaded = false;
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

/* =========================================================================
 * Full console: tabs, attack launcher, accounts, history
 * ====================================================================== */

/* ------------------------- toasts + modal ------------------------- */

function toast(level, text) {
  var wrap = el('toasts');
  var node = document.createElement('div');
  node.className = 'toast';
  node.dataset.level = level || 'info';
  node.textContent = text;
  wrap.appendChild(node);
  setTimeout(function () { node.classList.add('show'); }, 10);
  setTimeout(function () {
    node.classList.remove('show');
    setTimeout(function () { node.remove(); }, 350);
  }, 5000);
}

function confirmDialog(text) {
  return new Promise(function (resolve) {
    var modal = el('confirm-modal');
    el('confirm-text').textContent = text;
    modal.hidden = false;
    function close(result) {
      modal.hidden = true;
      el('confirm-ok').onclick = null;
      el('confirm-cancel').onclick = null;
      modal.onclick = null;
      resolve(result);
    }
    el('confirm-ok').onclick = function () { close(true); };
    el('confirm-cancel').onclick = function () { close(false); };
    modal.onclick = function (ev) { if (ev.target === modal) close(false); };
  });
}

function setInlineAlert(id, level, text) {
  var node = el(id);
  if (!text) { node.hidden = true; node.textContent = ''; return; }
  node.hidden = false;
  node.dataset.level = level || 'info';
  node.textContent = text;
}

/* ------------------------- tabs ------------------------- */

function switchTab(name) {
  state.activeTab = name;
  Array.prototype.forEach.call(document.querySelectorAll('.tab'), function (b) {
    b.classList.toggle('active', b.dataset.tab === name);
  });
  ['monitor', 'console', 'accounts', 'history'].forEach(function (sec) {
    var node = el('sec-' + sec);
    if (node) node.hidden = sec !== name;
  });
  if (name === 'accounts' && !state.usersLoaded) loadUsers();
  if (name === 'history' && !state.historyLoaded) loadHistory();
}

Array.prototype.forEach.call(document.querySelectorAll('.tab'), function (b) {
  b.addEventListener('click', function () { switchTab(b.dataset.tab); });
});

/* ------------------------- attack catalog ------------------------- */

var BOOL_FLAGS = { rand: 1, df: 1, urg: 1, ack: 1, psh: 1, rst: 1, syn: 1, fin: 1, gcip: 1 };

async function loadCatalog() {
  try {
    var res = await api('/api/attacks');
    if (res.status === 401) { showLogin('Session expired — please sign in again.'); return; }
    if (res.status !== 200 || !res.data) return;
    state.catalog = res.data;
    renderTypeOptions();
    renderCategoryOptions();
    renderReference();
    updatePreview();
  } catch (_) { /* retry on next interaction */ }
}

function currentAttack() {
  if (!state.catalog) return null;
  var name = el('atk-type').value;
  var list = state.catalog.attacks || [];
  for (var i = 0; i < list.length; i++) {
    if (list[i].name === name) return list[i];
  }
  return null;
}

function renderTypeOptions() {
  var sel = el('atk-type');
  var prev = sel.value;
  sel.textContent = '';
  (state.catalog.attacks || []).forEach(function (a) {
    var opt = document.createElement('option');
    opt.value = a.name;
    opt.textContent = a.name + ' — ' + a.description;
    sel.appendChild(opt);
  });
  if (prev) sel.value = prev;
  if (!sel.value && sel.options.length) sel.selectedIndex = 0;
  renderFlags();
}

function renderCategoryOptions() {
  var sel = el('atk-category');
  sel.textContent = '';
  var all = document.createElement('option');
  all.value = '';
  all.textContent = 'all categories';
  sel.appendChild(all);
  (state.catalog.categories || []).forEach(function (c) {
    var opt = document.createElement('option');
    opt.value = c;
    opt.textContent = c;
    sel.appendChild(opt);
  });
}

function renderFlags() {
  var root = el('atk-flags');
  root.textContent = '';
  var atk = currentAttack();
  if (!atk || !atk.flags || !atk.flags.length) {
    var empty = document.createElement('div');
    empty.className = 'empty';
    empty.textContent = atk ? 'No flags for this attack type' : 'Select an attack type';
    root.appendChild(empty);
    renderReference();
    updatePreview();
    return;
  }
  var seen = {};
  atk.flags.forEach(function (f) {
    seen[f.name] = true;
    var cell = document.createElement('label');
    cell.className = 'flag-cell';
    cell.title = f.description;

    var head = document.createElement('span');
    head.className = 'flag-name';
    head.textContent = f.name;
    head.title = f.description;

    var input;
    if (BOOL_FLAGS[f.name]) {
      input = document.createElement('select');
      ['', '0', '1'].forEach(function (v) {
        var o = document.createElement('option');
        o.value = v;
        o.textContent = v === '' ? 'default' : v;
        input.appendChild(o);
      });
    } else {
      input = document.createElement('input');
      input.type = 'text';
      input.placeholder = 'default';
      input.setAttribute('autocomplete', 'off');
      input.setAttribute('spellcheck', 'false');
    }
    input.dataset.flag = f.name;
    if (state.flagValues[f.name] !== undefined) input.value = state.flagValues[f.name];
    input.addEventListener('input', onFlagInput);
    input.addEventListener('change', onFlagInput);

    cell.append(head, input);
    root.appendChild(cell);
  });
  // drop state for flags no longer present
  Object.keys(state.flagValues).forEach(function (k) {
    if (!seen[k]) delete state.flagValues[k];
  });
  renderReference();
  updatePreview();
}

function onFlagInput(ev) {
  state.flagValues[ev.target.dataset.flag] = ev.target.value;
  updatePreview();
}

function renderReference() {
  var root = el('atk-reference');
  root.textContent = '';
  var atk = currentAttack();
  var list = atk ? [atk] : (state.catalog ? state.catalog.attacks : []);
  if (!list || !list.length) {
    var e0 = document.createElement('div');
    e0.className = 'empty';
    e0.textContent = 'Loading…';
    root.appendChild(e0);
    return;
  }
  list.forEach(function (a) {
    var block = document.createElement('div');
    block.className = 'ref-type';

    var title = document.createElement('div');
    title.className = 'ref-title';
    title.textContent = a.name;

    var desc = document.createElement('div');
    desc.className = 'ref-desc';
    desc.textContent = a.description;

    block.append(title, desc);

    if (a.flags && a.flags.length) {
      var ul = document.createElement('ul');
      ul.className = 'ref-flags';
      a.flags.forEach(function (f) {
        var li = document.createElement('li');
        var k = document.createElement('code');
        k.textContent = f.name;
        var d = document.createElement('span');
        d.textContent = f.description;
        li.append(k, d);
        ul.appendChild(li);
      });
      block.appendChild(ul);
    }
    root.appendChild(block);
  });
}

el('atk-type').addEventListener('change', function () {
  renderFlags();
  updatePreview();
});
el('atk-targets').addEventListener('input', updatePreview);
el('atk-duration').addEventListener('input', updatePreview);
el('atk-bots').addEventListener('input', updatePreview);

function buildCommand() {
  var type = el('atk-type').value;
  var targets = el('atk-targets').value.trim().replace(/\s*,\s*/g, ',');
  var duration = el('atk-duration').value;
  if (!type || !targets || !duration) return '';
  var parts = [type, targets, String(duration)];
  var flagEls = document.querySelectorAll('#atk-flags [data-flag]');
  Array.prototype.forEach.call(flagEls, function (input) {
    var v = (input.value || '').trim();
    if (v !== '') parts.push(input.dataset.flag + '=' + v);
  });
  return parts.join(' ');
}

function updatePreview() {
  var cmd = buildCommand();
  el('atk-preview').textContent = cmd || '—';
}

el('atk-reset-btn').addEventListener('click', function () {
  el('atk-targets').value = '';
  el('atk-duration').value = '60';
  el('atk-bots').value = '';
  state.flagValues = {};
  renderFlags();
  updatePreview();
  setInlineAlert('atk-result', 'info', '');
});

/* ------------------------- launch flow ------------------------- */

el('attack-form').addEventListener('submit', async function (ev) {
  ev.preventDefault();
  var cmd = buildCommand();
  if (!cmd) {
    setInlineAlert('atk-result', 'error', 'Fill in type, targets and duration first.');
    return;
  }

  var botRaw = el('atk-bots').value.trim();
  var botCount = null;
  if (botRaw !== '') {
    botCount = parseInt(botRaw, 10);
    if (isNaN(botCount) || botCount === 0 || botCount < -1) {
      setInlineAlert('atk-result', 'error', 'Bot count must be -1 (all) or a positive number.');
      return;
    }
  }
  var category = state.user && state.user.admin ? el('atk-category').value : '';
  var effective = botCount === null
    ? (state.user && typeof state.user.maxBots === 'number' ? state.user.maxBots : -1)
    : botCount;

  var summary = 'Launch this attack?\n\n' + cmd +
    '\nBots: ' + (effective === -1 ? 'all' : effective) +
    (category ? '\nCategory: ' + category : '');

  var ok = await confirmDialog(summary);
  if (!ok) return;

  var btn = el('atk-launch-btn');
  btn.disabled = true;
  btn.textContent = 'Launching…';
  try {
    var body = { command: cmd };
    if (botCount !== null) body.botCount = botCount;
    if (category) body.category = category;
    var res = await api('/api/attack', { method: 'POST', body: body });
    if (res.status === 200) {
      var d = res.data || {};
      var botLabel = d.botCount === -1 ? 'all bots' : d.botCount + ' bots';
      var msg = 'Queued: ' + (d.command || cmd) + ' → ' + botLabel +
        (d.category ? ' @' + d.category : '');
      setInlineAlert('atk-result', 'success', msg);
      toast('success', msg);
      updatePreview();
    } else if (res.status === 401) {
      showLogin('Session expired — please sign in again.');
    } else {
      var err = (res.data && res.data.error) || 'Launch failed (HTTP ' + res.status + ')';
      setInlineAlert('atk-result', 'error', err);
      toast('error', err);
    }
  } catch (_) {
    setInlineAlert('atk-result', 'error', 'Cannot reach the console backend.');
  } finally {
    btn.disabled = false;
    btn.textContent = 'Launch attack';
  }
});

/* ------------------------- accounts (admin) ------------------------- */

async function loadUsers() {
  var body = el('users-body');
  try {
    var res = await api('/api/users');
    if (res.status === 401) { showLogin('Session expired — please sign in again.'); return; }
    if (res.status === 403) {
      body.textContent = '';
      var tr0 = document.createElement('tr');
      var td0 = document.createElement('td');
      td0.colSpan = 5;
      td0.className = 'empty-cell';
      td0.textContent = 'Admin only';
      tr0.appendChild(td0);
      body.appendChild(tr0);
      return;
    }
    if (res.status !== 200 || !res.data) {
      setInlineAlert('usr-result', 'error', (res.data && res.data.error) || 'Failed to load users');
      return;
    }
    state.usersLoaded = true;
    renderUsers(res.data.users || []);
  } catch (_) {
    setInlineAlert('usr-result', 'error', 'Cannot reach the console backend.');
  }
}

function renderUsers(users) {
  var body = el('users-body');
  body.textContent = '';
  el('users-meta').textContent = users.length + ' account' + (users.length === 1 ? '' : 's');
  if (!users.length) {
    var tr0 = document.createElement('tr');
    var td0 = document.createElement('td');
    td0.colSpan = 5;
    td0.className = 'empty-cell';
    td0.textContent = 'No accounts';
    tr0.appendChild(td0);
    body.appendChild(tr0);
    return;
  }
  users.forEach(function (u) {
    var tr = document.createElement('tr');

    var tdName = document.createElement('td');
    tdName.className = 'cell-strong';
    tdName.textContent = u.username;

    var tdBots = document.createElement('td');
    tdBots.textContent = u.maxBots === -1 ? 'full net' : String(u.maxBots);

    var tdRole = document.createElement('td');
    var role = document.createElement('span');
    role.className = 'chip';
    role.dataset.state = u.admin ? 'ok' : 'warn';
    role.textContent = u.admin ? 'admin' : 'user';
    tdRole.appendChild(role);

    var tdDur = document.createElement('td');
    tdDur.textContent = u.durationLimit === 0 ? 'none' : u.durationLimit + 's';

    var tdCool = document.createElement('td');
    tdCool.textContent = u.cooldown === 0 ? 'none' : u.cooldown + 's';

    tr.append(tdName, tdBots, tdRole, tdDur, tdCool);
    body.appendChild(tr);
  });
}

el('user-form').addEventListener('submit', async function (ev) {
  ev.preventDefault();
  var btn = el('usr-create-btn');
  btn.disabled = true;
  btn.textContent = 'Creating…';
  try {
    var res = await api('/api/users', {
      method: 'POST',
      body: {
        username: el('usr-name').value,
        password: el('usr-pass').value,
        maxBots: parseInt(el('usr-bots').value, 10) || -1,
        durationLimit: parseInt(el('usr-duration').value, 10) || 0,
        cooldown: parseInt(el('usr-cooldown').value, 10) || 0
      }
    });
    if (res.status === 200) {
      var name = el('usr-name').value;
      setInlineAlert('usr-result', 'success', 'User "' + name + '" created.');
      toast('success', 'Account created: ' + name);
      el('user-form').reset();
      el('usr-bots').value = '-1';
      el('usr-duration').value = '0';
      el('usr-cooldown').value = '0';
      state.usersLoaded = false;
      loadUsers();
    } else if (res.status === 401) {
      showLogin('Session expired — please sign in again.');
    } else {
      var err = (res.data && res.data.error) || 'Create failed (HTTP ' + res.status + ')';
      setInlineAlert('usr-result', 'error', err);
      toast('error', err);
    }
  } catch (_) {
    setInlineAlert('usr-result', 'error', 'Cannot reach the console backend.');
  } finally {
    btn.disabled = false;
    btn.textContent = 'Create user';
  }
});

/* ------------------------- history ------------------------- */

async function loadHistory() {
  var body = el('history-body');
  try {
    var res = await api('/api/history?limit=50');
    if (res.status === 401) { showLogin('Session expired — please sign in again.'); return; }
    if (res.status !== 200 || !res.data) {
      body.textContent = '';
      var trE = document.createElement('tr');
      var tdE = document.createElement('td');
      tdE.colSpan = 5;
      tdE.className = 'empty-cell';
      tdE.textContent = (res.data && res.data.error) || 'Failed to load history';
      trE.appendChild(tdE);
      body.appendChild(trE);
      return;
    }
    state.historyLoaded = true;
    renderHistory(res.data.history || []);
  } catch (_) {
    body.textContent = '';
    var trF = document.createElement('tr');
    var tdF = document.createElement('td');
    tdF.colSpan = 5;
    tdF.className = 'empty-cell';
    tdF.textContent = 'Cannot reach the console backend';
    trF.appendChild(tdF);
    body.appendChild(trF);
  }
}

function renderHistory(rows) {
  var body = el('history-body');
  body.textContent = '';
  el('history-meta').textContent = rows.length + ' entr' + (rows.length === 1 ? 'y' : 'ies');
  el('history-scope').textContent = state.user && state.user.admin
    ? 'every launch recorded by the database (all users)'
    : 'your recorded launches';
  if (!rows.length) {
    var tr0 = document.createElement('tr');
    var td0 = document.createElement('td');
    td0.colSpan = 5;
    td0.className = 'empty-cell';
    td0.textContent = 'No attacks recorded yet';
    tr0.appendChild(td0);
    body.appendChild(tr0);
    return;
  }
  rows.forEach(function (h) {
    var tr = document.createElement('tr');

    var tdTime = document.createElement('td');
    tdTime.textContent = fmtTime(h.time * 1000) +
      (new Date().getFullYear() !== new Date(h.time * 1000).getFullYear()
        ? ' ' + new Date(h.time * 1000).toLocaleDateString() : '');

    var tdUser = document.createElement('td');
    tdUser.className = 'cell-strong';
    tdUser.textContent = h.username;

    var tdCmd = document.createElement('td');
    tdCmd.className = 'cell-mono';
    tdCmd.textContent = h.command;
    tdCmd.title = h.command;

    var tdDur = document.createElement('td');
    tdDur.textContent = h.duration + 's';

    var tdBots = document.createElement('td');
    tdBots.textContent = h.maxBots === -1 ? 'all' : String(h.maxBots);

    tr.append(tdTime, tdUser, tdCmd, tdDur, tdBots);
    body.appendChild(tr);
  });
}

el('history-refresh').addEventListener('click', loadHistory);
