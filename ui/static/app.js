'use strict';

const $ = (s, r = document) => r.querySelector(s);
const $$ = (s, r = document) => [...r.querySelectorAll(s)];

let bucket = { name: '', region: '' };
let lastRead = Date.now();
let machinePoll = null;

const NAV = [
  { page: 'machines', href: '#/machines', label: 'Machines', icon: 'machines' },
  { page: 'definitions', href: '#/definitions', label: 'Definitions', icon: 'definitions' },
  { page: 'scripts', href: '#/scripts', label: 'Scripts', icon: 'scripts' },
  { page: 'check', href: '#/check', label: 'Check', icon: 'check' },
];

function clear(el) {
  while (el.firstChild) el.removeChild(el.firstChild);
}

function text(el, s) {
  el.textContent = s ?? '';
}

function el(tag, cls, txt) {
  const e = document.createElement(tag);
  if (cls) e.className = cls;
  if (txt != null) e.textContent = txt;
  return e;
}

function icon(name) {
  const svg = document.createElementNS('http://www.w3.org/2000/svg', 'svg');
  svg.setAttribute('class', 'i');
  svg.setAttribute('aria-hidden', 'true');
  const use = document.createElementNS('http://www.w3.org/2000/svg', 'use');
  use.setAttribute('href', '#i-' + name);
  svg.appendChild(use);
  return svg;
}

async function api(method, path, body, headers = {}) {
  const opts = { method, headers: { ...headers } };
  if (body != null) {
    opts.headers['Content-Type'] = 'application/json';
    opts.body = typeof body === 'string' ? body : JSON.stringify(body);
  }
  const r = await fetch('/api/' + path, opts);
  const j = await r.json().catch(() => ({}));
  if (!r.ok) {
    const err = new Error(j.error || r.statusText);
    err.status = r.status;
    err.output = j.output;
    err.needYes = j.need_yes;
    throw err;
  }
  return j;
}

async function apiJSON(path) {
  const r = await fetch('/api/' + path);
  const j = await r.json();
  if (!r.ok) throw Object.assign(new Error(j.error || 'failed'), j, { status: r.status });
  return j;
}

function toast(msg) {
  const box = $('#toasts');
  const t = el('div', 'toast');
  text(t, msg);
  box.appendChild(t);
  setTimeout(() => t.remove(), 6000);
}

function showErr(err) {
  const parts = [err.message];
  if (err.output) parts.push(err.output);
  toast(parts.filter(Boolean).join('\n'));
}

function setNav(page) {
  $$('.side a[data-page]').forEach((a) => {
    if (a.dataset.page === page) a.setAttribute('aria-current', 'page');
    else a.removeAttribute('aria-current');
  });
}

function setCrumbs(parts) {
  const ol = $('#crumbs');
  clear(ol);
  parts.forEach((p, i) => {
    const li = el('li');
    if (p.href) {
      const a = el('a', '', p.label);
      a.href = p.href;
      li.appendChild(a);
    } else {
      const span = el('span', '', p.label);
      li.appendChild(span);
    }
    ol.appendChild(li);
  });
}

function buildNav() {
  const nav = $('#nav');
  clear(nav);
  NAV.forEach((item) => {
    const h2 = document.createElement('h2');
    if (item === NAV[0]) text(h2, 'Operate');
    nav.appendChild(h2);
    const ul = el('ul');
    const li = el('li');
    const a = el('a', '', item.label);
    a.href = item.href;
    a.dataset.page = item.page;
    a.prepend(icon(item.icon));
    li.appendChild(a);
    ul.appendChild(li);
    nav.appendChild(ul);
  });
}

function stopMachinePoll() {
  if (machinePoll) clearInterval(machinePoll);
  machinePoll = null;
}

async function refreshBucket() {
  const j = await apiJSON('bucket');
  bucket = j;
  text($('#bucket-name'), bucket.name);
  text($('#bucket-region'), bucket.region);
  lastRead = Date.now();
  text($('#read'), 'just now');
}

function fmtProblem(p) {
  if (!p) return '';
  if (Array.isArray(p)) return p.join('; ');
  return String(p);
}

async function showMachines() {
  stopMachinePoll();
  setNav('machines');
  setCrumbs([{ label: 'Machines' }]);
  const main = $('#main');
  clear(main);
  const head = el('section', 'head');
  const h1 = el('h1', '', 'Machines');
  head.appendChild(h1);
  const sub = el('p', 'soft');
  main.appendChild(head);

  const list = await apiJSON('instances');
  const rows = Array.isArray(list) ? list : [];
  text(sub, rows.length + ' in this bucket.');
  head.appendChild(sub);

  const tools = el('div', 'tools');
  const acts = el('div', 'btns');
  const sel = new Set();
  const act = async (verb) => {
    if (!sel.size) return toast('Select at least one machine.');
    await confirmAction(verb, [...sel], verb === 'install');
    route();
  };
  [['hold', 'Hold'], ['local', 'Boot local'], ['install', 'Install'], ['reboot', 'Reboot']].forEach(([v, l]) => {
    const b = el('button', 'btn sm', l);
    b.type = 'button';
    b.onclick = () => act(v);
    acts.appendChild(b);
  });
  tools.appendChild(acts);
  main.appendChild(tools);

  const table = el('table', 'tbl');
  const thead = el('thead');
  const hr = el('tr');
  ['', 'ID', 'Name', 'EC2', 'Definition', 'Now', 'SSM', 'Problem'].forEach((h, i) => {
    const th = el('th');
    if (i === 0) th.className = 'c-sel';
    text(th, h);
    hr.appendChild(th);
  });
  thead.appendChild(hr);
  table.appendChild(thead);
  const tbody = el('tbody');
  rows.forEach((m) => {
    const tr = el('tr');
    const c = el('td', 'c-sel');
    const cb = document.createElement('input');
    cb.type = 'checkbox';
    cb.onchange = () => (cb.checked ? sel.add(m.INSTANCE_ID) : sel.delete(m.INSTANCE_ID));
    c.appendChild(cb);
    tr.appendChild(c);
    const idc = el('td');
    const a = el('a', 'mono name', m.INSTANCE_ID);
    a.href = '#/machines/' + m.INSTANCE_ID;
    idc.appendChild(a);
    tr.appendChild(idc);
    tr.appendChild(el('td', '', m.NAME || '—'));
    tr.appendChild(el('td', '', m.EC2_STATE || ''));
    tr.appendChild(el('td', '', m.DEFINITION || '—'));
    tr.appendChild(el('td', '', m.NOW || ''));
    tr.appendChild(el('td', '', m.SSM || ''));
    tr.appendChild(el('td', 'soft', fmtProblem(m.PROBLEM)));
    tbody.appendChild(tr);
  });
  if (!rows.length) {
    const tr = el('tr');
    const td = el('td', 'none full', 'No machines');
    td.colSpan = 8;
    tr.appendChild(td);
    tbody.appendChild(tr);
  }
  table.appendChild(tbody);
  main.appendChild(table);
}

async function showMachine(id) {
  setNav('machines');
  setCrumbs([{ label: 'Machines', href: '#/machines' }, { label: id }]);
  const main = $('#main');
  clear(main);

  const m = await apiJSON('instances/' + encodeURIComponent(id));
  const head = el('section', 'head');
  head.appendChild(el('h1', 'mono', id));
  const p = el('p', 'soft', m.NEXT_BOOT || '');
  head.appendChild(p);
  main.appendChild(head);

  const repSec = el('section', 'panel');
  repSec.appendChild(el('h2', '', 'Report'));
  const said = el('div', 'mono said');
  (m.REPORT || []).forEach((line) => {
    said.appendChild(el('p', '', line));
  });
  if (!(m.REPORT || []).length) text(said, '—');
  repSec.appendChild(said);
  main.appendChild(repSec);

  const valSec = el('section', 'panel');
  valSec.appendChild(el('h2', '', 'Values'));
  const table = el('table', 'tbl mx');
  const skip = new Set(['REPORT']);
  Object.keys(m).sort().forEach((k) => {
    if (skip.has(k) || k.endsWith('_FROM') || k.endsWith('_ORDER')) return;
    const tr = el('tr');
    tr.appendChild(el('th', '', k));
    const td = el('td', 'mono', m[k] == null ? '' : String(m[k]));
    tr.appendChild(td);
    const from = m[k + '_FROM'];
    if (from) tr.appendChild(el('td', 'soft file', from));
    table.appendChild(tr);
  });
  valSec.appendChild(table);
  main.appendChild(valSec);

  const btns = el('section', 'btns');
  [['install', 'Install'], ['hold', 'Hold'], ['local', 'Boot local'], ['reboot', 'Reboot'],
    ['clear-install', 'Clear install'], ['clear-hold', 'Clear hold'], ['clear-local', 'Clear local'], ['forget', 'Forget']].forEach(([v, l]) => {
    const b = el('button', 'btn', l);
    b.type = 'button';
    if (v === 'install') b.classList.add('wipe');
    b.onclick = () => confirmAction(v, [id], v === 'install').then(() => watchMachine(id));
    btns.appendChild(b);
  });
  main.appendChild(btns);

  if (m.NOW === 'stage 0 runs') watchMachine(id);
}

function watchMachine(id) {
  stopMachinePoll();
  machinePoll = setInterval(async () => {
    try {
      const m = await apiJSON('instances/' + encodeURIComponent(id));
      if (m.NOW !== 'stage 0 runs') {
        stopMachinePoll();
        showMachine(id);
      }
    } catch { /* keep polling */ }
  }, 3000);
}

async function confirmAction(verb, ids, wipeWarn) {
  const dlg = $('#dlg');
  clear(dlg);
  const form = el('form');
  form.method = 'dialog';
  const title = el('h2', '', verb);
  title.id = 'dlg-t';
  form.appendChild(title);
  const body = el('p', 'soft');
  text(body, verb + ' on ' + ids.join(', ') + '. Same rules as the CLI.');
  form.appendChild(body);
  if (wipeWarn) {
    const w = el('p', 'soft');
    text(w, 'The next boot wipes disk 1 and installs stage 1 and stage 2.');
    form.appendChild(w);
  }
  const rebootL = el('label', 'box');
  const rebootCb = document.createElement('input');
  rebootCb.type = 'checkbox';
  rebootCb.checked = verb === 'install' || verb === 'reboot';
  rebootL.append(rebootCb, document.createTextNode(' Reboot now'));
  if (verb === 'forget') rebootL.hidden = true;
  form.appendChild(rebootL);
  const yesL = el('label', 'box');
  const yesCb = document.createElement('input');
  yesCb.type = 'checkbox';
  yesL.append(yesCb, document.createTextNode(' I read the warning (yes)'));
  form.appendChild(yesL);
  const foot = el('div', 'foot');
  const cancel = el('button', 'btn', 'Cancel');
  cancel.type = 'button';
  cancel.onclick = () => dlg.close();
  const go = el('button', 'btn pri', 'Confirm');
  go.type = 'submit';
  foot.append(cancel, go);
  form.appendChild(foot);
  const pre = el('pre', 'said raw');
  pre.hidden = true;
  form.appendChild(pre);
  dlg.appendChild(form);

  const run = async (yes) => {
    try {
      const j = await api('POST', 'instances/' + verb, { ids, reboot: rebootCb.checked, yes });
      dlg.close();
      toast(j.output || 'Done');
      return true;
    } catch (err) {
      pre.hidden = false;
      text(pre, [err.message, err.output].filter(Boolean).join('\n\n'));
      if (err.needYes) yesCb.checked = false;
      else throw err;
      return false;
    }
  };

  form.onsubmit = async (e) => {
    e.preventDefault();
    await run(yesCb.checked);
  };
  dlg.showModal();
}

async function showDefinitions() {
  stopMachinePoll();
  setNav('definitions');
  setCrumbs([{ label: 'Definitions' }]);
  const main = $('#main');
  clear(main);
  main.appendChild(el('h1', '', 'Definitions'));
  const names = await apiJSON('definitions');
  const cards = el('div', 'cards');
  (names || []).forEach((name) => {
    const card = el('article', 'card');
    const h2 = el('h2');
    const a = el('a', '', name);
    a.href = '#/definitions/' + encodeURIComponent(name);
    h2.appendChild(a);
    card.appendChild(h2);
    cards.appendChild(card);
  });
  main.appendChild(cards);
  const b = el('button', 'btn pri', 'New definition');
  b.onclick = () => newDefinition();
  main.appendChild(b);
}

async function showDefinition(name) {
  setNav('definitions');
  setCrumbs([{ label: 'Definitions', href: '#/definitions' }, { label: name }]);
  const main = $('#main');
  clear(main);
  const d = await apiJSON('definitions/' + encodeURIComponent(name));
  main.appendChild(el('h1', '', name));
  const pre = el('pre', '');
  const lines = [];
  Object.keys(d).sort().forEach((k) => {
    if (k === 'INSTANCE_IDS') return;
    lines.push(k + '=' + JSON.stringify(d[k]));
  });
  text(pre, lines.join('\n'));
  main.appendChild(pre);
  if (d.INSTANCE_IDS) {
    const u = el('p', 'soft', 'Machines: ' + (d.INSTANCE_IDS || []).join(', '));
    main.appendChild(u);
  }
  const del = el('button', 'btn bad', 'Delete');
  del.onclick = async () => {
    try {
      const j = await api('DELETE', 'definitions/' + encodeURIComponent(name));
      toast(j.output || 'Deleted');
      location.hash = '#/definitions';
    } catch (e) { showErr(e); }
  };
  main.appendChild(del);
}

async function newDefinition() {
  const name = prompt('Definition name');
  if (!name) return;
  try {
    const j = await api('POST', 'definitions/' + encodeURIComponent(name), {
      keys: { STAGE1_IMAGE: '', STAGE2_IMAGE: '' },
    });
    toast(j.output || 'Created');
    location.hash = '#/definitions/' + encodeURIComponent(name);
  } catch (e) { showErr(e); }
}

async function showScripts() {
  stopMachinePoll();
  setNav('scripts');
  setCrumbs([{ label: 'Scripts' }]);
  const main = $('#main');
  clear(main);
  main.appendChild(el('h1', '', 'Scripts'));
  const names = await apiJSON('scripts');
  const ul = el('ul');
  (names || []).forEach((n) => {
    const li = el('li');
    const a = el('a', 'mono', n);
    a.href = '#/scripts/' + encodeURIComponent(n);
    li.appendChild(a);
    ul.appendChild(li);
  });
  main.appendChild(ul);
}

async function showScript(name) {
  setNav('scripts');
  setCrumbs([{ label: 'Scripts', href: '#/scripts' }, { label: name }]);
  const main = $('#main');
  clear(main);
  const j = await apiJSON('scripts/' + encodeURIComponent(name));
  main.appendChild(el('h1', 'mono', name));
  const pre = el('pre', '');
  text(pre, j.body || '');
  main.appendChild(pre);
  if ((j.used_by || []).length) {
    main.appendChild(el('p', 'soft', 'Named by: ' + j.used_by.join(', ')));
  }
}

async function showCheck() {
  stopMachinePoll();
  setNav('check');
  setCrumbs([{ label: 'Check' }]);
  const main = $('#main');
  clear(main);
  const h = el('section', 'head');
  h.appendChild(el('h1', '', 'Check'));
  const again = el('button', 'btn pri', 'Run again');
  again.onclick = () => showCheck();
  h.appendChild(again);
  main.appendChild(h);
  const data = await apiJSON('check');
  const findings = data.FINDINGS || [];
  const ul = el('ul', 'finds');
  findings.forEach((f) => {
    const li = el('li', f.LEVEL === 'ERROR' ? 'e' : 'w');
    li.appendChild(el('h2', '', f.LEVEL + ' ' + f.OBJECT));
    li.appendChild(el('p', '', f.PROBLEM));
    ul.appendChild(li);
  });
  if (!findings.length) ul.appendChild(el('li', 'n', 'No errors or warnings'));
  main.appendChild(ul);
}

function route() {
  const parts = (location.hash.slice(1) || '/machines').split('/').filter(Boolean);
  if (parts[0] === 'machines' && parts[1]) return showMachine(parts[1]).catch(showErr);
  if (parts[0] === 'definitions' && parts[1]) return showDefinition(decodeURIComponent(parts[1])).catch(showErr);
  if (parts[0] === 'scripts' && parts[1]) return showScript(decodeURIComponent(parts[1])).catch(showErr);
  if (parts[0] === 'definitions') return showDefinitions().catch(showErr);
  if (parts[0] === 'scripts') return showScripts().catch(showErr);
  if (parts[0] === 'check') return showCheck().catch(showErr);
  return showMachines().catch(showErr);
}

function themeInit() {
  const btn = $('#theme');
  const sync = () => {
    const dark = document.documentElement.dataset.theme !== 'light';
    clear(btn);
    btn.appendChild(icon(dark ? 'sun' : 'moon'));
  };
  try {
    const t = localStorage.getItem('ui-theme');
    if (t) document.documentElement.dataset.theme = t;
  } catch { /* */ }
  sync();
  btn.onclick = () => {
    const next = document.documentElement.dataset.theme === 'light' ? 'dark' : 'light';
    document.documentElement.dataset.theme = next;
    try { localStorage.setItem('ui-theme', next); } catch { /* */ }
    sync();
  };
}

$('#skip').onclick = () => $('#main').focus();
$('#menu').onclick = () => {
  const side = $('#side');
  const open = side.toggleAttribute('data-open');
  $('#menu').setAttribute('aria-expanded', open ? 'true' : 'false');
};

buildNav();
themeInit();
window.addEventListener('hashchange', route);
refreshBucket().then(route).catch((e) => {
  const main = $('#main');
  clear(main);
  main.appendChild(el('p', 'panel said is-needs', e.message || String(e)));
});