// CNAF web UI. Plain JavaScript, no framework. Everything that comes from the
// server or from Docker is put on the page with textContent, never as HTML.
'use strict';

// ---------- helpers ----------

const $ = (sel, root = document) => root.querySelector(sel);
const $$ = (sel, root = document) => [...root.querySelectorAll(sel)];

function el(tag, attrs = {}, ...children) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(attrs)) {
    if (v === undefined || v === null || v === false) continue;
    if (k === 'class') e.className = v;
    else if (k === 'text') e.textContent = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else e.setAttribute(k, v === true ? '' : v);
  }
  for (const c of children.flat()) {
    if (c === null || c === undefined || c === false) continue;
    e.append(c instanceof Node ? c : document.createTextNode(String(c)));
  }
  return e;
}

function csrfToken() {
  const m = document.cookie.match(/(?:^|;\s*)cnaf_csrf=([^;]+)/);
  return m ? decodeURIComponent(m[1]) : '';
}

// api sends a request and returns the parsed JSON. A 401 goes to the login
// page. Errors throw with the server's message.
async function api(method, path, body) {
  const opts = { method, credentials: 'same-origin', headers: {} };
  if (method !== 'GET') opts.headers['X-CSRF-Token'] = csrfToken();
  if (body !== undefined) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = JSON.stringify(body);
  }
  const resp = await fetch(path, opts);
  const text = await resp.text();
  let data = null;
  try { data = text ? JSON.parse(text) : null; } catch { data = null; }
  // A 401 without CNAF's JSON comes from the login check: the session is
  // over. One with JSON is a handler asking for the password.
  if (resp.status === 401 && !(data && data.password)) {
    window.location.href = '/login';
    throw new Error('Your session has ended. Log in again.');
  }
  if (!resp.ok) {
    const err = new Error((data && data.error) || text.trim() || `Request failed (${resp.status})`);
    err.status = resp.status;
    err.password = data && data.password;
    throw err;
  }
  return data;
}

function fmtTime(ts) {
  if (!ts) return '';
  const d = new Date(ts);
  if (isNaN(d)) return ts;
  const today = new Date().toDateString() === d.toDateString();
  return today ? d.toLocaleTimeString() : d.toLocaleString();
}

function fmtAgo(ts) {
  const d = new Date(ts);
  if (!ts || isNaN(d) || d.getFullYear() < 2000) return '';
  let s = Math.max(0, (Date.now() - d.getTime()) / 1000);
  if (s < 60) return `${Math.floor(s)} s`;
  s /= 60; if (s < 60) return `${Math.floor(s)} min`;
  s /= 60; if (s < 48) return `${Math.floor(s)} h`;
  return `${Math.floor(s / 24)} d`;
}

function fmtDuration(a, b) {
  const s = Math.round((new Date(b) - new Date(a)) / 1000);
  if (!isFinite(s) || s < 0) return '';
  return s < 90 ? `${s} s` : `${Math.round(s / 60)} min`;
}

function debounce(fn, ms) {
  let t;
  return (...args) => { clearTimeout(t); t = setTimeout(() => fn(...args), ms); };
}

function setMsg(node, text, kind) {
  node.textContent = text || '';
  node.className = 'form-msg' + (kind ? ' ' + kind : '');
}

// ---------- state ----------

const app = {
  page: 'overview',
  tab: 'engine',
  state: null,   // /api/state
  passes: [],    // /api/activity
  openPasses: new Set(),
  ovFilter: 'all',  // overview tile filter
  ovSelected: '',   // key of the open box on the overview map
  logLines: [],
  security: null,
};

// ---------- routing ----------

function route() {
  const [page, tab] = (location.hash.replace(/^#/, '') || 'overview').split('/');
  app.page = ['overview', 'activity', 'log', 'settings'].includes(page) ? page : 'overview';
  if (app.page === 'settings') app.tab = ['engine', 'security', 'about'].includes(tab) ? tab : app.tab;
  for (const s of $$('[data-page]')) s.hidden = s.dataset.page !== app.page;
  for (const a of $$('[data-nav]')) {
    const on = a.dataset.nav === app.page;
    a.classList.toggle('active', on);
    if (on) a.setAttribute('aria-current', 'page'); else a.removeAttribute('aria-current');
  }
  for (const b of $$('[data-tab]')) {
    b.classList.toggle('active', b.dataset.tab === app.tab);
    b.setAttribute('aria-selected', String(b.dataset.tab === app.tab));
  }
  for (const p of $$('[data-tabpanel]')) p.hidden = p.dataset.tabpanel !== app.tab;
  if (app.page === 'overview') loadState();
  if (app.page === 'activity') { loadState(); loadActivity(); }
  if (app.page === 'log') loadLog();
  if (app.page === 'settings') loadSettings();
}

// ---------- overview ----------

async function loadState() {
  try {
    app.state = await api('GET', '/api/state');
  } catch (e) {
    if (e.status) showBanner(`Could not read the containers: ${e.message}`, true);
    return;
  }
  bannerOverride = '';
  $('#version').textContent = app.state.version ? 'v' + app.state.version.replace(/^v/, '') : '';
  $('#about-version').textContent = $('#version').textContent;
  renderBanner();
  renderOverview();
  renderIdle();
}

function masterLine(m) {
  if (!m.found) return { dot: 'error', text: 'Not found. CNAF watches for it and handles its containers when it starts.' };
  const up = m.state === 'running' ? `up ${fmtAgo(m.startedAt)}` : m.state;
  if (m.state !== 'running') return { dot: 'error', text: `${m.state}` };
  if (m.health === 'healthy') return { dot: 'ok', text: `healthy · ${up}` };
  if (m.health === 'unhealthy') return { dot: 'error', text: `unhealthy · ${up}` };
  if (m.health === 'starting') return { dot: 'warn', text: `starting · ${up}` };
  return { dot: 'ok', text: `running · ${up}` };
}

function depNote(d, m, settings) {
  const restartStopped = settings && settings.RESTART_STOPPED_DEPENDENTS && settings.RESTART_STOPPED_DEPENDENTS.value === 'true';
  const parts = [];
  let badge;
  if (d.status === 'ok') badge = el('span', { class: 'badge ok', text: 'On the current network' });
  else if (d.status === 'stale') badge = el('span', { class: 'badge warn', text: 'Old network' });
  else badge = el('span', { class: 'badge', text: 'Stopped' });

  if (d.status === 'stale') {
    if (d.reason === 'the master is not running') parts.push(`Waits for ${m.name} to start.`);
    else if (!d.template && !d.compose) parts.push('No Unraid template, so CNAF cannot recreate it.');
    else if (d.compose && !(settings.RECREATE_COMPOSE_DEPENDENTS && settings.RECREATE_COMPOSE_DEPENDENTS.value === 'true')) parts.push(`${capital(d.reason || 'cut off from the master')}. CNAF leaves docker compose containers alone: bring project ${d.compose} up again.`);
    else if (settings.FIX_STALE_ON_START && settings.FIX_STALE_ON_START.value === 'false') parts.push(`${capital(d.reason || 'cut off from the master')}. CNAF fixes it the next time ${m.name} starts.`);
    else parts.push(`${capital(d.reason || 'cut off from the master')}. CNAF fixes it the next time ${m.name} or CNAF starts.`);
  } else if (d.status === 'stopped') {
    parts.push(restartStopped ? `Started again when ${m.name} restarts.` : `Stays stopped when ${m.name} restarts.`);
  }
  if (d.compose && d.status !== 'stale') parts.push(`docker compose project ${d.compose}.`);
  else if (!d.template && d.status !== 'stale') parts.push('No Unraid template: CNAF leaves it alone.');
  return el('div', { class: 'dep-note' }, badge, parts.join(' '));
}

function capital(s) { return s ? s[0].toUpperCase() + s.slice(1) : s; }

// Overview filters, chosen with the summary tiles.
const OV_FILTERS = {
  all: () => true,
  ok: d => d.status === 'ok',
  stopped: d => d.status === 'stopped',
  attention: d => d.status === 'stale',
};

function depDot(d) {
  return d.status === 'ok' ? 'ok' : d.status === 'stale' ? 'warn' : '';
}

function depSub(d) {
  if (d.status === 'ok') return 'running';
  if (d.status === 'stale') return d.state === 'running' ? 'running, no network' : `${d.state}, no network`;
  return d.state || 'stopped';
}

// node is one box on the map. key identifies it across re-renders, so the
// open detail and the keyboard focus survive a live update.
function node(key, dot, name, sub, extraClass) {
  const open = app.ovSelected === key;
  return el('button', {
    type: 'button',
    class: `node ${dot || 'stopped'}${extraClass ? ' ' + extraClass : ''}`,
    'data-key': key,
    'aria-expanded': String(open),
    'aria-controls': open ? 'ov-detail' : null,
    onclick: () => { app.ovSelected = open ? '' : key; renderOverview(); },
  },
  el('span', { class: `dot ${dot}` }),
  el('span', { class: 'node-text' },
    el('span', { class: 'node-name', text: name }),
    el('span', { class: 'node-sub', text: sub })));
}

function masterDetail(m) {
  const line = masterLine(m);
  const rows = [el('div', { class: 'detail-title' }, el('span', { class: `dot ${line.dot}` }), m.name, el('span', { class: 'badge info', text: 'Master' }))];
  rows.push(el('p', { text: capital(line.text) + (line.text.endsWith('.') ? '' : '.') }));
  if (m.found) {
    rows.push(el('p', { class: 'muted', text: `Container id ${m.id}. ${m.dependents.length} ${m.dependents.length === 1 ? 'container uses' : 'containers use'} its network.` }));
  }
  return rows;
}

function depDetail(d, m, settings) {
  const rows = [el('div', { class: 'detail-title' }, el('span', { class: `dot ${depDot(d)}` }), d.name)];
  rows.push(el('p', { class: 'muted', text: `Docker state: ${d.state}. Uses the network of ${m.name}.` }));
  rows.push(depNote(d, m, settings));
  return rows;
}

function cutOffDetail(d) {
  const note = d.compose
    ? `Bring docker compose project ${d.compose} up again.`
    : d.template ? 'Its template does not name a master CNAF watches. Recreate it yourself.' : 'No Unraid template. Recreate it yourself.';
  return [
    el('div', { class: 'detail-title' }, el('span', { class: 'dot warn' }), d.name),
    el('p', { class: 'muted', text: `Docker state: ${d.state}. The container it used for its network is gone.` }),
    el('div', { class: 'dep-note' }, el('span', { class: 'badge warn', text: 'No network' }), note),
  ];
}

// mapGroup draws one master with lines to the containers that use its
// network, and the detail of the selected box below it.
function mapGroup(masterNode, deps, detail, emptyText) {
  const map = el('div', { class: 'map' + (masterNode ? '' : ' map-flat') });
  if (masterNode) {
    if (deps.length) masterNode.classList.add('has-deps');
    map.append(masterNode);
  }
  if (deps.length) map.append(el('ul', { class: 'map-deps' }, deps.map(n => el('li', {}, n))));
  else if (emptyText) map.append(el('div', { class: 'map-empty', text: emptyText }));
  const card = el('div', { class: 'card map-card' }, map);
  if (detail) card.append(el('div', { class: 'node-detail', id: 'ov-detail', role: 'region', 'aria-label': 'Details' }, detail));
  return card;
}

function renderOverview() {
  const st = app.state;
  const root = $('#ov-masters');
  const sum = $('#ov-summary');
  const focused = document.activeElement && document.activeElement.dataset ? document.activeElement.dataset.key || document.activeElement.dataset.filter : '';
  root.replaceChildren();
  sum.replaceChildren();
  if (!st || !st.engine) {
    root.append(el('div', { class: 'card empty', text: 'CNAF is starting. This page fills in as soon as it is ready.' }));
    return;
  }
  const deps = st.masters.flatMap(m => m.dependents);
  const cutOff = st.cutOff || [];
  const counts = {
    all: st.masters.length,
    ok: deps.filter(OV_FILTERS.ok).length,
    stopped: deps.filter(OV_FILTERS.stopped).length,
    attention: deps.filter(OV_FILTERS.attention).length + cutOff.length,
  };
  const filter = OV_FILTERS[app.ovFilter] ? app.ovFilter : 'all';
  const tile = (key, dot, label) => el('button', {
    type: 'button',
    class: 'summary-item',
    'data-filter': key,
    'aria-pressed': String(filter === key),
    title: key === 'all' ? 'Show everything' : 'Show only these',
    onclick: () => { app.ovFilter = filter === key ? 'all' : key; app.ovSelected = ''; renderOverview(); },
  },
  el('div', { class: 'summary-num', text: counts[key] }),
  el('div', { class: 'summary-label' }, dot !== null ? el('span', { class: `dot ${dot}` }) : null, label));
  sum.append(
    tile('all', null, counts.all === 1 ? 'master' : 'masters'),
    tile('ok', 'ok', 'on the current network'),
    tile('stopped', '', 'stopped'),
    tile('attention', 'warn', counts.attention === 1 ? 'needs attention' : 'need attention'),
  );

  const settings = st.engine.settings || {};
  const match = OV_FILTERS[filter];
  let shown = 0;
  for (const m of st.masters) {
    const mine = m.dependents.filter(match);
    if (filter !== 'all' && !mine.length) continue;
    const line = masterLine(m);
    const mkey = `m|${m.name}`;
    let detail = null;
    if (app.ovSelected === mkey) detail = masterDetail(m);
    const nodes = mine.map(d => {
      const key = `d|${m.name}|${d.name}`;
      if (app.ovSelected === key) detail = depDetail(d, m, settings);
      return node(key, depDot(d), d.name, depSub(d));
    });
    const sub = !m.found ? 'not found' : m.state !== 'running' ? m.state : m.health || 'running';
    root.append(mapGroup(node(mkey, line.dot, m.name, sub, 'master'), nodes, detail,
      m.found ? 'No containers use this network.' : 'Not found. CNAF watches for it.'));
    shown++;
  }
  if (cutOff.length && (filter === 'all' || filter === 'attention')) {
    let detail = null;
    const nodes = cutOff.map(d => {
      const key = `c|${d.name}`;
      if (app.ovSelected === key) detail = cutOffDetail(d);
      return node(key, 'warn', d.name, `${d.state}, no network`);
    });
    const card = mapGroup(null, nodes, detail);
    card.prepend(el('div', { class: 'card-head' },
      el('span', { class: 'dot warn' }),
      el('span', { class: 'card-title', text: 'Cut off, no master' }),
      el('span', { class: 'card-meta', text: 'The container they used for their network is gone' })));
    root.append(card);
    shown++;
  }
  if (!shown) root.append(el('div', { class: 'card empty', text: 'Nothing here right now.' }));
  // The selected box is gone (removed, or filtered out): forget it, so it
  // does not reopen by itself when a container of that name comes back.
  if (app.ovSelected && !$('#ov-detail')) app.ovSelected = '';
  if (focused) {
    const again = $(`[data-key="${CSS.escape(focused)}"], [data-filter="${CSS.escape(focused)}"]`);
    if (again) again.focus();
  }
}

// ---------- activity ----------

async function loadActivity() {
  try {
    const data = await api('GET', '/api/activity?limit=30');
    app.passes = data.passes || [];
  } catch (e) {
    return;
  }
  const running = app.passes.filter(p => p.state === 'running');
  // The newest pass and any running one start open.
  if (app.passes.length && !app.openPasses.size) app.openPasses.add(app.passes[app.passes.length - 1].id);
  for (const p of running) app.openPasses.add(p.id);
  renderActivity();
  renderIdle();
}

const STAGES = ['stop', 'rename', 'create', 'verify', 'cleanup'];

// passRows turns a pass's events into display rows: one row per step that
// is not about a container, and one row per container with its stages.
function passRows(p) {
  const rows = [];
  const byTarget = new Map();
  for (const e of p.steps) {
    const d = e.detail || {};
    if (e.target && ['recreate', 'skip', ...STAGES, 'rollback'].includes(e.step)) {
      let r = byTarget.get(e.target);
      if (!r) {
        r = { target: e.target, stages: {}, state: 'busy', note: '' };
        byTarget.set(e.target, r);
        rows.push(r);
      }
      if (d.kind === 'compose') r.compose = true;
      if (e.step === 'skip') { r.state = e.state === 'warn' ? 'warn' : 'skip'; r.note = `Skipped: ${d.reason || ''}`; }
      else if (e.step === 'recreate' && e.state === 'ok') { r.state = 'ok'; r.note = d.kind === 'compose' ? 'Recreated with docker compose' : d.how === 'started' ? 'Started, already on the current master' : (d.running === 'false' ? 'Recreated, left stopped as it was' : 'Recreated'); }
      else if (e.step === 'recreate' && e.state === 'error') { r.state = 'error'; r.note = capital(d.reason || 'failed'); }
      else if (e.step === 'rollback') r.stages.rollback = e.state;
      else if (STAGES.includes(e.step) && !r.compose) r.stages[e.step] = e.state === 'start' ? 'busy' : e.state;
      if (r.compose && r.state === 'busy') r.note = 'Recreating with docker compose';
      continue;
    }
    const row = stepRow(e, p);
    if (!row) continue;
    // The end of a wait replaces its start rather than adding a line.
    if (e.step === 'health_wait') {
      const i = rows.findIndex(r => r.wait);
      row.wait = true;
      if (i >= 0) { rows[i] = row; continue; }
    }
    rows.push(row);
  }
  // Once the pass has ended nothing is still busy.
  if (p.state !== 'running') {
    const end = p.state === 'interrupted' ? 'warn' : 'ok';
    for (const r of rows) {
      if (r.state === 'busy') r.state = end;
      if (r.icon === 'busy') r.icon = end;
      for (const k of Object.keys(r.stages || {})) if (r.stages[k] === 'busy') r.stages[k] = end;
    }
  }
  return rows;
}

function stepRow(e, p) {
  const d = e.detail || {};
  switch (e.step) {
    case 'health_wait':
      if (d.mode === 'fixed') return { icon: e.state === 'start' ? 'busy' : 'ok', label: e.state === 'start' ? `Waiting ${d.seconds} s for ${p.master}` : `Waited ${d.seconds} s for ${p.master}`, note: 'It has no healthcheck' };
      if (e.state === 'start') return { icon: 'busy', label: `Waiting for ${p.master} to be healthy`, note: `At most ${d.timeout} s` };
      if (e.state === 'ok') return { icon: 'ok', label: `${p.master} is healthy`, note: `After ${d.seconds} s` };
      return { icon: 'warn', label: `${p.master} not healthy after ${d.seconds} s`, note: `Going on anyway (${d.health || 'unknown'})` };
    case 'scan': {
      const names = (d.dependents || '').split(/\s+/).filter(Boolean);
      return { icon: 'ok', label: names.length ? `Found ${names.length} ${names.length === 1 ? 'container' : 'containers'} to check` : 'No containers to fix', note: names.join(', ') };
    }
    case 'stranded':
      return e.state === 'warn'
        ? { icon: 'warn', label: 'Containers cut off while CNAF was not running', note: `${d.containers}. Left as they are because FIX_STALE_ON_START is false.` }
        : { icon: 'warn', label: 'Containers cut off while CNAF was not running', note: d.containers };
    case 'folded':
      return { icon: 'ok', label: `${p.master} started ${d.times} more ${d.times === '1' ? 'time' : 'times'}`, note: 'Handled in this pass' };
    case 'queued':
      return { icon: 'skip', label: `${e.target} restarted meanwhile`, note: 'Its turn comes after this pass' };
    case 'pass':
      if (e.state === 'error') return { icon: 'error', label: 'Pass stopped', note: capital(d.reason || '') };
      return null;
    default:
      return null;
  }
}

function stageNodes(stages) {
  const out = el('span', { class: 'stages' });
  for (const s of STAGES) {
    const st = stages[s];
    const mark = st === 'ok' ? ' ✓' : st === 'busy' ? ' …' : st === 'error' ? ' ✗' : st === 'warn' ? ' ⚠' : '';
    out.append(el('span', { class: `stage ${st || ''}`, text: s + mark }));
  }
  if (stages.rollback) out.append(el('span', { class: `stage ${stages.rollback}`, text: 'rollback' + (stages.rollback === 'ok' ? ' ✓' : ' ✗') }));
  return out;
}

const ICON = { ok: '✓', warn: '⚠', error: '✗', busy: '●', skip: '⊘' };

function renderActivity() {
  const root = $('#act-passes');
  root.replaceChildren();
  if (!app.passes.length) {
    root.append(el('div', { class: 'card empty', text: 'Nothing yet. A pass shows up here when a master starts.' }));
    return;
  }
  for (const p of [...app.passes].reverse()) {
    const open = app.openPasses.has(p.id);
    const title = p.kind === 'startup' ? `CNAF checked ${p.master} at startup` : `${p.master} restarted`;
    const badge = { running: ['info', 'Working'], ok: ['ok', 'Done'], error: ['error', 'Problem'], interrupted: ['warn', 'Interrupted'] }[p.state] || ['', p.state];
    const head = el('div', {
      class: 'card-head pass-head', role: 'button', tabindex: '0', 'aria-expanded': String(open),
      onclick: () => togglePass(p.id),
      onkeydown: (ev) => { if (ev.key === 'Enter' || ev.key === ' ') { ev.preventDefault(); togglePass(p.id); } },
    },
      el('span', { class: 'pass-chev', text: '›' }),
      p.state === 'running' ? el('span', { class: 'dot busy' }) : null,
      el('span', { class: 'card-title', text: title }),
      el('span', { class: `badge ${badge[0]}`, text: badge[1] }),
      el('span', { class: 'card-meta', text: fmtTime(p.started) + (p.ended ? ` · ${fmtDuration(p.started, p.ended)}` : '') }));
    const body = el('div', { class: 'pass-body' });
    const rows = passRows(p);
    if (!rows.length) body.append(el('div', { class: 'empty', text: 'Started, no steps yet.' }));
    for (const r of rows) {
      if (r.target) {
        body.append(el('div', { class: 'step' },
          el('span', { class: `step-icon ${r.state}`, text: ICON[r.state] || '' }),
          el('span', { class: 'step-label', text: r.target }),
          el('span', { class: 'step-detail' }, Object.keys(r.stages).length ? stageNodes(r.stages) : null, r.note && Object.keys(r.stages).length ? ' ' : null, r.note || null)));
      } else {
        body.append(el('div', { class: 'step' },
          el('span', { class: `step-icon ${r.icon}`, text: ICON[r.icon] || '' }),
          el('span', { class: 'step-label', text: r.label }),
          el('span', { class: 'step-detail', text: r.note || '' })));
      }
    }
    root.append(el('div', { class: 'card pass' + (open ? ' open' : '') }, head, body));
  }
}

function togglePass(id) {
  if (app.openPasses.has(id)) app.openPasses.delete(id); else app.openPasses.add(id);
  renderActivity();
}

function renderIdle() {
  const box = $('#act-idle');
  box.replaceChildren();
  const masters = (app.state && app.state.engine && app.state.engine.masters) || [];
  const running = app.passes.filter(p => p.state === 'running');
  if (running.length) {
    box.append(el('span', { class: 'dot busy' }), `Working on ${running.map(p => p.master).join(', ')}.`);
    return;
  }
  const last = app.passes[app.passes.length - 1];
  let text = masters.length ? `Watching ${masters.join(', ')}.` : 'Waiting for CNAF to start.';
  if (last) text += ` Last pass ${fmtTime(last.ended || last.started)}, ${last.state === 'ok' ? 'all OK' : last.state === 'error' ? 'with a problem' : 'interrupted'}.`;
  box.append(el('span', { class: `dot ${last && last.state === 'error' ? 'error' : 'ok'}` }), text);
}

// ---------- log ----------

const LOG_MAX = 5000;
let logLoaded = false;

function logClass(line) {
  if (/✗|ERROR/.test(line)) return 'error';
  if (/⚠|WARN/.test(line)) return 'warn';
  if (/✓/.test(line)) return 'ok';
  return '';
}

async function loadLog() {
  if (logLoaded) return;
  try {
    const data = await api('GET', '/api/log?lines=2000');
    app.logLines = data.lines || [];
    logLoaded = true;
  } catch (e) {
    return;
  }
  renderLog();
  scrollLogToEnd();
}

function logMatches(line) {
  const f = $('#log-filter').value.trim().toLowerCase();
  return !f || line.toLowerCase().includes(f);
}

function renderLog() {
  const view = $('#log-view');
  const frag = document.createDocumentFragment();
  for (const l of app.logLines) if (logMatches(l)) frag.append(el('div', { class: `log-line ${logClass(l)}`, text: l }));
  view.replaceChildren(frag);
}

function atBottom(view) { return view.scrollHeight - view.scrollTop - view.clientHeight < 40; }
function scrollLogToEnd() { const v = $('#log-view'); v.scrollTop = v.scrollHeight; }

function addLogLine(line) {
  if (!logLoaded) return;
  app.logLines.push(line);
  const view = $('#log-view');
  const stick = $('#log-follow').checked && atBottom(view);
  if (app.logLines.length > LOG_MAX + 500) {
    // Trim in batches and draw again, so a filter keeps the right lines.
    app.logLines.splice(0, app.logLines.length - LOG_MAX);
    renderLog();
  } else if (logMatches(line)) {
    view.append(el('div', { class: `log-line ${logClass(line)}`, text: line }));
  }
  if (stick) scrollLogToEnd();
}

function initLog() {
  const view = $('#log-view');
  view.addEventListener('scroll', () => { $('#log-paused').hidden = !$('#log-follow').checked || atBottom(view); });
  $('#log-filter').addEventListener('input', debounce(() => { renderLog(); scrollLogToEnd(); }, 150));
  $('#log-follow').addEventListener('change', () => { if ($('#log-follow').checked) { scrollLogToEnd(); $('#log-paused').hidden = true; } });
  $('#log-download').addEventListener('click', () => {
    const blob = new Blob([app.logLines.join('\n') + '\n'], { type: 'text/plain' });
    const a = el('a', { href: URL.createObjectURL(blob), download: `cnaf-${new Date().toISOString().slice(0, 10)}.log` });
    document.body.append(a); a.click(); a.remove();
    setTimeout(() => URL.revokeObjectURL(a.href), 1000);
  });
}

// ---------- settings: engine ----------

const ENGINE_FIELDS = {
  MASTER_CONTAINER: { label: 'Master containers', type: 'text', help: 'The VPN or other container the others share a network with. Several are allowed, separated by commas. Names are case sensitive.' },
  MASTER_HEALTH_TIMEOUT: { label: 'Wait for healthy', type: 'number', unit: 'seconds', help: 'When the master has a healthcheck, CNAF waits until it is healthy, at most this long. Then it goes ahead anyway.' },
  RESTART_WAIT_TIME: { label: 'Wait after start', type: 'number', unit: 'seconds', help: 'For a master without a healthcheck: how long to wait after it starts.' },
  RESTART_STOPPED_DEPENDENTS: { label: 'Start stopped containers', type: 'bool', help: 'When the master restarts, also start its containers that were stopped at that moment, including ones you stopped on purpose. Off: they stay stopped.' },
  FIX_STALE_ON_START: { label: 'Repair at startup', type: 'bool', help: 'When CNAF starts, fix containers that lost their network while it was not running. Off: only list them in the log.' },
  RECREATE_COMPOSE_DEPENDENTS: { label: 'Recreate compose containers', type: 'bool', help: 'Recreate docker compose containers with docker compose. Needs the compose files mounted.' },
  SKIP_COMPOSE_DEPENDENTS: { label: 'Leave compose containers alone', type: 'bool', help: 'When the option above is off: leave docker compose containers alone and log which project to bring up.' },
  MAX_LOG_LINES: { label: 'Log length', type: 'number', unit: 'lines', help: 'Lines kept in the log file. Older lines are removed.' },
};

let engineSettings = [];

function sourceText(s) {
  if (s.locked) return 'Set by a container variable.';
  if (s.source === 'ui') return 'Set here.';
  return 'Default.';
}

function renderEngine() {
  const root = $('#engine-fields');
  root.replaceChildren();
  for (const s of engineSettings) {
    const f = ENGINE_FIELDS[s.key] || { label: s.key, type: 'text', help: '' };
    let input;
    if (f.type === 'bool') {
      const box = el('input', { type: 'checkbox', id: `eng-${s.key}`, 'data-key': s.key, disabled: s.locked });
      const word = el('span');
      const sync = () => { word.textContent = box.checked ? 'On' : 'Off'; };
      box.checked = s.value === 'true';
      box.addEventListener('change', sync);
      sync();
      input = el('label', { class: 'toggle' }, box, word);
    } else if (f.type === 'number') {
      const num = el('input', { type: 'number', id: `eng-${s.key}`, 'data-key': s.key, disabled: s.locked, min: '0' });
      num.value = s.value;
      input = el('div', { class: 'input-unit' }, num, el('span', { class: 'muted', text: f.unit }));
    } else {
      input = el('input', { type: 'text', id: `eng-${s.key}`, 'data-key': s.key, disabled: s.locked, spellcheck: 'false', autocomplete: 'off' });
      input.value = s.value;
    }
    const side = el('div', {}, input,
      el('div', { class: s.locked ? 'field-lock' : 'field-help', text: sourceText(s) }),
      s.source === 'ui' && !s.locked ? el('button', { type: 'button', class: 'btn btn-sm', text: 'Use default', onclick: () => saveEngine({ [s.key]: '' }) }) : null);
    root.append(el('div', { class: 'field' },
      el('div', {},
        el('label', { class: 'field-label', for: `eng-${s.key}`, text: f.label }),
        el('div', { class: 'field-key', text: s.key }),
        el('div', { class: 'field-help', text: f.help })),
      side));
  }
}

async function saveEngine(changes) {
  const msg = $('#engine-msg');
  if (!Object.keys(changes).length) { setMsg(msg, 'Nothing changed.'); return; }
  setMsg(msg, 'Saving…');
  try {
    const r = await api('PUT', '/api/settings/engine', changes);
    setMsg(msg, r.reload ? 'Saved. CNAF uses the new settings within a few seconds, after any pass it is running.' : 'Nothing changed.', 'ok');
    setTimeout(loadSettings, 4000);
  } catch (e) {
    setMsg(msg, e.message, 'error');
  }
}

function initEngineForm() {
  $('#engine-form').addEventListener('submit', (ev) => {
    ev.preventDefault();
    const changes = {};
    for (const s of engineSettings) {
      if (s.locked) continue;
      const input = $(`#eng-${s.key}`);
      const v = input.type === 'checkbox' ? String(input.checked) : input.value.trim();
      if (v !== s.value) changes[s.key] = v;
    }
    saveEngine(changes);
  });
}

// ---------- settings: security ----------

async function loadSettings() {
  try {
    const data = await api('GET', '/api/settings');
    engineSettings = data.engine;
    app.security = data.security;
  } catch (e) {
    setMsg($('#engine-msg'), e.message, 'error');
    return;
  }
  renderEngine();
  renderSecurity();
  renderBanner();
}

function renderSecurity() {
  const s = app.security;
  $('#sec-mode').value = s.authentication;
  $('#sec-required').value = s.authenticationRequired;
  $('#sec-networks').value = s.trustedNetworks || '';
  $('#sec-proxies').value = s.trustedProxies || '';
  $('#sec-ttl').value = s.sessionTtlDays;
  $('#sec-networks').disabled = s.trustedNetworksLocked;
  $('#sec-proxies').disabled = s.trustedProxiesLocked;
  $('#sec-networks-lock').hidden = !s.trustedNetworksLocked;
  $('#sec-proxies-lock').hidden = !s.trustedProxiesLocked;
  $('#logout').hidden = s.authentication === 'none';
}

// askPassword shows the password dialog and resolves with the password, or
// null when cancelled. Only Cancel or Escape closes it.
function askPassword(text) {
  return new Promise((resolve) => {
    const modal = $('#confirm-modal');
    const form = $('#confirm-form');
    const input = $('#confirm-password');
    const back = document.activeElement;
    $('#confirm-text').textContent = text;
    input.value = '';
    modal.hidden = false;
    input.focus();
    const done = (val) => {
      modal.hidden = true;
      form.removeEventListener('submit', onSubmit);
      $('#confirm-cancel').removeEventListener('click', onCancel);
      document.removeEventListener('keydown', onKey);
      if (back && back.focus) back.focus();
      resolve(val);
    };
    const onSubmit = (ev) => { ev.preventDefault(); done(input.value); };
    const onCancel = () => done(null);
    const onKey = (ev) => {
      if (ev.key === 'Escape') { done(null); return; }
      // Keep Tab inside the dialog.
      if (ev.key === 'Tab') {
        const f = $$('input, button', form);
        const first = f[0], last = f[f.length - 1];
        if (ev.shiftKey && document.activeElement === first) { ev.preventDefault(); last.focus(); }
        else if (!ev.shiftKey && document.activeElement === last) { ev.preventDefault(); first.focus(); }
      }
    };
    form.addEventListener('submit', onSubmit);
    $('#confirm-cancel').addEventListener('click', onCancel);
    document.addEventListener('keydown', onKey);
  });
}

function initSecurityForm() {
  $('#security-form').addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const msg = $('#security-msg');
    const body = {
      authentication: $('#sec-mode').value,
      authenticationRequired: $('#sec-required').value,
      trustedNetworks: $('#sec-networks').value.trim(),
      trustedProxies: $('#sec-proxies').value.trim(),
      sessionTtlDays: parseInt($('#sec-ttl').value, 10) || 0,
    };
    setMsg(msg, 'Saving…');
    let prompt = body.authentication === 'none'
      ? 'Turning login off lets anyone who can reach this page change CNAF. Enter your current password to confirm.'
      : 'This change affects who can open CNAF. Enter your current password to confirm.';
    for (;;) {
      try {
        const r = await api('PUT', '/api/settings/security', body);
        app.security = r.security;
        renderSecurity();
        renderBanner();
        setMsg(msg, 'Saved.', 'ok');
        return;
      } catch (e) {
        // A change to who can sign in needs the password. Ask until it is
        // right or cancelled; the server limits the attempts.
        if (e.password) {
          const pw = await askPassword(e.password === 'wrong' ? 'That is not the current password. Try again.' : prompt);
          if (pw === null) { setMsg(msg, 'Not saved.'); return; }
          body.confirmPassword = pw;
          continue;
        }
        setMsg(msg, e.message, 'error');
        return;
      }
    }
  });

  $('#password-form').addEventListener('submit', async (ev) => {
    ev.preventDefault();
    const msg = $('#password-msg');
    setMsg(msg, 'Saving…');
    try {
      await api('POST', '/api/auth/change-password', {
        current_password: $('#pw-current').value,
        new_password: $('#pw-new').value,
        new_password_confirm: $('#pw-confirm').value,
      });
      setMsg(msg, 'Password changed. Log in again with the new one.', 'ok');
      setTimeout(() => { window.location.href = '/login'; }, 1500);
    } catch (e) {
      setMsg(msg, e.message, 'error');
    }
  });

  $('#api-key-show').addEventListener('click', async () => {
    const input = $('#api-key');
    if ($('#api-key-show').textContent === 'Hide') {
      input.value = '••••••••••••••••';
      $('#api-key-show').textContent = 'Show';
      return;
    }
    try {
      const r = await api('GET', '/api/auth/api-key');
      input.value = r.api_key;
      $('#api-key-show').textContent = 'Hide';
    } catch (e) {
      setMsg($('#api-key-msg'), e.message, 'error');
    }
  });

  $('#api-key-regen').addEventListener('click', async () => {
    if (!window.confirm('Make a new API key? Scripts that use the old one stop working.')) return;
    try {
      const r = await api('POST', '/api/auth/regenerate-api-key');
      $('#api-key').value = r.api_key;
      $('#api-key-show').textContent = 'Hide';
      setMsg($('#api-key-msg'), 'New key made.', 'ok');
    } catch (e) {
      setMsg($('#api-key-msg'), e.message, 'error');
    }
  });
}

// ---------- banner ----------

let bannerOverride = '';

function showBanner(text, isError) {
  bannerOverride = text;
  const b = $('#banner');
  b.replaceChildren(el('div', { class: 'banner' + (isError ? ' error' : ''), text }));
}

function renderBanner() {
  if (bannerOverride) return;
  const b = $('#banner');
  b.replaceChildren();
  if (app.security && app.security.authentication === 'none') {
    b.append(el('div', { class: 'banner error', text: 'Login is off. Anyone who can reach this page can change CNAF. Turn it on in Settings, Security.' }));
  }
}

// ---------- live stream ----------

function setLive(kind, text) {
  $('#live-dot').className = 'dot ' + kind;
  $('#live-text').textContent = text;
}

const refreshActivity = debounce(() => { if (app.page === 'activity') loadActivity(); }, 300);
const refreshState = debounce(() => { if (app.page === 'overview' || app.page === 'activity') loadState(); }, 1500);
// A container started or stopped: show it quickly.
const refreshStateSoon = debounce(() => { if (app.page === 'overview' && !document.hidden) loadState(); }, 200);

let streamWasOpen = false;

function connectStream() {
  const es = new EventSource('/api/stream');
  let opened = false;
  es.addEventListener('open', () => {
    setLive('live', 'Live');
    // After a reconnect, fetch what was written while the stream was down.
    if (opened || streamWasOpen) {
      logLoaded = false;
      if (app.page === 'log') loadLog();
      refreshActivity();
      refreshState();
    }
    opened = true;
    streamWasOpen = true;
  });
  es.addEventListener('error', () => {
    setLive('warn', 'Reconnecting');
    // A closed stream may mean the session ended: a plain request finds out
    // and goes to the login page if so.
    if (es.readyState === EventSource.CLOSED) setTimeout(() => { loadState(); connectStream(); }, 5000);
  });
  es.addEventListener('docker', refreshStateSoon);
  es.addEventListener('log', (ev) => {
    try { addLogLine(JSON.parse(ev.data)); } catch { /* ignore */ }
  });
  es.addEventListener('event', (ev) => {
    let e;
    try { e = JSON.parse(ev.data); } catch { return; }
    refreshActivity();
    if (['pass', 'recreate', 'reload', 'engine', 'skip'].includes(e.step)) refreshState();
    if (e.step === 'reload' && app.page === 'settings') loadSettings();
  });
}

// ---------- start ----------

document.addEventListener('DOMContentLoaded', () => {
  for (const b of $$('[data-tab]')) b.addEventListener('click', () => { location.hash = `settings/${b.dataset.tab}`; });
  $('#logout').addEventListener('click', async () => {
    try { await fetch('/logout', { method: 'POST', credentials: 'same-origin', headers: { 'X-CSRF-Token': csrfToken() } }); } catch { /* go anyway */ }
    window.location.href = '/login';
  });
  initLog();
  initEngineForm();
  initSecurityForm();
  window.addEventListener('hashchange', route);
  route();
  loadSettings();
  connectStream();
  // Docker's events keep the overview live; this poll only covers a gap
  // in them, and keeps the uptimes current.
  setInterval(() => { if (app.page === 'overview' && !document.hidden) loadState(); }, 60000);
  document.addEventListener('visibilitychange', () => { if (!document.hidden && app.page === 'overview') loadState(); });
});
