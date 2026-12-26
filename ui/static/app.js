'use strict';

/* ---------- helpers. Everything from the API goes into the page as text, never as HTML. ---------- */
const $ = (s, r = document) => r.querySelector(s);

// h builds an element. A string child becomes a text node.
function h(tag, props, ...kids) {
  const e = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v == null || v === false) continue;
    if (k === 'class') e.className = v;
    else if (k === 'for') e.htmlFor = v;
    else if (k.startsWith('on')) e.addEventListener(k.slice(2), v);
    else if (k in e) e[k] = v;
    else e.setAttribute(k, v === true ? '' : v);
  }
  e.append(...kids.flat(Infinity).filter(k => k != null && k !== false));
  return e;
}

function icon(name) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('class', 'i');
  svg.setAttribute('aria-hidden', 'true');
  const use = document.createElementNS('http://www.w3.org/2000/svg', 'use');
  use.setAttribute('href', '#i-' + name);
  svg.append(use);
  return svg;
}

const plural = (n, one, many = one + 's') => n + ' ' + (n === 1 ? one : many);
const link = (href, text, cls) => h('a', { href, class: cls }, text);
const faint = text => h('span', { class: 'faint' }, text);
const code = text => h('code', {}, text);

// ago says how long ago a time was: 40s, 12m, 3h, 5d.
function ago(iso) {
  if (!iso) return '';
  const s = Math.max(0, (Date.now() - Date.parse(iso)) / 1000);
  if (s < 120) return Math.floor(s) + 's';
  if (s < 7200) return Math.floor(s / 60) + 'm';
  if (s < 172800) return Math.floor(s / 3600) + 'h';
  return Math.floor(s / 86400) + 'd';
}
const agoText = iso => (iso ? ago(iso) + ' ago' : 'never');

class ApiError extends Error {}

// api asks the API. A body that is a string is sent as it is, anything else as JSON.
async function api(method, path, body, headers = {}) {
  const init = { method, headers: { ...headers } };
  if (typeof body === 'string') {
    init.body = body;
    init.headers['Content-Type'] = 'text/plain';
  } else if (body !== undefined) {
    init.body = JSON.stringify(body);
    init.headers['Content-Type'] = 'application/json';
  }
  const r = await fetch('/api/' + path, init);
  const data = await r.json();
  if (!r.ok) throw Object.assign(new ApiError(data.error), { status: r.status, output: data.output, needYes: data.need_yes === true });
  if (method !== 'GET') loadCounts();
  return data;
}

// The sentences of an error, as the CLI says them.
const sentences = e => [h('pre', { class: 'lines' }, e.message), e.output && h('pre', { class: 'lines soft' }, e.output)];
const note = (kind, ic, ...kids) => h('div', { class: 'note is-' + kind, role: kind === 'bad' ? 'alert' : null }, icon(ic), h('div', {}, ...kids));
const errorNote = e => note('bad', 'error', sentences(e));

function toast(text) {
  const t = h('div', { class: 'toast' }, h('span', { class: 'lines' }, text));
  $('#toasts').append(t);
  setTimeout(() => t.remove(), 9000);
}

/* ---------- one action at a time. While one is asked about or runs, the action buttons are off. ---------- */
let busy = false;
let stale = false;

function lockActions() {
  for (const b of document.querySelectorAll('button[data-act]')) b.disabled = busy || stale || b.dataset.off === 'yes';
}

// actionButton is a button that starts an action. off: the machine cannot do it.
const actionButton = (props, ...kids) => h('button', { type: 'button', ...props, 'data-act': 'yes', 'data-off': props.disabled ? 'yes' : null, disabled: props.disabled || busy || stale }, ...kids);

// exclusive runs fn when no other action is on. A failure that is not an answer of the API is shown, and the action is not tried again.
async function exclusive(fn) {
  if (busy) return null;
  busy = true;
  lockActions();
  try {
    return await fn();
  } catch (e) {
    await ask({ title: 'Not done', parts: h('p', {}, `The request failed: ${e.message}. Read the page again to see what was done.`) });
    return null;
  } finally {
    busy = false;
    lockActions();
  }
}

/* ---------- the dialog. ask resolves when the person has chosen: {reboot} for the button, null for the rest. ok is the text of the button, or a function of the box. ---------- */
function ask({ title, parts = [], ok, danger, reboot }) {
  const dlg = $('#dlg');
  const text = typeof ok === 'function' ? ok : () => ok;
  let okButton = null;
  const box = reboot === undefined ? null : h('label', { class: 'box' }, h('input', { type: 'checkbox', checked: reboot, onchange: e => { okButton.textContent = text(e.target.checked); } }), 'Reboot now');
  okButton = ok && h('button', { class: 'btn ' + (danger ? 'wipe' : 'pri'), value: 'ok' }, text(reboot === true));
  const form = h('form', { method: 'dialog' }, h('h2', { id: 'dlg-t' }, title), parts, box,
    h('div', { class: 'foot' }, h('button', { class: 'btn', value: 'cancel' }, ok ? 'Cancel' : 'Close'), okButton));
  dlg.replaceChildren(form);
  dlg.returnValue = '';
  return new Promise(resolve => {
    dlg.addEventListener('close', () => resolve(dlg.returnValue === 'ok' ? { reboot: box ? $('input', box).checked : false } : null), { once: true });
    dlg.showModal();
  });
}

/* ---------- the states of a machine, from what the API says ---------- */
const GROUPS = { up: 'In stage 2', moving: 'Moving', parked: 'In stage 0', needs: 'Need you', off: 'Stopped' };
const FILES = ['hold', 'local', 'install'];

// filesOf: the files of an instance with the time of each. The list has them, and the page of one machine has flags.
function filesOf(m) {
  if (m.FILES) return m.FILES;
  const files = {};
  for (const f of FILES) if (m[f.toUpperCase()]) files[f] = m[f.toUpperCase() + '_SINCE'];
  return files;
}
const problemsOf = m => [].concat(m.PROBLEM || []).filter(Boolean);

// silent: stage 0 left more than 10 minutes ago, and the SSM agent has not answered since.
const silent = m => m.SSM !== null && Date.now() - Date.parse(m.NOW_SINCE) > 10 * 60 * 1000 && !(Date.parse(m.SSM_LAST_PING) >= Date.parse(m.NOW_SINCE));

// rebooted is when this page last rebooted a machine, by id.
const rebooted = {};

// answered: stage 2 is up when the last SSM ping is more than 10 seconds later than the report and than the last reboot.
// Without SSM there is the report alone.
function answered(m) {
  if (m.SSM === null) return true;
  const ping = Date.parse(m.SSM_LAST_PING);
  return ping > Date.parse(m.NOW_SINCE) + 10000 && ping > (rebooted[m.INSTANCE_ID] || 0) + 10000;
}

// EC2 shows a terminated instance for about an hour and then forgets it. Both are gone, and both have a folder to forget.
const isGone = m => m.EC2_STATE === 'gone' || m.EC2_STATE === 'terminated';

function stateOf(m) {
  const files = filesOf(m);
  let s;
  if (m.EC2_STATE !== 'running') s = [isGone(m) ? 'Gone' : 'Stopped', 'off', null];
  else if (m.NOW === 'stage 0 runs') s = [files.install ? 'Installing' : 'Stage 0 runs', 'moving', [20, 4]];
  else if (m.NOW === 'left stage 0' || (m.NOW === 'has not reached stage 0 yet' && files.local)) {
    s = answered(m) ? ['Stage 2', 'up', [31, 12]] : silent(m) ? ['No answer', 'needs', [31, 12]] : ['Moving', 'moving', [20, 4]];
  } else if (m.NOW === 'has not reached stage 0 yet') s = ['Waiting for stage 0', 'moving', [9, 12]];
  else if (m.NOW === 'stage 0 stays') s = files.hold ? ['Holding', 'parked', [20, 4]] : ['Stays in stage 0', 'needs', [20, 4]];
  else s = ['No report', 'parked', null];
  if (s[1] !== 'off' && problemsOf(m).length) s[1] = 'needs';
  return { label: s[0], group: s[1], lamp: s[2] };
}

function pill(m) {
  const s = stateOf(m);
  const ns = 'http://www.w3.org/2000/svg';
  const svg = document.createElementNS(ns, 'svg');
  svg.setAttribute('class', 'glyph g-' + s.group);
  svg.setAttribute('viewBox', '0 0 40 16');
  svg.setAttribute('aria-hidden', 'true');
  const path = document.createElementNS(ns, 'path');
  path.setAttribute('d', 'M2 12h36M9 12l6-8h10l6 8');
  svg.append(path);
  for (const [x, y] of [[9, 12], [20, 4], [31, 12]]) {
    const lit = s.lamp && s.lamp[0] === x && s.lamp[1] === y;
    const c = document.createElementNS(ns, 'circle');
    c.setAttribute('cx', x);
    c.setAttribute('cy', y);
    c.setAttribute('r', lit ? 3.7 : 2.4);
    if (lit) c.setAttribute('class', 'lit');
    svg.append(c);
  }
  return h('span', { class: 'pill' }, svg, s.label);
}

const label = m => m.NAME || m.INSTANCE_ID;
const filePills = m => {
  const names = Object.keys(filesOf(m));
  return names.length ? names.map(f => h('span', { class: 'tag file' }, f)) : faint('none');
};

function bar(rows) {
  const count = {};
  for (const m of rows) count[stateOf(m).group] = (count[stateOf(m).group] || 0) + 1;
  const parts = Object.keys(GROUPS).filter(g => count[g]);
  return h('div', { class: 'bar', role: 'img', 'aria-label': parts.map(g => count[g] + ' ' + GROUPS[g].toLowerCase()).join(', ') || 'No machines' },
    parts.map(g => h('span', { class: g, style: 'flex:' + count[g], title: count[g] + ' ' + GROUPS[g].toLowerCase() })));
}

/* ---------- the actions on machines ---------- */
// What each action says, and what the button says that confirms it. box: the dialog asks first, and has a box
// to reboot now. reboots: the action is a reboot.
const VERBS = {
  install: { title: 'Install', ok: reboot => (reboot ? 'Wipe disk 1, install and reboot' : 'Set install'), box: true, danger: true,
    text: 'The wipe comes at the next boot of the machine, not now. It installs stage 1 and stage 2, and what is on disk 1 is lost.' },
  reboot: { title: 'Reboot', ok: 'Reboot', reboots: true },
  hold: { title: 'Hold', ok: 'Hold', box: true, text: 'The next boot stays in stage 0, with SSM, and touches no disk.' },
  local: { title: 'Boot local', ok: 'Boot local', box: true, text: 'The next boots boot stage 2, also with install there.' },
  'clear-hold': { title: 'Clear hold on', ok: 'Clear hold', box: true, text: 'The next boot goes on as the other files say.' },
  'clear-local': { title: 'Clear local on', ok: 'Clear local', box: true, text: 'The next boot goes on as the other files say.' },
  'clear-install': { title: 'Clear install on', ok: 'Clear install' },
  forget: { title: 'Forget', ok: 'Delete the folder', danger: true },
};

// The button of the second dialog says what the API then does.
const okText = (verb, reboot) => {
  const ok = VERBS[verb].ok;
  return typeof ok === 'function' ? ok(reboot) : verb === 'reboot' || !reboot ? ok : ok + ' and reboot';
};

// act does one action on machines, with labels the names to show. The dialog asks first, for every reboot too, and names the
// machines. It asks the API without "yes" first. It resolves when the person and the API are done: null when nothing was
// sent, else {done, reboot}.
async function act(verb, ids, labels, running = true) {
  const v = VERBS[verb];
  const who = labels.length === 1 ? labels[0] : plural(ids.length, 'machine');
  let reboot = !!v.reboots;
  if (v.box || v.reboots) {
    const names = h('ul', { class: 'who' }, ids.map((id, i) => h('li', {}, labels[i] === id ? code(id) : [labels[i], ' ', code(id)])));
    const go = await ask({ title: `${v.title} ${who}?`, parts: [v.text && h('p', {}, v.text), names], ok: v.ok, danger: v.danger, reboot: v.box && running ? true : undefined });
    if (!go) return null;
    if (v.box) ({ reboot } = go);
  }
  return send(verb, ids, reboot, false, who);
}

async function send(verb, ids, reboot, yes, who) {
  const v = VERBS[verb];
  try {
    const sentAt = Date.now();
    const r = await api('POST', 'instances/' + verb, { ids, reboot, yes });
    if (reboot) for (const id of ids) rebooted[id] = sentAt;
    toast(r.output);
    return { done: true, reboot };
  } catch (e) {
    if (!(e instanceof ApiError)) throw e;
    if (e.status === 409 && e.needYes && !yes) {
      const go = await ask({ title: `${v.title} ${who}?`, parts: sentences(e), ok: okText(verb, reboot), danger: v.danger });
      return go ? send(verb, ids, reboot, true, who) : { done: false, reboot: false };
    }
    await ask({ title: `${v.title} ${who}`, parts: sentences(e) });
    return { done: false, reboot: false };
  }
}

// confirmThen asks, then runs the call. An error shows its sentences, and the dialog has no button that goes on.
async function confirmThen(title, parts, ok, call) {
  if (!await ask({ title, parts, ok, danger: true })) return null;
  try {
    return await call();
  } catch (e) {
    if (!(e instanceof ApiError)) throw e;
    await ask({ title: 'Not done', parts: sentences(e) });
    return null;
  }
}

/* ---------- the shell ---------- */
const counts = {};
const countSeq = {};
let lastRead = '';

// setCount sets a count that a page has just read. A read of the count that started before is dropped.
function setCount(key, value) {
  countSeq[key] = (countSeq[key] || 0) + 1;
  counts[key] = value;
  drawNav();
}

function drawNav() {
  const item = (page, text, ic) => h('li', {}, h('a', { href: '#/' + page, 'data-page': page }, icon(ic), text,
    counts[page] == null ? null : h('span', { class: 'num' + (page === 'check' && counts[page] ? ' on' : '') }, counts[page])));
  $('#nav').replaceChildren(h('h2', {}, 'Fleet'), h('ul', {}, item('machines', 'Machines', 'machines')),
    h('h2', {}, 'Bucket'), h('ul', {}, item('definitions', 'Definitions', 'definitions'), item('scripts', 'Scripts', 'scripts'), item('check', 'Check', 'check')));
  markNav();
}

function markNav() {
  const first = location.hash.replace(/^#\/?/, '').split(/[/?]/)[0];
  const page = first.startsWith('new-') ? first.slice(4) + 's' : first;
  for (const a of document.querySelectorAll('.side a[data-page]')) {
    if (a.dataset.page === page) a.setAttribute('aria-current', 'page');
    else a.removeAttribute('aria-current');
  }
}

function setCrumbs(parts) {
  $('#crumbs').replaceChildren(...parts.map(([text, href], i) => h('li', {}, href && i < parts.length - 1 ? link(href, text) : h('span', {}, text))));
}

function read() {
  lastRead = new Date().toLocaleTimeString();
  $('#read').textContent = lastRead;
}

// loadCounts reads the lists for the numbers in the navigation. A failure shows in the number.
async function loadCounts() {
  const get = async (key, path, count) => {
    const mine = countSeq[key] = (countSeq[key] || 0) + 1;
    let value;
    try {
      value = count(await api('GET', path));
    } catch (e) {
      value = '!';
      $('.side').title = e.message;
    }
    if (countSeq[key] !== mine) return;
    counts[key] = value;
    drawNav();
  };
  await Promise.all([
    get('machines', 'instances', r => r.length),
    get('definitions', 'definitions', r => r.length),
    get('scripts', 'scripts', r => r.length),
    get('check', 'check', r => r.FINDINGS.length),
  ]);
}

// sectionMenu is the list of the sections of a page. A click goes to the section, and does not change the route.
function sectionMenu(items) {
  const links = items.map(([id, text]) => h('a', { href: location.hash, onclick: e => {
    e.preventDefault();
    $('#' + id).scrollIntoView();
    links.forEach(l => l.removeAttribute('aria-current'));
    e.currentTarget.setAttribute('aria-current', 'true');
  } }, text));
  return h('nav', { class: 'menu2', 'aria-label': 'Sections of this page' }, h('ul', {}, links.map(a => h('li', {}, a))));
}

/* ---------- Machines ---------- */
const GROUP_ORDER = ['needs', 'moving', 'parked', 'up', 'off'];

async function machinesPage(_, params) {
  const rows = await api('GET', 'instances');
  setCount('machines', rows.length);
  if (!rows.length) {
    const node = h('div', {}, h('div', { class: 'head' }, h('h1', { tabindex: -1 }, 'Machines')), h('p', { class: 'none' }, 'No machines'));
    return { title: 'Machines', crumbs: [['Machines']], node };
  }
  const view = { state: params.get('state') || '', q: params.get('q') || '', def: params.get('def') || '', pending: params.get('pending') === '1' };
  const chosen = new Set();
  const defs = [...new Set(rows.map(m => m.DEFINITION).filter(Boolean))].sort();
  const sorted = [...rows].sort((a, b) => GROUP_ORDER.indexOf(stateOf(a).group) - GROUP_ORDER.indexOf(stateOf(b).group) || label(a).localeCompare(label(b)));
  const tools = h('div', { class: 'tools' });
  const chips = h('div', { class: 'chips', role: 'group', 'aria-label': 'Show machines by state' });
  const tbody = h('tbody', { id: 'rows' });
  const all = h('input', { type: 'checkbox', id: 'sel-all', 'aria-label': 'Select all machines shown' });
  const needs = sorted.filter(m => stateOf(m).group === 'needs');

  const shown = () => sorted.filter(m => {
    const s = stateOf(m);
    const text = [label(m), m.INSTANCE_ID, m.DEFINITION, s.label, ...Object.keys(filesOf(m))].join(' ').toLowerCase();
    return (!view.state || s.group === view.state) && (!view.def || m.DEFINITION === view.def) &&
      (!view.pending || Object.keys(filesOf(m)).length) && text.includes(view.q.toLowerCase().trim());
  });

  const keep = () => {
    const p = new URLSearchParams();
    if (view.state) p.set('state', view.state);
    if (view.q) p.set('q', view.q);
    if (view.def) p.set('def', view.def);
    if (view.pending) p.set('pending', '1');
    history.replaceState(null, '', '#/machines' + (p.size ? '?' + p : ''));
  };

  const doAll = verb => actThenRoute(verb, [...chosen].map(id => rows.find(m => m.INSTANCE_ID === id)));

  const drawTools = () => {
    const find = h('input', { id: 'q', type: 'search', 'aria-label': 'Find a machine by name, id, definition or state', placeholder: 'Find by name, id or definition', value: view.q,
      oninput: e => { view.q = e.target.value; keep(); draw(false); } });
    const def = h('select', { id: 'def', 'aria-label': 'Definition', onchange: e => { view.def = e.target.value; keep(); draw(false); } },
      h('option', { value: '' }, 'All definitions'), defs.map(d => h('option', { selected: d === view.def }, d)));
    const pending = h('input', { type: 'checkbox', id: 'pending', checked: view.pending, onchange: e => { view.pending = e.target.checked; keep(); draw(false); } });
    if (chosen.size) {
      tools.replaceChildren(h('b', {}, plural(chosen.size, 'machine') + ' selected'),
        h('div', { class: 'btns' }, ['hold', 'local', 'reboot', 'install'].map(v => actionButton({ class: v === 'install' ? 'btn sm bad' : 'btn sm', onclick: () => doAll(v) }, VERBS[v].title)),
          h('button', { class: 'btn sm bare', type: 'button', onclick: () => { chosen.clear(); draw(); all.focus(); } }, 'Clear the selection')));
    } else {
      tools.replaceChildren(h('div', { class: 'find' }, icon('search'), find), h('label', {}, h('span', { class: 'sr' }, 'Definition'), def),
        h('label', { class: 'box' }, pending, 'Only with a pending file'), h('span', { class: 'end', id: 'count' }));
    }
  };

  // draw fills the table. With full it also draws the tools again, which a keystroke in the find box must not do.
  const draw = (full = true) => {
    const list = shown();
    // A machine that the filter hides is not chosen any more.
    const hidden = [...chosen].filter(id => !list.some(m => m.INSTANCE_ID === id));
    hidden.forEach(id => chosen.delete(id));
    if (full || hidden.length) drawTools();
    for (const chip of chips.children) chip.setAttribute('aria-pressed', String(view.state === chip.value));
    if ($('#count')) $('#count').textContent = list.length === rows.length ? '' : `${list.length} of ${rows.length} shown`;
    tbody.replaceChildren(...list.map(m => h('tr', {},
      h('td', { class: 'c-sel' }, h('input', { type: 'checkbox', 'aria-label': 'Select ' + label(m), checked: chosen.has(m.INSTANCE_ID),
        onchange: e => { e.target.checked ? chosen.add(m.INSTANCE_ID) : chosen.delete(m.INSTANCE_ID); drawTools(); updateSelection(list); } })),
      h('td', { 'data-l': 'Machine' }, link('#/machines/' + m.INSTANCE_ID, label(m), 'name'), h('span', { class: 'sub mono' }, m.INSTANCE_ID)),
      h('td', { 'data-l': 'State' }, pill(m), problemsOf(m).map(p => h('span', { class: 'sub lines' }, p))),
      h('td', { 'data-l': 'Definition' }, m.DEFINITION ? link('#/definitions/' + m.DEFINITION, m.DEFINITION) : faint('not known')),
      h('td', { 'data-l': 'Pending file' }, filePills(m)),
      h('td', { 'data-l': 'Last seen' }, m.SSM_LAST_PING ? agoText(m.SSM_LAST_PING) : faint(m.SSM || 'not read')),
      h('td', { class: 'c-act' }, isGone(m) ? actionButton({ class: 'btn sm', onclick: () => actThenRoute('forget', [m]) }, 'Forget')
        : link('#/machines/' + m.INSTANCE_ID, 'Open', 'btn sm')))));
    if (!list.length) tbody.replaceChildren(h('tr', {}, h('td', { colSpan: 7, class: 'none' }, 'No machine matches.')));
    updateSelection(list);
  };
  const updateSelection = list => {
    const on = list.filter(m => chosen.has(m.INSTANCE_ID)).length;
    all.disabled = !list.length;
    all.checked = list.length > 0 && on === list.length;
    all.indeterminate = on > 0 && on < list.length;
  };
  all.addEventListener('change', () => {
    for (const m of shown()) all.checked ? chosen.add(m.INSTANCE_ID) : chosen.delete(m.INSTANCE_ID);
    draw();
  });

  const counted = { '': rows.length };
  for (const m of rows) {
    const group = stateOf(m).group;
    counted[group] = (counted[group] || 0) + 1;
  }
  for (const [g, text] of Object.entries({ '': 'All', ...GROUPS })) {
    chips.append(h('button', { class: 'chip', type: 'button', value: g, onclick: () => { view.state = g; keep(); draw(false); } },
      g && h('span', { class: 'dot ' + g }), text + ' ', h('b', {}, counted[g] || 0)));
  }
  const node = h('div', {},
    h('div', { class: 'head' }, h('div', {}, h('h1', { tabindex: -1 }, 'Machines'),
      h('p', {}, `Each of the ${rows.length} machines reads the bucket at every boot. To change one, set a file and reboot it.`))),
    bar(rows), chips,
    needs.length ? h('div', { class: 'duo one' }, h('section', { class: 'panel', 'aria-labelledby': 'h-need' },
      h('h2', { id: 'h-need' }, needs.length === 1 ? '1 machine needs you' : needs.length + ' machines need you'),
      h('ul', { class: 'need' }, needs.map(m => h('li', {}, h('div', {}, link('#/machines/' + m.INSTANCE_ID, label(m), 'name'), ' ', h('span', { class: 'soft' }, stateOf(m).label),
        h('p', { class: 'lines' }, problemsOf(m).join('\n') || (m.NOW === 'stage 0 stays' ? 'Stage 0 stays, and no hold is set. Open the machine to read its report.' : m.NOW))), link('#/machines/' + m.INSTANCE_ID, 'Open', 'btn sm')))))) : null,
    tools,
    h('table', { class: 'tbl', id: 'fleet' }, h('caption', { class: 'sr' }, 'Machines of the bucket ' + $('#bucket-name').textContent),
      h('thead', {}, h('tr', {}, h('td', { class: 'c-sel' }, h('label', { class: 'box' }, all, h('span', {}, 'Select all'))), ['Machine', 'State', 'Definition', 'Pending file', 'Last seen'].map(t => h('th', { scope: 'col' }, t)), h('td'))), tbody));
  return { title: 'Machines', crumbs: [['Machines']], node, after: () => draw() };
}

/* ---------- Machine ---------- */
let watching = null;
const moving = m => m.NOW === 'stage 0 runs' || stateOf(m).label === 'Moving';

// actThenRoute does an action on machines of a list, and reads the page again. An answer that comes after the
// operator has gone to another page does nothing there.
function actThenRoute(verb, machines, to) {
  return exclusive(async () => {
    const mine = generation;
    const r = await act(verb, machines.map(m => m.INSTANCE_ID), machines.map(label));
    if (r?.done && mine === generation) {
      if (to) location.hash = to;
      else route();
    }
  });
}

function stopWatch() {
  if (watching) clearInterval(watching.timer);
  watching = null;
}

// startWatch reads the machine again every 3 seconds, until it has settled or 5 minutes are over. It has
// settled when it is not Moving, and its report has stayed the same for 2 reads.
function startWatch(page, m) {
  stopWatch();
  const w = { id: m.INSTANCE_ID, key: m.NOW + m.NOW_SINCE, same: 0, until: Date.now() + 5 * 60 * 1000, state: 'reading' };
  const id = w.id;
  w.timer = setInterval(async () => {
    try {
      const m = await api('GET', 'instances/' + id);
      if (watching !== w) return;
      read();
      let state = 'reading';
      const key = m.NOW + m.NOW_SINCE;
      w.same = key === w.key ? w.same + 1 : 0;
      w.key = key;
      if (stateOf(m).group !== 'moving' && w.same >= 2) {
        stopWatch();
        state = null;
      } else if (Date.now() > w.until) {
        stopWatch();
        state = 'gave up';
      }
      paintMachine(page, m, state);
    } catch (e) {
      if (watching !== w) return;
      stopWatch();
      $('#main').prepend(errorNote(e));
    }
  }, 3000);
  watching = w;
  return w;
}

const WHAT = {
  hold: 'Stage 0 stays in memory with SSM and touches no disk. It wins over the others.',
  local: 'Boots the OS on disk 1, even when install is set.',
  install: 'Stage 0 wipes disk 1 and installs both stages, then deletes this file.',
};
const UNDO = { hold: 'clear-hold', local: 'clear-local', install: 'clear-install' };

async function machinePage(id) {
  stopWatch();
  let m;
  try {
    m = await api('GET', 'instances/' + id);
  } catch (e) {
    if (!(e instanceof ApiError) || !e.message.startsWith('EC2 does not know')) throw e;
    return { title: id, crumbs: [['Machines', '#/machines'], [id]], node: h('div', {}, h('h1', {}, id), errorNote(e),
      h('p', {}, actionButton({ class: 'btn', onclick: () => actThenRoute('forget', [{ INSTANCE_ID: id }], '#/machines') }, 'Forget it'))) };
  }
  // The node and the form belong to this page alone.
  const page = { node: h('div', { id: 'machine' }), form: valuesForm(m, await api('GET', 'definitions')) };
  return { title: label(m), crumbs: [['Machines', '#/machines'], [label(m)]], node: page.node, after: () => {
    paintMachine(page, m, moving(m) ? startWatch(page, m).state : null);
  } };
}

// actThenWatch does an action on the machine and reads it again. An answer that comes after the operator has gone to
// another page draws nothing there and starts no watch.
function actThenWatch(page, verb, m) {
  return exclusive(async () => {
    const mine = generation;
    const r = await act(verb, [m.INSTANCE_ID], [label(m)], m.EC2_STATE === 'running');
    if (!r || mine !== generation) return;
    let fresh;
    try {
      fresh = await api('GET', 'instances/' + m.INSTANCE_ID);
    } catch (e) {
      if (mine !== generation) return;
      stale = true;
      page.node.prepend(note('warn', 'warn', h('span', { class: 'lines' }, (r.done ? 'The action was done, but reading the machine again failed: ' : 'Reading the machine again failed: ') + e.message + '\nThis page is old.\n'),
        h('button', { class: 'btn sm', type: 'button', onclick: () => route() }, 'Read it again')));
      return;
    }
    if (mine !== generation) return;
    read();
    paintMachine(page, fresh, r.done && (r.reboot || fresh.NOW === 'stage 0 runs') ? startWatch(page, fresh).state : null);
  });
}

function paintMachine(page, m, watchState) {
  const files = filesOf(m);
  const id = m.INSTANCE_ID;
  const problems = problemsOf(m);
  const button = (verb, text, cls = '', disabled = false) => actionButton({ class: 'btn ' + cls, disabled, onclick: () => actThenWatch(page, verb, m) }, text);
  const running = m.EC2_STATE === 'running';
  const banner = watchState === 'reading' ? note('info', 'clock', 'Reading again every 3 seconds, until the machine has settled. It stops after 5 minutes.')
    : watchState === 'gave up' ? note('warn', 'warn', 'The machine did not settle in 5 minutes, so the UI stopped reading it. ',
      h('button', { class: 'btn sm', type: 'button', onclick: () => route() }, 'Read it again')) : null;
  const factRow = (fact, value, from) => h('tr', {}, h('td', { 'data-l': 'Fact' }, h('b', {}, fact)), h('td', { class: 'wide full', 'data-l': 'Value' }, value), h('td', { 'data-l': 'Told by' }, from));
  const state = stateOf(m);
  const primary = files.hold ? 'clear-hold' : files.local ? 'clear-local' : files.install ? 'clear-install'
    : state.group === 'needs' || !running ? 'hold' : 'reboot';
  const action = (verb, disabled) => button(verb, VERBS[verb].ok, verb === primary ? 'pri' : '', disabled);

  const values = h('table', { class: 'tbl mx' }, h('caption', { class: 'sr' }, 'The keys of the machine and the file that gives each'),
    h('thead', {}, h('tr', {}, ['Key', 'Value', 'Comes from'].map(t => h('th', { scope: 'col' }, t)))),
    h('tbody', {}, ['STAGE1_IMAGE', 'STAGE2_IMAGE', 'TRANSITION', 'STAGE0_SCRIPTS', 'STAGE2_SCRIPTS'].map(k => {
      const order = m[k + '_ORDER'];
      return h('tr', {}, h('th', { scope: 'row' }, k),
        h('td', { 'data-l': 'Value' }, m[k] ? h('span', { class: 'mono' }, m[k]) : faint('not set'),
          order ? h('ol', { class: 'soft', style: 'margin:4px 0 0 18px' }, order.split(',').map(s => h('li', {}, s))) : null),
        h('td', { 'data-l': 'Comes from' }, m[k + '_FROM'] ? code(m[k + '_FROM']) : faint('no file')));
    })));

  const fileRow = f => h('tr', {}, h('td', { 'data-l': 'File' }, code(f)),
    h('td', { 'data-l': 'Now' }, files[f] ? [h('span', { class: 'tag' }, 'set'), ' ', h('span', { class: 'soft' }, agoText(files[f]))] : faint('not set')),
    h('td', { class: 'wide full', 'data-l': 'What it does' }, WHAT[f]),
    h('td', { class: 'c-act' }, files[f] ? button(UNDO[f], 'Clear ' + f, 'sm') : null));

  const top = [
    h('div', { class: 'head' }, h('div', {}, h('div', { class: 'title' }, h('h1', { tabindex: -1 }, label(m)), pill(m)),
      h('div', { class: 'meta' }, h('span', { class: 'mono' }, id),
        h('span', {}, 'Definition ', m.DEFINITION ? link('#/definitions/' + m.DEFINITION, m.DEFINITION) : 'not known'), h('span', {}, 'EC2: ' + m.EC2_STATE))),
      h('div', { class: 'btns' },
        action(files.hold ? 'clear-hold' : 'hold'),
        action(files.local ? 'clear-local' : 'local'),
        action('reboot', !running),
        files.install ? action('clear-install') : null,
        button('install', 'Install', 'bad'))),
    banner,
    problems.map(p => note('bad', 'error', h('span', { class: 'lines' }, p))),
    m.WARNING ? note('warn', 'warn', h('span', { class: 'lines' }, m.WARNING)) : null,
  ];

  const sections = [
    h('section', { class: 'sec', id: 's-now' }, h('h2', {}, 'Now'),
      report(m, state),
      h('table', { class: 'tbl' }, h('caption', { class: 'sr' }, 'What is known about ' + label(m)),
        h('thead', {}, h('tr', {}, ['Fact', 'Value', 'Told by'].map(t => h('th', { scope: 'col' }, t)))),
        h('tbody', {},
          factRow('Report', m.STAGE0_COMMIT ? ['stage 0 commit ', code(m.STAGE0_COMMIT)] : 'none', 'Report'),
          factRow('SSM agent', m.SSM_LAST_PING ? `${m.SSM}, answered ${agoText(m.SSM_LAST_PING)}` : String(m.SSM ?? 'not read'), 'SSM'),
          factRow('Instance', m.EC2_STATE, 'EC2'),
          factRow('Group tag', m.GROUP_ID ? code('ec2-install-boot-group-id = ' + m.GROUP_ID) : 'none, so it uses default', 'EC2')))),
    h('section', { class: 'sec', id: 's-next' }, h('h2', {}, 'Next boot'), h('p', {}, m.NEXT_BOOT)),
    h('section', { class: 'sec', id: 's-values' }, h('h2', {}, 'Values'),
      h('p', {}, 'The machine looks up each key on its own. The first file that has the key gives it.'), values, page.form),
    h('section', { class: 'sec', id: 's-files' }, h('h2', {}, 'Files in S3'),
      h('p', {}, code(`instances/${id}/`), ' The order is always hold, local, install.'),
      h('table', { class: 'tbl' }, h('caption', { class: 'sr' }, 'Control files of ' + label(m)),
        h('thead', {}, h('tr', {}, ['File', 'Now', 'What it does'].map(t => h('th', { scope: 'col' }, t)), h('td'))), h('tbody', {}, FILES.map(fileRow)))),
  ];
  const menu = sectionMenu([['s-now', 'Now'], ['s-next', 'Next boot'], ['s-values', 'Values'], ['s-files', 'Files in S3']]);
  page.node.replaceChildren(...[top, h('div', { class: 'detail' }, menu, h('div', {}, sections))].flat(Infinity).filter(Boolean));
}

// Stage 0 puts the reason just before its closing line on a failed boot.
function report(m, state) {
  const last = m.REPORT.at(-1);
  let reason = last;
  if (state.group === 'off') reason = 'EC2: ' + m.EC2_STATE;
  else if (state.label === 'No answer') reason = 'SSM: ' + (m.SSM_LAST_PING ? agoText(m.SSM_LAST_PING) : m.SSM);
  else if (m.NOW === 'has not reached stage 0 yet') reason = null;
  else if (m.NOW === 'stage 0 stays' && /^(FAILED, staying|staying in stage 0\. A reboot)/.test(last)) reason = m.REPORT.at(-2) || last;
  else if (m.NOW === 'left stage 0') reason = m.REPORT.find(line => line.startsWith('installed ')) || last;
  const detail = ['left stage 0', 'has not reached stage 0 yet'].includes(m.NOW) ? m.NOW : '';
  const when = m.NOW_SINCE ? agoText(m.NOW_SINCE) : '';
  return h('div', { class: 'said' + (state.group === 'needs' ? ' is-needs' : '') },
    h('div', { class: 'title' }, h('strong', {}, state.label),
      h('span', { class: 'soft' }, [detail, when].filter(Boolean).join(' · '))),
    reason && (m.REPORT.length !== 1 || reason !== last) && h('p', {}, reason),
    m.REPORT.length ? h('pre', { class: 'lines raw', 'aria-label': 'The report of stage 0' }, m.REPORT.join('\n')) : h('p', {}, 'The machine has written no report.'));
}

// valuesForm is the form of the values of one machine. It sends the keys that changed, and an empty value removes a key.
function valuesForm(m, definitions) {
  const own = `instances/${m.INSTANCE_ID}/definition.env`;
  const keys = ['STAGE1_IMAGE', 'STAGE2_IMAGE', 'TRANSITION', 'STAGE0_SCRIPTS', 'STAGE2_SCRIPTS'];
  const first = {};
  const inputs = {};
  const field = k => {
    first[k] = m[k + '_FROM'] === own ? m[k] : '';
    const input = k === 'TRANSITION'
      ? h('select', { id: 'own-' + k }, ['', 'switchroot', 'kexec'].map(v => h('option', { value: v, selected: v === first[k] }, v || 'as the definition says')))
      : h('input', { id: 'own-' + k, class: 'mono', value: first[k], placeholder: m[k] || 'not set', autocomplete: 'off' });
    inputs[k] = input;
    return h('div', { class: 'field' }, h('label', { for: 'own-' + k }, k), input);
  };
  const def = h('select', { id: 'own-DEFINITION' }, h('option', { value: '' }, 'no change'), h('option', { value: '-' }, 'remove its own definition'),
    definitions.map(d => h('option', {}, d)));
  const result = h('div');
  const save = async () => {
    const changed = {};
    for (const k of keys) if (inputs[k].value.trim() !== first[k]) changed[k] = inputs[k].value.trim();
    if (def.value) changed.DEFINITION = def.value === '-' ? '' : def.value;
    if (!Object.keys(changed).length) return result.replaceChildren(note('info', 'info', 'Nothing changed.'));
    const mine = generation;
    try {
      const r = await api('PUT', 'instances', { ids: [m.INSTANCE_ID], keys: changed });
      toast(r.output);
      if (mine === generation) route();
    } catch (e) {
      if (!(e instanceof ApiError)) throw e;
      result.replaceChildren(errorNote(e));
    }
  };
  return h('details', { id: 's-own' }, h('summary', { class: 'btn' }, 'Change for this machine'),
    h('form', { class: 'stack', onsubmit: e => { e.preventDefault(); save(); } },
      h('p', { class: 'soft' }, 'These win over the definition. Leave a field empty to use the value of the definition. Images count at the next install. The file is ', code(own), '.'),
      h('div', { class: 'field' }, h('label', { for: 'own-DEFINITION' }, 'DEFINITION'), def), keys.map(field),
      h('div', { class: 'btns' }, h('button', { class: 'btn pri', type: 'submit' }, 'Save the values of this machine')), result));
}

/* ---------- Definitions ---------- */
const KEYS = ['STAGE1_IMAGE', 'STAGE2_IMAGE', 'TRANSITION', 'STAGE0_SCRIPTS', 'STAGE2_SCRIPTS'];
const shortImage = image => (image || '').replace(/^docker\.io\//, '');

async function definitionsPage() {
  const [names, rows] = await Promise.all([api('GET', 'definitions'), api('GET', 'instances')]);
  const docs = await Promise.all(names.map(n => api('GET', 'definitions/' + n)));
  setCount('definitions', names.length);
  const card = (name, doc) => {
    const users = rows.filter(m => m.DEFINITION === name);
    const scripts = k => (doc[k + '_ORDER'] || '').split(',').filter(Boolean);
    const kv = (t, v) => [h('dt', {}, t), h('dd', {}, v)];
    return h('li', { class: 'card' }, h('h2', {}, link('#/definitions/' + name, name), h('small', {}, (name === 'default' ? 'the fallback, ' : '') + plural(users.length, 'machine'))),
      bar(users),
      h('dl', { class: 'kv' }, kv('Stage 1', doc.STAGE1_IMAGE ? h('span', { class: 'mono', title: doc.STAGE1_IMAGE }, shortImage(doc.STAGE1_IMAGE)) : faint('none')),
        kv('Stage 2', doc.STAGE2_IMAGE ? h('span', { class: 'mono', title: doc.STAGE2_IMAGE }, shortImage(doc.STAGE2_IMAGE)) : faint('none')),
        kv('Transition', doc.TRANSITION || faint('switchroot')),
        kv('Stage 0 runs', scripts('STAGE0_SCRIPTS').join(', ') || faint('no script')),
        kv('Stage 2 gets', scripts('STAGE2_SCRIPTS').join(', ') || faint('no script'))),
      problemsOf(doc).map(p => h('span', { class: 'tag warn lines' }, p)),
      h('div', { class: 'btns' }, link('#/definitions/' + name, 'Open', 'btn sm')));
  };
  const node = h('div', {}, h('div', { class: 'head' }, h('div', {}, h('h1', { tabindex: -1 }, 'Definitions'),
    h('p', {}, 'A definition says which two images a kind of machine gets. A machine takes the one its group tag names, and ', code('default'), ' for every key that is not set there.')),
    h('div', { class: 'btns' }, link('#/new-definition', 'New definition', 'btn pri'))),
    names.length ? h('ul', { class: 'cards' }, names.map((n, i) => card(n, docs[i]))) : h('p', { class: 'none' }, 'No definitions'));
  return { title: 'Definitions', crumbs: [['Definitions']], node };
}

// definitionForm is the form of a definition: the two images, the transition and the two lists of scripts.
// It gives the node and the keys that the operator changed. A changed key that is empty is removed.
function definitionForm(doc, file, scripts) {
  const mine = k => (doc && doc[k + '_FROM'] === file ? doc[k] : '');
  const inherited = k => (doc && doc[k] && doc[k + '_FROM'] !== file ? `${doc[k]} (from ${doc[k + '_FROM']})` : 'not set');
  const text = {};
  const image = (k, title) => {
    text[k] = h('input', { id: 'f-' + k, class: 'mono', value: mine(k), placeholder: inherited(k), autocomplete: 'off' });
    return h('div', { class: 'field' }, h('label', { for: 'f-' + k }, title), text[k]);
  };
  const radios = ['', 'switchroot', 'kexec'].map(v => h('label', {}, h('input', { type: 'radio', name: 'TRANSITION', value: v, checked: v === mine('TRANSITION') }),
    h('span', {}, v || 'Not set', h('span', { class: 'sub' },
      { '': 'The machine uses what default says, and switchroot when nothing does.', switchroot: 'Stage 2 runs on the kernel of stage 1.', kexec: 'Stage 1 starts the kernel of stage 2.' }[v]))));
  const picks = {};
  const start = { STAGE1_IMAGE: mine('STAGE1_IMAGE'), STAGE2_IMAGE: mine('STAGE2_IMAGE'), TRANSITION: mine('TRANSITION') };
  const picker = (k, title) => {
    const named = mine(k).split(',').filter(Boolean);
    const all = [...new Set([...scripts, ...named])].sort();
    const boxes = all.map(s => h('input', { type: 'checkbox', value: s, checked: named.includes(s), onchange: () => number() }));
    const badges = all.map(s => h('span', { class: 'used' }));
    const number = () => {
      let n = 0;
      boxes.forEach((b, i) => { badges[i].textContent = b.checked ? 'runs ' + ++n : ''; badges[i].hidden = !b.checked; });
    };
    picks[k] = boxes;
    start[k] = boxes.filter(b => b.checked).map(b => b.value).join(',');
    number();
    return h('div', { class: 'field' }, h('div', { class: 'lab' }, title),
      all.length ? h('div', { class: 'picks', role: 'group', 'aria-label': title }, all.map((s, i) => h('label', {}, boxes[i], h('span', { class: 'mono' }, s),
        scripts.includes(s) ? null : h('span', { class: 'tag warn' }, 'missing'), badges[i]))) : h('p', { class: 'soft' }, 'The bucket has no script yet.'),
      inherited(k) !== 'not set' ? h('span', { class: 'sub' }, 'Without a choice here: ' + inherited(k)) : null);
  };
  const node = h('div', { class: 'form' },
    h('section', { class: 'sec', id: 's-images' }, h('h2', {}, 'Images'), h('p', {}, 'Saving writes one file and reboots nothing. A machine gets new images at its next install.'),
      h('div', { class: 'stack' }, image('STAGE1_IMAGE', 'Stage 1 image'), image('STAGE2_IMAGE', 'Stage 2 image'))),
    h('section', { class: 'sec', id: 's-transition' }, h('h2', {}, 'Transition'), h('p', {}, 'How stage 1 enters stage 2. A change counts at the next reboot of every machine here.'),
      h('fieldset', { class: 'radio' }, h('legend', { class: 'sr' }, 'Transition'), radios)),
    h('section', { class: 'sec', id: 's-scripts' }, h('h2', {}, 'Scripts'),
      h('p', {}, 'They run as root, in the order of their names. Stage 0 runs the first list in place of its built-in steps. Stage 2 gets the second list at its next install.'),
      h('div', { class: 'stack' }, picker('STAGE0_SCRIPTS', 'Stage 0 scripts'), picker('STAGE2_SCRIPTS', 'Stage 2 scripts'))));
  const keys = () => {
    const out = {};
    for (const k of ['STAGE1_IMAGE', 'STAGE2_IMAGE']) out[k] = text[k].value.trim();
    out.TRANSITION = $('input[name=TRANSITION]:checked', node).value;
    for (const k of ['STAGE0_SCRIPTS', 'STAGE2_SCRIPTS']) out[k] = picks[k].filter(b => b.checked).map(b => b.value).join(',');
    return Object.fromEntries(Object.entries(out).filter(([k, v]) => v !== start[k]));
  };
  return { node, keys };
}

async function definitionPage(name) {
  const [first, scripts, rows] = await Promise.all([api('GET', 'definitions/' + name), api('GET', 'scripts'), api('GET', 'instances')]);
  const users = rows.filter(m => m.DEFINITION === name);
  const file = `definitions/${name}/definition.env`;
  let doc;
  let form;
  const notes = h('div');
  const result = h('div');
  const formBox = h('form', { onsubmit: e => { e.preventDefault(); save(); } });
  // draw shows a document that was read, with its version: the notes, the form and the placeholders come from it.
  const draw = fresh => {
    doc = fresh;
    form = definitionForm(doc, file, scripts);
    notes.replaceChildren(...problemsOf(doc).map(p => note('bad', 'error', h('span', { class: 'lines' }, p))), ...(doc.WARNING ? [note('warn', 'warn', h('span', { class: 'lines' }, doc.WARNING))] : []));
    formBox.replaceChildren(form.node,
      h('div', { class: 'save' }, h('span', { class: 'soft' }, 'The file is written over the version that you read.'), h('button', { class: 'btn pri', type: 'submit' }, 'Save the definition')), result);
  };
  const save = async () => {
    const keys = form.keys();
    if (!Object.keys(keys).length) return result.replaceChildren(note('info', 'info', 'Nothing changed.'));
    form.node.inert = true;
    try {
      const r = await api('PUT', 'definitions/' + name, { keys }, { 'If-Match': doc.ETAG });
      draw(await api('GET', 'definitions/' + name));
      result.replaceChildren(note('ok', 'check', h('span', { class: 'lines' }, r.output)));
    } catch (e) {
      form.node.inert = false;
      if (!(e instanceof ApiError)) throw e;
      result.replaceChildren(e.status === 412
        ? note('bad', 'error', h('span', { class: 'lines' }, 'Somebody changed this definition while you had it open. Nothing was written. ' + e.message + '\n'),
          h('button', { class: 'btn sm', type: 'button', onclick: () => route() }, 'Load it again'))
        : errorNote(e));
    }
  };
  const del = () => confirmThen(`Delete ${name}?`, [h('p', {}, 'This deletes ', code(`definitions/${name}/`), '.')], 'Delete ' + name, async () => {
    toast((await api('DELETE', 'definitions/' + name)).output);
    location.hash = '#/definitions';
  });
  draw(first);
  const node = h('div', {},
    h('div', { class: 'head' }, h('div', {}, h('h1', { tabindex: -1 }, name), h('div', { class: 'meta' }, h('span', {}, plural(users.length, 'machine') + ' use it'), code(file)))),
    notes,
    h('div', { class: 'detail' }, sectionMenu([['s-images', 'Images'], ['s-transition', 'Transition'], ['s-scripts', 'Scripts'], ['s-machines', 'Machines that use it'], ['s-delete', 'Delete']]), h('div', {},
    formBox,
    h('section', { class: 'sec', id: 's-machines' }, h('h2', {}, 'Machines that use it'),
      users.length ? h('table', { class: 'tbl' }, h('caption', { class: 'sr' }, 'Machines that use ' + name),
        h('thead', {}, h('tr', {}, ['Machine', 'State', 'Pending file'].map(t => h('th', { scope: 'col' }, t)))),
        h('tbody', {}, users.map(m => h('tr', {}, h('td', { 'data-l': 'Machine' }, link('#/machines/' + m.INSTANCE_ID, label(m), 'name')), h('td', { 'data-l': 'State' }, pill(m)),
          h('td', { 'data-l': 'Pending file' }, filePills(m)))))) : h('p', {}, 'No machine uses this definition.')),
    h('section', { class: 'sec', id: 's-delete' }, h('h2', {}, 'Delete'),
      h('div', { class: 'btns' }, h('button', { class: 'btn bad', type: 'button', onclick: del }, 'Delete ' + name))))));
  return { title: name, crumbs: [['Definitions', '#/definitions'], [name]], node };
}

async function newDefinitionPage() {
  const scripts = await api('GET', 'scripts');
  const form = definitionForm(null, '', scripts);
  const nameInput = h('input', { id: 'dn', required: true, pattern: '[A-Za-z0-9][A-Za-z0-9._\\-]*', autocomplete: 'off' });
  const result = h('div');
  const create = async () => {
    try {
      const r = await api('POST', 'definitions/' + nameInput.value.trim(), { keys: form.keys() });
      toast(r.output);
      location.hash = '#/definitions/' + nameInput.value.trim();
    } catch (e) {
      if (!(e instanceof ApiError)) throw e;
      result.replaceChildren(errorNote(e));
    }
  };
  const node = h('div', {}, h('div', { class: 'head' }, h('div', {}, h('h1', { tabindex: -1 }, 'New definition'),
    h('p', {}, 'A machine uses it when its group tag has this name.'))),
  h('form', { onsubmit: e => { e.preventDefault(); create(); } },
    h('div', { class: 'form' }, h('div', { class: 'field' }, h('label', { for: 'dn' }, 'Name'), nameInput,
      h('span', { class: 'sub' }, 'Letters, digits, dot, dash and underscore.'))),
    form.node, h('div', { class: 'save' }, h('span', { class: 'soft' }, 'Set at least one value.'), h('button', { class: 'btn pri', type: 'submit' }, 'Create the definition')), result));
  return { title: 'New definition', crumbs: [['Definitions', '#/definitions'], ['New definition']], node };
}

/* ---------- Scripts ---------- */
// namedBy shortens the line of scriptUsers: "definitions/web/definition.env (STAGE2_SCRIPTS)" is "web (STAGE2_SCRIPTS)".
const namedBy = u => u.replace(/^(?:definitions|instances)\/([^/]+)\/definition\.env/, '$1');

async function scriptsPage() {
  const names = await api('GET', 'scripts');
  const used = await Promise.all(names.map(n => api('GET', 'scripts/' + n)));
  setCount('scripts', names.length);
  const node = h('div', {}, h('div', { class: 'head' }, h('div', {}, h('h1', { tabindex: -1 }, 'Scripts'),
    h('p', {}, 'Scripts in ', code('scripts/'), ' run as root. Stage 0 runs the ones that STAGE0_SCRIPTS names, in place of its built-in steps. Stage 2 gets the ones that STAGE2_SCRIPTS names.')),
  h('div', { class: 'btns' }, link('#/new-script', 'Upload a script', 'btn pri'))),
  names.length ? h('table', { class: 'tbl' }, h('caption', { class: 'sr' }, 'Scripts of the bucket'),
    h('thead', {}, h('tr', {}, h('th', { scope: 'col' }, 'Script'), h('th', { scope: 'col' }, 'Named by'), h('td'))),
    h('tbody', {}, names.map((n, i) => h('tr', {}, h('td', { 'data-l': 'Script' }, link('#/scripts/' + n, n, 'name')),
      h('td', { 'data-l': 'Named by' }, used[i].used_by.length ? used[i].used_by.map(u => h('span', { class: 'tag file' }, namedBy(u))).flatMap(t => [t, ' ']) : faint('no file')),
      h('td', { class: 'c-act' }, link('#/scripts/' + n, 'Open', 'btn sm')))))) :
    h('p', { class: 'none' }, 'There are no scripts yet. Most definitions need none.'));
  return { title: 'Scripts', crumbs: [['Scripts']], node };
}

// scriptEditor is a text area with a file picker. It gives the node and the text.
function scriptEditor(body) {
  const area = h('textarea', { id: 'script-body', class: 'editor', rows: 16, 'aria-label': 'The script' }, body);
  const pick = h('input', { type: 'file', id: 'script-file', 'aria-label': 'Load a script from a file',
    onchange: async e => { if (e.target.files[0]) area.value = await e.target.files[0].text(); } });
  return { area, pick, node: h('div', { class: 'stack' }, h('div', { class: 'field' }, h('label', { for: 'script-body' }, 'Content'), area), h('div', { class: 'field' }, h('label', { for: 'script-file' }, 'Or load it from a file'), pick)) };
}

// putScript writes the script. A script that has other content needs "yes": the person sees the CLI's sentences first.
async function putScript(name, body, etag) {
  const headers = etag ? { 'If-Match': etag } : {};
  try {
    return await api('PUT', 'scripts/' + name, body, headers);
  } catch (e) {
    if (!(e instanceof ApiError) || e.status !== 409 || !e.needYes) throw e;
    const go = await ask({ title: `Replace ${name}?`, parts: sentences(e), ok: 'Replace the script', danger: true });
    return go ? api('PUT', `scripts/${name}?yes=true`, body, headers) : null;
  }
}

async function scriptPage(name) {
  const s = await api('GET', 'scripts/' + name);
  const editor = scriptEditor(s.body);
  const result = h('div');
  const save = async () => {
    try {
      const sent = editor.area.value;
      const r = await putScript(name, sent, s.etag);
      if (!r) return;
      // The version and the text come together. A text that was edited since the save stays.
      const fresh = await api('GET', 'scripts/' + name);
      s.etag = fresh.etag;
      if (editor.area.value === sent) editor.area.value = fresh.body;
      result.replaceChildren(note('ok', 'check', h('span', { class: 'lines' }, r.output)));
    } catch (e) {
      if (!(e instanceof ApiError)) throw e;
      result.replaceChildren(e.status === 412
        ? note('bad', 'error', h('span', { class: 'lines' }, 'Somebody changed this script while you had it open. Nothing was written. ' + e.message + '\n'),
          h('button', { class: 'btn sm', type: 'button', onclick: () => route() }, 'Load it again'))
        : errorNote(e));
    }
  };
  const del = () => confirmThen(`Delete ${name}?`, [h('p', {}, 'This deletes ', code('scripts/' + name), '.')], 'Delete ' + name, async () => {
    toast((await api('DELETE', 'scripts/' + name)).output);
    location.hash = '#/scripts';
  });
  const node = h('div', {}, h('div', { class: 'head' }, h('div', {}, h('h1', { tabindex: -1 }, name),
    h('p', {}, 'It runs as root on the machines. Stage 0 runs a changed script from its next boot on. Stage 2 gets it at the next install of a machine.')),
  h('div', { class: 'btns' }, h('button', { class: 'btn bad', type: 'button', onclick: del }, 'Delete'))),
  h('section', { class: 'sec' }, h('h2', {}, 'Named by'),
    s.used_by.length ? h('ul', { class: 'soft', style: 'margin-left:20px' }, s.used_by.map(u => h('li', {}, code(u)))) : h('p', {}, 'No file names this script, so it can be deleted.'),
    s.broken ? note('warn', 'warn', h('span', { class: 'lines' }, 'These files cannot be read, and may name it too: ' + s.broken)) : null),
  h('form', { onsubmit: e => { e.preventDefault(); save(); } }, h('section', { class: 'sec' }, editor.node),
    h('div', { class: 'save' }, h('span', { class: 'soft' }, 'The file is written over the version that you read.'), h('button', { class: 'btn pri', type: 'submit' }, 'Save the script')), result));
  return { title: name, crumbs: [['Scripts', '#/scripts'], [name]], node };
}

async function newScriptPage() {
  const editor = scriptEditor('#!/bin/bash\nset -euo pipefail\n');
  const name = h('input', { id: 'sn', required: true, pattern: '[A-Za-z0-9][A-Za-z0-9._\\-]*', autocomplete: 'off', placeholder: '10-mount-raid.sh' });
  editor.pick.addEventListener('change', () => { if (!name.value && editor.pick.files[0]) name.value = editor.pick.files[0].name; });
  const result = h('div');
  const upload = async () => {
    try {
      const r = await putScript(name.value.trim(), editor.area.value);
      if (!r) return;
      toast(r.output);
      location.hash = '#/scripts/' + name.value.trim();
    } catch (e) {
      if (!(e instanceof ApiError)) throw e;
      result.replaceChildren(errorNote(e));
    }
  };
  const node = h('div', {}, h('div', { class: 'head' }, h('div', {}, h('h1', { tabindex: -1 }, 'Upload a script'),
    h('p', {}, 'It runs as root on the machines whose definition names it.'))),
  h('form', { onsubmit: e => { e.preventDefault(); upload(); } }, h('div', { class: 'form' },
    h('div', { class: 'field' }, h('label', { for: 'sn' }, 'Name'), name), editor.node),
  h('div', { class: 'save' }, h('span', { class: 'soft' }), h('button', { class: 'btn pri', type: 'submit' }, 'Upload the script')), result));
  return { title: 'Upload a script', crumbs: [['Scripts', '#/scripts'], ['Upload a script']], node };
}

/* ---------- Check ---------- */
async function checkPage() {
  const r = await api('GET', 'check');
  setCount('check', r.FINDINGS.length);
  const errors = r.FINDINGS.filter(f => f.LEVEL === 'ERROR').length;
  const node = h('div', {}, h('div', { class: 'head' }, h('div', {}, h('h1', { tabindex: -1 }, 'Bucket check'),
    h('p', {}, `${plural(errors, 'error')}, ${plural(r.FINDINGS.length - errors, 'warning')}. Checked ${plural(r.INSTANCES ?? 0, 'machine')} just now.`)),
  h('div', { class: 'btns' }, h('button', { class: 'btn pri', type: 'button', onclick: () => route() }, 'Check again'))),
  r.FINDINGS.length ? h('ul', { class: 'finds' }, r.FINDINGS.map(f => h('li', { class: f.LEVEL === 'ERROR' ? 'e' : 'w' }, icon(f.LEVEL === 'ERROR' ? 'error' : 'warn'),
    h('div', {}, h('h2', {}, h('span', { class: 'sr' }, f.LEVEL === 'ERROR' ? 'Error: ' : 'Warning: '), f.OBJECT), h('p', { class: 'lines' }, f.PROBLEM))))) :
    note('ok', 'check', 'No errors and no warnings.'));
  return { title: 'Check', crumbs: [['Check']], node };
}

/* ---------- routes ---------- */
const ROUTES = {
  machines: (id, p) => (id ? machinePage(id) : machinesPage(id, p)),
  definitions: name => (name ? definitionPage(name) : definitionsPage()),
  scripts: name => (name ? scriptPage(name) : scriptsPage()),
  'new-definition': newDefinitionPage,
  'new-script': newScriptPage,
  check: checkPage,
};

let generation = 0;

async function route() {
  stopWatch();
  stale = false;
  lockActions();
  const mine = ++generation;
  const [path, query] = (location.hash.replace(/^#\/?/, '') || 'machines').split('?');
  const [page, name] = path.split('/').map(decodeURIComponent);
  markNav();
  closeMenu();
  const main = $('#main');
  try {
    if (!ROUTES[page]) throw new Error(`There is no page ${path}.`);
    const p = await ROUTES[page](name, new URLSearchParams(query || ''));
    if (mine !== generation) return;
    read();
    document.title = p.title + ' - ec2-install-boot';
    setCrumbs(p.crumbs);
    main.replaceChildren(p.node);
    if (p.after) p.after();
    window.scrollTo(0, 0);
  } catch (e) {
    if (mine !== generation) return;
    setCrumbs([['Error']]);
    main.replaceChildren(h('h1', {}, 'This page did not load'), errorNote(e), h('p', {}, h('button', { class: 'btn', type: 'button', onclick: () => route() }, 'Try again')));
  }
}

function closeMenu() {
  $('#side').removeAttribute('data-open');
  $('#menu').setAttribute('aria-expanded', 'false');
}

function start() {
  const setTheme = t => {
    document.documentElement.dataset.theme = t;
    const dark = t !== 'light';
    $('#theme').replaceChildren(icon(dark ? 'sun' : 'moon'), h('span', { class: 'sr' }, dark ? 'Use the light theme' : 'Use the dark theme'));
  };
  setTheme(document.documentElement.dataset.theme);
  $('#theme').addEventListener('click', () => {
    const t = document.documentElement.dataset.theme === 'light' ? 'dark' : 'light';
    setTheme(t);
    try { localStorage.setItem('ec2-install-boot-theme', t); } catch { /* storage is off: the choice stays for this page */ }
  });
  const menu = $('#menu');
  const side = $('#side');
  menu.addEventListener('click', () => {
    side.setAttribute('data-open', '');
    menu.setAttribute('aria-expanded', 'true');
    $('.brand').focus();
  });
  side.addEventListener('click', e => {
    if (e.target.closest('a')) closeMenu();
  });
  side.addEventListener('keydown', e => {
    if (e.key === 'Escape' && side.hasAttribute('data-open')) {
      closeMenu();
      menu.focus();
    }
  });
  side.addEventListener('focusout', e => {
    if (!side.contains(e.relatedTarget)) closeMenu();
  });
  $('#skip').addEventListener('click', () => $('#main').focus());
  window.addEventListener('hashchange', route);
  api('GET', 'bucket').then(b => {
    $('#bucket-name').textContent = b.name;
    $('#bucket-region').textContent = b.region;
  }, e => toast(e.message));
  drawNav();
  route();
  loadCounts();
}

start();
