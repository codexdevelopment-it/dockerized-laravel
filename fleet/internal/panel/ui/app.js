'use strict';

// --- helpers -----------------------------------------------------------------

const $ = (id) => document.getElementById(id);

// h('td', {class: 'x', onclick: f}, child, ...): text is always set as text,
// so nothing a server reports can become markup.
function h(tag, props, ...children) {
  const el = document.createElement(tag);
  for (const [k, v] of Object.entries(props || {})) {
    if (v === undefined || v === null || v === false) continue;
    if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
    else if (k in el && typeof v !== 'string') el[k] = v;
    else el.setAttribute(k, v);
  }
  el.append(...children.flat().filter((c) => c !== null && c !== undefined && c !== false));
  return el;
}

async function call(method, path, body) {
  const res = await fetch(path, {
    method,
    headers: body ? { 'Content-Type': 'application/json' } : {},
    body: body ? JSON.stringify(body) : undefined,
  });
  const data = await res.json().catch(() => ({}));
  if (res.status === 401) {
    start();
    throw new Error('Session expired: log in again');
  }
  if (!res.ok) throw new Error(data.error || `HTTP ${res.status}`);
  return data;
}

function toast(text, bad) {
  const t = h('div', { class: bad ? 'toast bad' : 'toast' }, text);
  $('toasts').append(t);
  setTimeout(() => t.remove(), bad ? 9000 : 4000);
}

const attempt = (fn) => async (...args) => {
  try { return await fn(...args); } catch (e) { toast(e.message, true); }
};

function ago(t) {
  if (!t || t.startsWith('0001')) return 'never';
  const s = (Date.now() - new Date(t)) / 1000;
  if (Number.isNaN(s)) return t;
  if (s < 60) return 'just now';
  if (s < 3600) return `${Math.floor(s / 60)} min ago`;
  if (s < 86400) return `${Math.floor(s / 3600)} h ago`;
  return `${Math.floor(s / 86400)} d ago`;
}
const when = (t) => h('time', { datetime: t || '', title: t ? new Date(t).toLocaleString() : '' }, ago(t));
const gib = (n) => `${(n / 2 ** 30).toFixed(1)} GB`;
const short = (sha) => (sha || '').slice(0, 7);

// --- what a server needs -----------------------------------------------------

const ACTIONS = {
  deploy: { label: 'Deploy', text: 'Pull the latest commits of the branch, rebuild, migrate and restart.' },
  patch: { label: 'Patch', text: 'Pull newer builds of the images, upgrade the OS packages of the app image and restart what changed. The code is not updated.' },
  update: { label: 'Update app', text: 'Newer image versions, newer builds of the images and OS packages, all in one go. The new images are built while the app stays online, then its containers are swapped. The build can take ten minutes on a small server. The code is not updated.' },
  'laravel-update': { label: 'Update Laravel', text: 'Update Laravel and the packages it needs, without new major versions, check that the image builds and push a new branch. The running app does not change: merge the branch, then deploy.' },
  'composer-fix': { label: 'Fix Composer', text: 'Update composer.lock to get rid of the vulnerable packages, check that the image builds and push a new branch. The running app and its branch do not change: test the new branch, merge it, then deploy.' },
  restart: { label: 'Restart', text: 'Recreate every container. The app is offline for a few seconds.' },
  'set-version': { label: 'Update', text: 'Save the new version in .env, patch and restart.' },
  'host-upgrade': { label: 'Upgrade packages', text: 'Run apt upgrade on the host. If Docker is upgraded, every container on it restarts.' },
  'host-reboot-schedule': { label: 'Schedule reboot', text: 'Reboot the host at the chosen time. Every app on it is offline for a minute or two.' },
  'host-reboot-cancel': { label: 'Cancel reboot', text: 'The host is not rebooted. If an upgrade needs it, it keeps waiting for one.' },
  'host-reboot': { label: 'Reboot', text: 'Reboot the host. Every app on it is offline until it is back.' },
};
const actionName = (j) => `${(ACTIONS[j.action] || {}).label || j.action}${j.key ? ` ${j.key.replace('_VERSION', '')} ${j.value}` : ''}`;

const items = (s) => (s.snapshot.updates && s.snapshot.updates.items) || [];
// What Update app takes care of.
const inUpdate = (u) => u.apply && (u.apply.action === 'patch' || u.apply.action === 'set-version');
const updateAction = (s) => (((s.snapshot.info && s.snapshot.info.capabilities) || []).includes('update') ? 'update' : 'patch');

// "[3/9] Building image app:production" to what it means for the app.
function progress(j) {
  const m = /^\[(\d+)\/(\d+)\] (.+)$/.exec(j.step || '');
  if (!m || j.action === 'restart') return '';
  let effect = '';
  if (/^Starting containers/.test(m[3])) effect = ' Swapping the containers now.';
  else if (/^(Preparing (host|a copy)|Backing up|Pulling|Building|Looking|Updating|Pushing|Merging)/.test(m[3])) effect = ' The app stays online.';
  return ` Step ${m[1]} of ${m[2]}: ${m[3]}.${effect}`;
}

// What an action does; a project with an older dock only pushes a branch.
const actionText = (s, action) => (action === 'laravel-update' && ((s.snapshot.info && s.snapshot.info.capabilities) || []).includes('laravel-merge')
  ? 'Update Laravel and the packages it needs, without new major versions, check that the image builds and merge it into the branch of the app. The app itself is not tested. It goes online when you press Deploy, or by itself if autodeploy is on.'
  : ACTIONS[action].text);

const isComposer = (u) => u.kind === 'composer';
const isHostItem = (u) => u.kind === 'host' || u.kind === 'reboot';
const containers = (s) => (s.snapshot.stack && s.snapshot.stack.containers) || [];
const can = (s, action) => s.snapshot.online && !s.running_job && ((s.snapshot.info && s.snapshot.info.capabilities) || []).includes(action);
const hostKey = (s) => (s.snapshot.info && s.snapshot.info.host_id) || `server-${s.id}`;

function health(s) {
  if (!s.snapshot.online) return ['', s.snapshot.seen_at ? 'Offline' : s.snapshot.error ? 'Never reached' : 'Connecting'];
  const bad = containers(s).filter((c) => c.state !== 'running' || c.health === 'unhealthy');
  if (bad.length) return ['security', `${bad.map((c) => c.service).join(', ')} down`];
  const starting = containers(s).filter((c) => c.health === 'starting');
  if (starting.length) return ['patch', 'Starting'];
  return ['ok', `${containers(s).length} running`];
}

function worst(list) {
  if (list.some((u) => u.severity === 'security')) return 'security';
  if (list.some((u) => u.severity === 'patch')) return 'patch';
  return '';
}

function badges(s) {
  const list = items(s).filter((u) => !isHostItem(u) && !isComposer(u));
  const count = (f) => list.filter(f).length;
  const out = [];
  const add = (n, cls, text) => { if (n) out.push(h('span', { class: `tag ${cls}` }, text)); };
  add((s.snapshot.exposed || []).length, 'solid', 'Exposed to the internet');
  const sec = count((u) => u.severity === 'security');
  add(sec, 'security', `${sec} security`);
  const image = count((u) => u.kind === 'image');
  add(image, 'patch', `${image} outdated image${image > 1 ? 's' : ''}`);
  const other = count((u) => u.severity === 'patch' && u.kind !== 'image');
  add(other, 'patch', `${other} patch${other > 1 ? 'es' : ''}`);
  const composer = items(s).filter(isComposer).length;
  if (!out.length && s.snapshot.updates) {
    const u = s.snapshot.updates;
    if (u.checked_at.startsWith('0001')) out.push(h('span', { class: 'dim' }, 'Checking'));
    else if ((u.errors || []).length) out.push(h('span', { class: 'dim' }, 'Check incomplete'));
    else out.push(h('span', { class: 'ok' }, 'Up to date'));
  }
  add(composer, 'dim', `${composer} Composer`);
  return h('div', { class: 'tags' }, out);
}

// Version of a tool in any container of the stack.
function ver(s, name) {
  for (const c of containers(s)) if (c.versions && c.versions[name]) return c.versions[name];
  return '';
}
function dbVersion(s) {
  for (const n of ['mariadb', 'postgres']) if (ver(s, n)) return `${n === 'mariadb' ? 'MariaDB' : 'PostgreSQL'} ${ver(s, n)}`;
  return '';
}

// --- state and routing -------------------------------------------------------

let fleet = [];
let drawn = '';
let refresh = null; // redraws the current page with new data
let timer = 0;
const picked = new Set();
const opened = new Set();

async function load() {
  clearTimeout(timer);
  try {
    const data = await call('GET', '/api/fleet');
    fleet = data;
    $('stale').textContent = '';
    if (refresh) refresh();
  } catch (e) {
    $('stale').textContent = `Not updating: ${e.message}`;
  }
  clearTimeout(timer);
  if (!$('top').hidden) timer = setTimeout(load, document.hidden ? 30000 : 5000);
}

// Redraw a region only when its data changed: keeps focus and text selection.
function region(draw, deps) {
  const el = h('div');
  let last;
  const update = () => {
    const now = JSON.stringify(deps()) + [...opened].join() + Math.floor(Date.now() / 60000);
    if (now === last) return;
    last = now;
    el.replaceChildren(...[draw()].flat().filter(Boolean));
  };
  update();
  return [el, update];
}

function route() {
  terminal.close();
  if ($('top').hidden) return;
  const [, page, id] = location.hash.split('/');
  for (const a of document.querySelectorAll('nav a')) {
    const own = ['activity', 'agents'].includes(page) ? `#/${page}` : '#/';
    if (a.hash === own) a.setAttribute('aria-current', 'page');
    else a.removeAttribute('aria-current');
  }
  refresh = null;
  if (page === 'app') appPage(Number(id));
  else if (page === 'host') hostPage(decodeURIComponent(id));
  else if (page === 'activity') activityPage();
  else if (page === 'agents') agentsPage();
  else fleetPage();
}

// --- dialogs and actions -----------------------------------------------------

function ask({ title, text, confirm, danger, fields = [], extra = [] }) {
  return new Promise((resolve) => {
    const d = $('dialog');
    let answer = null;
    const ok = h('button', { type: 'submit', class: danger ? 'danger' : 'main' }, confirm);
    const form = h('form', {
      onsubmit: (e) => { e.preventDefault(); answer = Object.fromEntries(new FormData(form)); d.close(); },
    }, h('h2', {}, title), text && h('p', {}, text), extra,
    fields.map((f) => h('label', {}, f.label, h('input', { name: f.name, type: f.type || 'text', required: !f.optional, autocomplete: 'off', pattern: f.pattern, placeholder: f.placeholder, value: f.value }))),
    h('div', { class: 'actions' }, h('button', { type: 'button', onclick: () => d.close() }, 'Cancel'), ok));
    // Answers once closed: the caller may open another dialog right away.
    d.onclose = () => resolve(answer);
    d.replaceChildren(form);
    d.showModal();
  });
}

// The next time the clock here shows hh:mm, whatever the server's time zone.
function nextTime(hhmm) {
  const [hours, minutes] = hhmm.split(':').map(Number);
  const t = new Date();
  t.setHours(hours, minutes, 0, 0);
  if (t - Date.now() < 2 * 60000) t.setDate(t.getDate() + 1);
  return t.toISOString();
}
const rebootTime = () => localStorage.getItem('reboot-time') || '03:00';
const dateTime = (t) => new Date(t).toLocaleString(undefined, { weekday: 'short', day: 'numeric', month: 'short', hour: '2-digit', minute: '2-digit' });

const escapeRe = (s) => s.replace(/[.*+?^${}()|[\]\\\/]/g, '\\$&');

const run = attempt(async (s, req) => {
  const a = ACTIONS[req.action];
  const info = s.snapshot.info;
  const host = req.action.startsWith('host-');
  const on = host ? info.hostname : s.name;
  const fields = [];
  if (req.action === 'host-reboot') fields.push({ name: 'confirm', label: `Type ${info.hostname} to confirm`, pattern: escapeRe(info.hostname) });
  if (req.action === 'host-reboot-schedule') fields.push({ name: 'time', type: 'time', label: 'Reboot at (your time)', value: rebootTime() });
  if (req.action === 'host-upgrade' && can(s, 'host-reboot-schedule')) fields.push({ name: 'time', type: 'time', optional: true, label: 'If a reboot is needed, do it at (your time). Leave empty to not reboot', value: rebootTime() });
  const pending = req.action === 'update' ? items(s).filter(inUpdate) : [];
  const extra = pending.length ? [h('ul', {}, pending.map((u) => h('li', {}, [u.service, u.title, u.current && `(now ${u.current})`].filter(Boolean).join(' '))))] : [];
  const answer = await ask({
    title: `${actionName(req)} on ${on}`,
    text: actionText(s, req.action),
    confirm: actionName(req),
    danger: req.action === 'host-reboot',
    fields,
    extra,
  });
  if (!answer) return;
  if (answer.time) {
    localStorage.setItem('reboot-time', answer.time);
    answer.at = nextTime(answer.time);
  }
  delete answer.time;
  const job = await call('POST', `/api/servers/${s.id}/jobs`, { ...req, ...answer });
  toast(`${actionName(req)} started on ${on}`);
  await load();
  if (location.hash.startsWith(`#/app/${s.id}`) || location.hash.startsWith('#/host/')) terminal.job(s, job);
});

const patchPicked = attempt(async () => {
  const list = fleet.filter((s) => picked.has(s.id) && can(s, 'patch'));
  const names = h('p', {}, list.map((s) => s.name).join(', '));
  if (!list.length || !(await ask({ title: `Update ${list.length} app${list.length > 1 ? 's' : ''}`, text: ACTIONS.update.text, extra: [names], confirm: 'Update' }))) return;
  const results = await Promise.allSettled(list.map((s) => call('POST', `/api/servers/${s.id}/jobs`, { action: updateAction(s) })));
  results.forEach((r, i) => { if (r.status === 'rejected') toast(`${list[i].name}: ${r.reason.message}`, true); });
  const ok = results.filter((r) => r.status === 'fulfilled').length;
  if (ok) toast(`Update started on ${ok} app${ok > 1 ? 's' : ''}`);
  picked.clear();
  drawn = '';
  load();
});

const addServer = attempt(async () => {
  const v = await ask({
    title: 'Add server', confirm: 'Add server',
    extra: [h('p', {}, 'On the server, in the app’s folder, run ', h('code', {}, './dock watchdog info'), ' and paste what it prints. Adding a known address again replaces its key.')],
    fields: [{ name: 'dsn', label: 'Connection string', type: 'password', placeholder: 'dockwatch://100.x.y.z:9700#…' }, { name: 'name', label: 'Name (default: the project’s)', optional: true }],
  });
  if (!v) return;
  const s = await call('POST', '/api/servers', v);
  toast(`${s.name} added`);
  setTimeout(load, 1500);
  load();
});

// Looks for updates on the watchdog, which answers before it is done.
const recheck = attempt(async (list) => {
  const results = await Promise.allSettled(list.map((s) => call('POST', `/api/servers/${s.id}/refresh`)));
  results.forEach((r, i) => { if (r.status === 'rejected') toast(`${list[i].name}: ${r.reason.message}`, true); });
  if (results.some((r) => r.status === 'fulfilled')) toast('Checking for updates: results arrive within a minute or two');
  load();
});

// --- console: live job and container logs ------------------------------------

const terminal = {
  el: null, es: null, retry: 0,
  mount(parent) {
    this.title = h('strong');
    this.state = h('span', { class: 'dim', role: 'status' });
    this.pre = h('pre', { tabindex: '0', 'aria-label': 'Log output' });
    this.el = h('section', { class: 'console', hidden: true }, h('header', {}, this.title, this.state,
      h('button', { type: 'button', class: 'quiet', onclick: () => this.close() }, 'Close')), this.pre);
    parent.append(this.el);
  },
  close() {
    clearTimeout(this.retry);
    if (this.es) this.es.close();
    this.es = null;
    if (this.el) this.el.hidden = true;
  },
  open(title) {
    this.close();
    this.title.textContent = title;
    this.state.textContent = 'Connecting';
    this.pre.replaceChildren();
    this.el.hidden = false;
    this.el.scrollIntoView({ block: 'nearest' });
  },
  // links: only in job logs, where dock prints them. In container logs an
  // address can come from anyone.
  write(text, links) {
    const p = this.pre;
    const bottom = p.scrollHeight - p.scrollTop - p.clientHeight < 40;
    // No colors; of a progress bar redrawn with \r, only the final state.
    const clean = text.replace(/\x1b\[[0-9;?]*[A-Za-z]/g, '').replace(/[^\n]*\r(?!\n)/g, '');
    p.append(...(links ? clean.split(/(https:\/\/[^\s"'<>]+)/).map((t, i) => (i % 2 ? h('a', { href: t, target: '_blank', rel: 'noreferrer' }, t) : t)) : [clean]));
    while (p.childNodes.length > 5000) p.firstChild.remove();
    if (bottom) p.scrollTop = p.scrollHeight;
  },
  // Reconnects by hand, resuming at the offset: a deploy can replace the
  // watchdog that is streaming its log.
  follow(url, onEnd, links) {
    let offset = 0;
    const connect = () => {
      const es = new EventSource(url(offset));
      this.es = es;
      es.onopen = () => { this.state.textContent = 'Live'; };
      es.addEventListener('log', (e) => {
        const d = JSON.parse(e.data);
        if (d.offset) offset = d.offset;
        this.write(d.text, links);
      });
      es.addEventListener('end', (e) => { es.close(); onEnd(JSON.parse(e.data)); });
      es.onerror = () => {
        es.close();
        if (this.es !== es) return;
        this.state.textContent = 'Connection lost, retrying';
        this.retry = setTimeout(connect, 3000);
      };
    };
    connect();
  },
  job(s, job) {
    this.open(`${actionName(job)}, ${s.name}`);
    this.follow((offset) => `/api/servers/${s.id}/jobs/${job.id}/stream?offset=${offset}`, (j) => {
      this.state.replaceChildren(jobStatus(j));
      load();
    }, true);
  },
  logs(s, service) {
    this.open(`${service} logs, ${s.name}`);
    let first = true;
    this.follow(() => {
      const url = `/api/servers/${s.id}/logs/${service}?follow=1&tail=${first ? 200 : 20}`;
      if (!first) this.write('--- reconnected ---\n');
      first = false;
      return url;
    }, () => { this.state.textContent = 'Container stopped'; });
  },
};

function jobStatus(j) {
  const map = { running: ['patch', 'Running'], ok: ['ok', 'Done'], failed: ['security', `Failed${j.exit_code !== undefined ? ` (exit ${j.exit_code})` : ''}`], lost: ['security', 'Interrupted'] };
  const [cls, text] = map[j.status] || ['', j.status];
  return h('span', { class: `dot ${cls}` }, text);
}

// --- pages -------------------------------------------------------------------

function groupByHost() {
  const groups = new Map();
  for (const s of fleet) {
    if (!groups.has(hostKey(s))) groups.set(hostKey(s), []);
    groups.get(hostKey(s)).push(s);
  }
  return [...groups.entries()].sort((a, b) => hostName(a[1]).localeCompare(hostName(b[1])));
}
// The freshest snapshot speaks for the host.
const best = (list) => list.find((s) => s.snapshot.online) || list[0];
const hostName = (list) => (best(list).snapshot.info || {}).hostname || best(list).url;

function fleetPage() {
  const main = $('main');
  const draw = () => {
    const state = JSON.stringify(fleet) + [...picked].join() + Math.floor(Date.now() / 60000);
    if (state === drawn) return;
    drawn = state;
    if (!fleet.length) {
      main.replaceChildren(h('h1', {}, 'No servers yet'),
        h('p', {}, 'Every production app deployed with dock runs a watchdog when its server is on Tailscale. Run ', h('code', {}, './dock watchdog info'), ' there and add what it prints.'),
        h('button', { type: 'button', class: 'main', onclick: addServer }, 'Add server'));
      return;
    }
    const need = fleet.filter((s) => worst(items(s).filter((u) => !isComposer(u))) === 'security').length;
    const n = fleet.filter((s) => picked.has(s.id) && can(s, 'patch')).length;
    main.replaceChildren(
      h('div', { class: 'bar' },
        h('h1', {}, need ? `${need} of ${fleet.length} apps need security updates` : `${fleet.length} app${fleet.length > 1 ? 's' : ''}, no security updates pending`),
        h('button', { type: 'button', class: 'push', onclick: () => recheck(fleet) }, 'Check for updates'),
        h('button', { type: 'button', class: 'main', disabled: !n, onclick: patchPicked }, n ? `Update ${n} selected` : 'Update selected')),
      ...groupByHost().map(([key, list]) => dropletSection(key, list)));
  };
  drawn = '';
  draw();
  refresh = draw;
}

function dropletSection(key, list) {
  const host = best(list).snapshot.host;
  const hostItems = items(best(list)).filter(isHostItem);
  return h('section', { class: 'droplet' },
    h('header', {},
      h('a', { href: `#/host/${encodeURIComponent(key)}` }, hostName(list)),
      host && h('span', { class: 'dim' }, host.os),
      host && h('span', { class: host.disk_free / host.disk_total < 0.1 ? 'security' : 'dim' }, `${gib(host.disk_free)} disk free`),
      hostItems.map((u) => h('span', { class: u.severity }, u.kind === 'reboot' && host && host.reboot_at ? `reboot ${dateTime(host.reboot_at)}` : u.title.replace('Host: ', '')))),
    h('div', { class: 'scroll' }, h('table', {},
      h('thead', {}, h('tr', {}, ['', 'App', 'State', 'Server', 'PHP', 'FrankenPHP', 'Laravel', 'Database', 'Updates', 'Last deploy'].map((t, i) => h('th', { scope: 'col', class: i ? null : 'pick' }, t || h('span', { 'aria-hidden': 'true' }))))),
      h('tbody', {}, list.map((s) => {
        const info = s.snapshot.info || {};
        const [cls, text] = health(s);
        const d = info.last_deploy;
        return h('tr', { class: `${s.snapshot.online ? '' : 'off'} ${worst(items(s).filter((u) => !isHostItem(u) && !isComposer(u)))}` },
          h('td', { class: 'pick' }, h('input', {
            type: 'checkbox', 'aria-label': `Select ${s.name}`, checked: picked.has(s.id), disabled: !can(s, 'patch'),
            onchange: (e) => { if (e.target.checked) picked.add(s.id); else picked.delete(s.id); refresh(); },
          })),
          h('td', {}, h('a', { href: `#/app/${s.id}` }, s.name), info.env && info.env !== 'production' && h('span', { class: 'dim' }, ` ${info.env}`)),
          h('td', {}, s.running_job ? h('span', { class: 'dot patch' }, `${actionName(s.running_job)} running`) : h('span', { class: `dot ${cls}`, title: s.snapshot.error }, text)),
          h('td', {}, info.server), h('td', {}, ver(s, 'php')), h('td', {}, ver(s, 'frankenphp')), h('td', {}, ver(s, 'laravel')),
          h('td', {}, dbVersion(s)), h('td', {}, badges(s)),
          h('td', {}, d ? [d.status !== 'ok' && h('span', { class: 'security' }, 'failed '), short(d.commit), ' ', when(d.at)] : h('span', { class: 'dim' }, 'none recorded')));
      })))));
}

function updatesTable(s, list, together) {
  if (!list.length) return h('p', { class: 'dim' }, 'Nothing to update.');
  return h('div', { class: 'scroll' }, h('table', {},
    h('thead', {}, h('tr', {}, ['Update', 'Where', 'From', 'To', ''].map((t) => h('th', { scope: 'col' }, t)))),
    h('tbody', {}, list.map((u) => {
      const key = `${s.id} ${u.service} ${u.kind} ${u.title}`;
      return h('tr', { class: u.severity === 'info' ? '' : u.severity },
        h('td', { class: 'wrap' }, u.packages ? h('details', {
          open: opened.has(key), ontoggle: (e) => { if (e.target.open) opened.add(key); else opened.delete(key); },
        }, h('summary', {}, u.title), h('ul', { class: 'packages' }, u.packages.map((p) => h('li', { class: p.security ? 'security' : null }, `${p.name} ${p.available}`)))) : u.title,
        u.detail && h('div', { class: 'dim' }, u.detail)),
        h('td', {}, u.service || (isHostItem(u) ? 'host' : '')), h('td', {}, u.current), h('td', {}, u.available),
        h('td', { class: 'num' }, together && inUpdate(u) ? h('span', { class: 'dim' }, 'In Update app') : u.apply && h('button', { type: 'button', disabled: !can(s, u.apply.action), onclick: () => run(s, u.apply) }, ACTIONS[u.apply.action].label)));
    }))));
}

function offlineNotice(s) {
  return !s.snapshot.online && s.snapshot.error && h('p', { class: 'alert' }, `Offline${s.snapshot.error ? `: ${s.snapshot.error}` : ''}. Showing the state of `, when(s.snapshot.seen_at), '.');
}

function jobsTable(s, jobs) {
  if (!jobs.length) return h('p', { class: 'dim' }, 'No jobs started from the panel yet.');
  return h('div', { class: 'scroll' }, h('table', {}, h('tbody', {}, jobs.map((j) => h('tr', {},
    h('td', {}, actionName(j)), h('td', {}, jobStatus(j)), h('td', {}, when(j.started_at)),
    h('td', {}, j.finished_at ? `${Math.max(1, Math.round((new Date(j.finished_at) - new Date(j.started_at)) / 1000))} s` : ''),
    h('td', { class: 'num' }, h('button', { type: 'button', onclick: () => terminal.job(s, j) }, 'Log')))))));
}

// Shared by the app and host pages: regions, job list and console.
function detailPage(find, top) {
  const main = $('main');
  const s = find();
  if (!s) {
    main.replaceChildren(h('p', {}, fleet.length ? 'This server is not in the panel anymore. ' : 'Loading '), h('a', { href: '#/' }, 'All servers'));
    refresh = () => { if (find()) route(); };
    return;
  }
  let jobs = [];
  const [topEl, drawTop] = region(() => top(find()), () => { const x = find(); return [x, hostKey(x) && fleet.filter((o) => hostKey(o) === hostKey(x)).map((o) => [o.name, o.snapshot.online])]; });
  const [jobsEl, drawJobs] = region(() => [h('h2', {}, 'Jobs'), jobsTable(find(), jobs)], () => jobs);
  main.replaceChildren(topEl, jobsEl);
  terminal.mount(main);
  const loadJobs = async () => {
    try { jobs = await call('GET', `/api/servers/${s.id}/jobs`); drawJobs(); } catch { /* shown by load() */ }
  };
  loadJobs();
  refresh = () => {
    if (!find()) { location.hash = '#/'; return; }
    drawTop();
    loadJobs();
  };
}

function appPage(id) {
  detailPage(() => fleet.find((s) => s.id === id), (s) => {
    const info = s.snapshot.info || {};
    const up = s.snapshot.updates;
    const list = items(s).filter((u) => u.apply && !isComposer(u));
    const later = items(s).filter((u) => !u.apply && !isComposer(u));
    const laterKey = `${s.id} later`;
    const main = updateAction(s);
    const composer = items(s).filter(isComposer);
    const composerKey = `${s.id} composer`;
    const git = info.git || {};
    return [
      h('div', { class: 'bar' }, h('h1', {}, s.name),
        h('span', { class: 'dim' }, [info.env, info.server].filter(Boolean).join(', ')),
        info.hostname && h('a', { href: `#/host/${encodeURIComponent(hostKey(s))}` }, info.hostname),
        h('button', { type: 'button', class: 'push', disabled: !can(s, 'restart'), onclick: () => run(s, { action: 'restart' }) }, 'Restart'),
        h('button', { type: 'button', disabled: !can(s, 'deploy'), onclick: () => run(s, { action: 'deploy' }) }, 'Deploy'),
        h('button', { type: 'button', class: 'main', disabled: !can(s, main), onclick: () => run(s, { action: main }) }, ACTIONS[main].label)),
      offlineNotice(s),
      s.running_job && h('p', { class: 'alert notice', role: 'status' }, `${actionName(s.running_job)} started `, when(s.running_job.started_at), `.${progress(s.running_job)} Other actions wait until it ends. `, h('button', { type: 'button', onclick: () => terminal.job(s, s.running_job) }, 'Follow log')),
      (s.snapshot.exposed || []).length > 0 && h('p', { class: 'alert security' }, `The watchdog answers on ${s.snapshot.exposed.join(', ')}: anyone on the internet can try its key. Check the firewall, then run ./dock watchdog rotate-key on the server.`),
      s.snapshot.online && !(info.capabilities || []).length && h('p', { class: 'alert' }, 'This host has no systemd: the panel can read its state but not run anything.'),
      h('dl', { class: 'facts' },
        fact('Commit', git.head && `${short(git.head)} on ${git.branch || 'detached HEAD'}`),
        fact('Last deploy', info.last_deploy ? [`${info.last_deploy.status} ${short(info.last_deploy.commit)} `, when(info.last_deploy.at)] : 'none recorded'),
        fact('dock', info.dock_version), fact('Watchdog', info.watchdog_version && `${info.watchdog_version} at ${s.url.replace('http://', '')}`)),
      h('div', { class: 'bar' }, h('h2', {}, 'Updates'),
        up && h('span', { class: 'dim' }, up.refreshing ? 'Checking now' : ['Checked ', when(up.checked_at)]),
        h('button', { type: 'button', disabled: !s.snapshot.online || (up && up.refreshing), onclick: () => recheck([s]) }, 'Check for updates')),
      updatesTable(s, list, main === 'update'),
      later.length > 0 && h('details', {
        class: 'composer', open: opened.has(laterKey), ontoggle: (e) => { if (e.target.open) opened.add(laterKey); else opened.delete(laterKey); },
      }, h('summary', {}, h('h2', {}, 'Nothing to do from here'), h('span', { class: 'dim' }, `${later.length} note${later.length > 1 ? 's' : ''}: new release lines, packages waiting for a new image`)),
      updatesTable(s, later)),
      up && (up.errors || []).length > 0 && h('details', {}, h('summary', { class: 'patch' }, `${up.errors.length} check(s) failed`), h('ul', {}, up.errors.map((e) => h('li', {}, e)))),
      composer.length > 0 && h('details', {
        class: 'composer', open: opened.has(composerKey), ontoggle: (e) => { if (e.target.open) opened.add(composerKey); else opened.delete(composerKey); },
      }, h('summary', {}, h('h2', {}, 'Composer audit'), h('span', { class: 'dim' }, `${composer.length} package${composer.length > 1 ? 's' : ''} with known vulnerabilities`)),
      h('p', { class: 'dim' }, 'Fixing these can bring new major versions: test the app before you deploy them. ',
        h('button', { type: 'button', disabled: !can(s, 'composer-fix'), title: s.snapshot.online && !(info.capabilities || []).includes('composer-fix') ? 'Needs dock 3.2.0 in the project: ./dock update' : null, onclick: () => run(s, { action: 'composer-fix' }) }, 'Fix Composer')),
      updatesTable(s, composer)),
      h('h2', {}, 'Containers'),
      h('div', { class: 'scroll' }, h('table', {},
        h('thead', {}, h('tr', {}, ['Service', 'State', 'Image', 'Built', 'Versions', ''].map((t) => h('th', { scope: 'col' }, t)))),
        h('tbody', {}, containers(s).map((c) => h('tr', {},
          h('td', {}, c.service),
          h('td', {}, h('span', { class: `dot ${c.state !== 'running' || c.health === 'unhealthy' ? 'security' : c.health === 'starting' ? 'patch' : 'ok'}` }, c.health || c.state)),
          h('td', {}, h('span', { title: c.digest }, c.image), c.base_image && h('div', { class: 'dim' }, `from ${c.base_image}`)),
          h('td', {}, when(c.image_created)),
          h('td', { class: 'wrap' }, Object.entries(c.versions || {}).map(([k, v]) => (k === 'os' ? v : `${k} ${v}`)).join(', ')),
          h('td', { class: 'num' }, h('button', { type: 'button', disabled: !s.snapshot.online, onclick: () => terminal.logs(s, c.service) }, 'Logs'))))))),
      h('p', {}, h('button', { type: 'button', class: 'quiet', onclick: () => removeServer(s) }, 'Remove from the panel')),
    ];
  });
}

const fact = (name, value) => value && h('div', {}, h('dt', {}, name), h('dd', {}, value));

const removeServer = attempt(async (s) => {
  if (!(await ask({ title: `Remove ${s.name}`, text: 'The panel forgets its key and job history. Nothing changes on the server.', confirm: 'Remove', danger: true }))) return;
  await call('DELETE', `/api/servers/${s.id}`);
  toast(`${s.name} removed`);
  location.hash = '#/';
  load();
});

function hostPage(key) {
  const apps = () => fleet.filter((s) => hostKey(s) === key);
  detailPage(() => { const l = apps(); return l.length ? best(l) : undefined; }, (s) => {
    const o = s.snapshot.host;
    const kernel = o && o.kernel_installed && o.kernel_installed !== o.kernel_running ? `${o.kernel_running}, ${o.kernel_installed} after a reboot` : o && o.kernel_running;
    return [
      h('div', { class: 'bar' }, h('h1', {}, hostName([s])),
        h('button', { type: 'button', class: 'push', disabled: !can(s, 'host-reboot'), onclick: () => run(s, { action: 'host-reboot' }) }, 'Reboot'),
        h('button', { type: 'button', disabled: !can(s, 'host-reboot-schedule'), onclick: () => run(s, { action: 'host-reboot-schedule' }) }, 'Schedule reboot'),
        h('button', { type: 'button', class: 'main', disabled: !can(s, 'host-upgrade'), onclick: () => run(s, { action: 'host-upgrade' }) }, 'Upgrade packages')),
      offlineNotice(s),
      o && o.reboot_at && h('p', { class: 'alert notice' }, `Reboot scheduled for ${dateTime(o.reboot_at)}. `, h('button', { type: 'button', disabled: !can(s, 'host-reboot-cancel'), onclick: () => run(s, { action: 'host-reboot-cancel' }) }, 'Cancel reboot')),
      o && h('dl', { class: 'facts' },
        fact('Apps', apps().flatMap((a, i) => [i ? ', ' : '', h('a', { href: `#/app/${a.id}` }, a.name)])),
        fact('System', o.os), fact('Kernel', kernel), fact('Docker', o.docker), fact('Tailscale', o.tailscale),
        fact('Disk', `${gib(o.disk_free)} free of ${gib(o.disk_total)}`), fact('Memory', o.mem_total && `${gib(o.mem_available)} free of ${gib(o.mem_total)}`),
        fact('Up', `${Math.floor(o.uptime_seconds / 86400)} days, load ${o.load1}`),
        fact('Automatic upgrades', o.unattended_upgrades ? 'On' : 'Off (apt install unattended-upgrades)'),
        fact('Package lists', when(o.packages_checked_at)), fact('Public addresses', o.public_ips.join(', ') || 'none on its interfaces')),
      h('h2', {}, 'Updates'), updatesTable(s, items(s).filter(isHostItem)),
    ];
  });
}

const activityPage = attempt(async () => {
  const main = $('main');
  main.replaceChildren(h('h1', {}, 'Activity'));
  const log = await call('GET', '/api/audit');
  main.append(log.length ? h('div', { class: 'scroll' }, h('table', {},
    h('thead', {}, h('tr', {}, ['When', 'Action', 'Server', 'Detail', 'From'].map((t) => h('th', { scope: 'col' }, t)))),
    h('tbody', {}, log.map((e) => h('tr', {}, h('td', {}, new Date(e.at).toLocaleString()), h('td', {}, e.action), h('td', {}, e.server), h('td', { class: 'wrap' }, e.detail), h('td', {}, e.source)))))) : h('p', {}, 'Nothing yet.'));
});

// --- agents (MCP) ------------------------------------------------------------

const agentsPage = attempt(async () => {
  const main = $('main');
  const list = await call('GET', '/api/tokens');
  if (location.hash !== '#/agents') return;
  const button = (actions, text) => h('button', { type: 'button', class: actions ? 'main' : 'push', onclick: () => addAgent(actions) }, text);
  main.replaceChildren(
    h('div', { class: 'bar' }, h('h1', {}, 'Agents'), button(false, 'New read-only token'), button(true, 'New token with actions')),
    h('p', {}, 'AI agents connect over MCP at ', h('code', {}, `${location.origin}/mcp`), ' with a token. Read-only tokens see apps, updates and job logs. Tokens with actions can also deploy, patch, restart, change image versions and upgrade host packages. Reboots stay here.'),
    list.length ? h('div', { class: 'scroll' }, h('table', {},
      h('thead', {}, h('tr', {}, ['Name', 'Access', 'Created', 'Last used', ''].map((t) => h('th', { scope: 'col' }, t)))),
      h('tbody', {}, list.map((t) => h('tr', {}, h('td', {}, t.name), h('td', {}, t.actions ? 'Can run actions' : 'Read only'),
        h('td', {}, when(t.created)), h('td', {}, when(t.used_at)),
        h('td', { class: 'num' }, h('button', { type: 'button', onclick: () => revokeAgent(t) }, 'Revoke'))))))) : h('p', {}, 'No tokens yet.'));
});

const addAgent = attempt(async (actions) => {
  const v = await ask({
    title: actions ? 'New token with actions' : 'New read-only token', confirm: 'Create token',
    text: actions ? 'The agent will be able to change every server in this panel. Let it ask you before each action.' : 'The agent will be able to read the state of every server in this panel.',
    fields: [{ name: 'name', label: 'Name', placeholder: 'Claude Code' }],
  });
  if (!v) return;
  const { token } = await call('POST', '/api/tokens', { name: v.name, actions });
  agentsPage();
  const d = $('dialog');
  d.onclose = () => d.replaceChildren();
  d.replaceChildren(h('form', { method: 'dialog' }, h('h2', {}, 'Token created'),
    h('p', {}, 'It is shown only now. For Claude Code:'),
    h('pre', { class: 'copy' }, `claude mcp add --transport http dock-fleet ${location.origin}/mcp --header "Authorization: Bearer ${token}"`),
    h('p', {}, 'Other clients: address ', h('code', {}, `${location.origin}/mcp`), ', transport Streamable HTTP, header ', h('code', {}, 'Authorization: Bearer <token>'), '.'),
    h('div', { class: 'actions' }, h('button', { class: 'main' }, 'Close'))));
  d.showModal();
});

const revokeAgent = attempt(async (t) => {
  if (!(await ask({ title: `Revoke ${t.name}`, text: 'Agents using this token lose access now.', confirm: 'Revoke', danger: true }))) return;
  await call('DELETE', `/api/tokens/${t.id}`);
  toast(`${t.name} revoked`);
  agentsPage();
});

// --- login -------------------------------------------------------------------

function loginPage(setup) {
  const error = h('p', { class: 'security', role: 'alert' });
  const form = h('form', {
    class: 'login',
    onsubmit: async (e) => {
      e.preventDefault();
      error.textContent = '';
      try {
        const v = Object.fromEntries(new FormData(form));
        const res = await fetch(setup ? '/api/setup' : '/api/login', { method: 'POST', headers: { 'Content-Type': 'application/json' }, body: JSON.stringify(v) });
        if (!res.ok) throw new Error((await res.json()).error);
        start();
      } catch (err) { error.textContent = err.message; }
    },
  }, h('h1', {}, setup ? 'Set the panel password' : 'Fleet'),
  setup && h('p', {}, 'The setup code is in the panel’s logs: ', h('code', {}, 'docker compose logs panel')),
  setup && h('label', {}, 'Setup code', h('input', { name: 'token', required: true, autocomplete: 'off' })),
  h('label', {}, 'Password', h('input', { name: 'password', type: 'password', required: true, minlength: setup ? '12' : null, autocomplete: setup ? 'new-password' : 'current-password' })),
  error, h('button', { class: 'main' }, setup ? 'Save password' : 'Log in'));
  $('main').replaceChildren(form);
  form.querySelector('input').focus();
}

async function start() {
  clearTimeout(timer);
  terminal.close();
  refresh = null;
  try {
    const s = await (await fetch('/api/session')).json();
    $('top').hidden = !s.authenticated;
    if (!s.authenticated) return loginPage(s.setup);
    await load();
    route();
  } catch {
    $('main').replaceChildren(h('p', {}, 'The panel does not answer. Reload the page.'));
  }
}

$('add').addEventListener('click', addServer);
$('logout').addEventListener('click', attempt(async () => { await call('POST', '/api/logout'); fleet = []; picked.clear(); start(); }));
window.addEventListener('hashchange', () => { route(); $('main').focus(); window.scrollTo(0, 0); });
document.addEventListener('visibilitychange', () => { if (!document.hidden && !$('top').hidden) load(); });
start();
