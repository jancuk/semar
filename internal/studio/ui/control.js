'use strict';

// The control center: Setup & Doctor, Record (mobile, API proxy, web), Run & Smoke, and Reports. Like
// app.js it draws only what the server sends and puts every text in with textContent. It keeps no secret:
// a secret is typed into a field, sent once, and the field is emptied; the server never sends it back.
//
// It is listed before the other scripts in index.html only so that it reads the token from the address
// before app.js removes it. A studio with no control center never serves this file.
(function () {
  const m = /(?:^|[#&])token=([0-9a-f]+)/.exec(location.hash);
  const token = m ? m[1] : null;
  const t = /(?:^|[#&])tab=([a-z]+)/.exec(location.hash);
  const hashTab = t ? t[1] : null;
  if (!token) return;

  const TABS = [['setup', 'Setup & Doctor'], ['record', 'Record'], ['run', 'Run & Smoke'], ['reports', 'Reports']];
  const panels = {};
  const tabBtns = {};
  let current = '';
  let recordSub = 'mobile';
  let pollers = [];

  function h(tag, attrs, ...kids) {
    const el = document.createElement(tag);
    for (const [k, v] of Object.entries(attrs || {})) {
      if (v == null || v === false) continue;
      if (k === 'text') el.textContent = v;
      else if (k === 'class') el.className = v;
      else if (k.startsWith('on')) el.addEventListener(k.slice(2), v);
      else if (k in el && k !== 'list') el[k] = v;
      else el.setAttribute(k, v === true ? '' : v);
    }
    for (const kid of kids) if (kid != null) el.append(kid);
    return el;
  }

  function clear(el) { while (el.firstChild) el.removeChild(el.firstChild); }

  async function api(method, path, body) {
    const opts = { method, headers: { 'X-Semar-Token': token } };
    if (method !== 'GET') {
      opts.headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(body === undefined ? {} : body);
    }
    let res;
    try {
      res = await fetch(path, opts);
    } catch (e) {
      return { ok: false, status: 0, data: { error: 'The studio did not answer.' } };
    }
    let data = {};
    try { data = await res.json(); } catch (e) { data = { error: 'The answer was not understood.' }; }
    return { ok: res.ok, status: res.status, data };
  }

  // note puts the outcome of a call in a line: the error of the server in plain words, or the done text.
  function note(el, r, done) {
    el.textContent = r.ok ? (done || 'Done.') : ((r.data && r.data.error) || 'It failed.');
    el.className = 'ctl-note ' + (r.ok ? 'ok' : 'bad');
  }

  function csv(v) { return v.split(',').map((x) => x.trim()).filter(Boolean); }

  function input(label, name, attrs) {
    const el = h('input', Object.assign({ type: 'text', name, autocomplete: 'off', spellcheck: false }, attrs || {}));
    return { el, row: h('label', { class: 'field' }, label, el) };
  }

  function card(title, ...kids) {
    return h('section', { class: 'ctl-card' }, h('h2', { text: title }), ...kids);
  }

  function badge(state) {
    const cls = state === 'ok' || state === 'fixed' ? 'strong' : state === 'missing' ? 'weak' : 'medium';
    return h('span', { class: 'badge ' + cls, text: state });
  }

  function table(head, rows) {
    const tbody = h('tbody');
    for (const r of rows) tbody.append(h('tr', null, ...r.map((c) => h('td', null, c instanceof Node ? c : document.createTextNode(String(c))))));
    return h('table', { class: 'ctl-table' }, h('thead', null, h('tr', null, ...head.map((x) => h('th', { text: x })))), tbody);
  }

  function stopPollers() { for (const p of pollers) clearInterval(p); pollers = []; }

  // --- Setup & Doctor ---

  function buildSetup() {
    const p = panels.setup;
    const doctorOut = h('div', { class: 'ctl-out' });
    const doctorNote = h('div', { class: 'ctl-note' });
    const detectOut = h('div', { class: 'ctl-out' });
    let clients = [];

    async function loadDoctor() {
      doctorNote.textContent = 'Checking…';
      doctorNote.className = 'ctl-note';
      const r = await api('GET', '/api/doctor');
      clear(doctorOut);
      clear(detectOut);
      if (!r.ok) { note(doctorNote, r); return; }
      doctorNote.textContent = r.data.error || '';
      doctorNote.className = 'ctl-note ' + (r.data.error ? 'bad' : '');
      const d = r.data.doctor;
      if (d) {
        doctorOut.append(h('div', { class: 'hint', text: d.ready ? 'All checks passed.' : d.missing + ' missing.' }));
        doctorOut.append(table(['State', 'Check', 'Message', 'Fix'], d.checks.map((c) => [badge(c.state), c.category, c.message, c.fix || ''])));
      }
      const x = r.data.detect;
      if (x) {
        clients = x.clients || [];
        detectOut.append(h('div', { class: 'hint', text: 'Detected in this repository' }));
        const ul = h('ul');
        for (const s of x.surfaces) ul.append(h('li', { text: s }));
        if (!x.surfaces.length) ul.append(h('li', { text: 'Nothing was recognised.' }));
        detectOut.append(ul);
        fillClients();
      }
    }

    const fixNote = h('div', { class: 'ctl-note' });
    const fixBtn = h('button', {
      type: 'button', class: 'btn', text: 'Install UiAutomator2 APKs',
      title: 'Downloads two pinned files (v10.6.6) into your Semar home, and checks their size and SHA-256.',
      onclick: async () => {
        fixBtn.disabled = true;
        fixNote.textContent = 'Downloading…';
        const r = await api('POST', '/api/doctor/fix-apks', {});
        fixBtn.disabled = false;
        note(fixNote, r, r.ok ? ((r.data.downloaded || []).length ? 'Installed ' + r.data.downloaded.join(', ') + '.' : 'Both files were there and are correct.') : '');
        if (r.ok) loadDoctor();
      },
    });
    p.append(card('Doctor',
      h('div', { class: 'ctl-row' }, h('button', { type: 'button', class: 'btn primary', text: 'Run doctor', onclick: loadDoctor }), fixBtn),
      fixNote, doctorNote, doctorOut, detectOut));

    // Add a service.
    const sv = { name: input('Name', 'name'), env: input('Environment (optional)', 'env'), url: input('Base URL', 'baseUrl'),
      web: input('Web start path', 'webStart'), pkg: input('Android package', 'androidPackage'), tok: input('Token variable', 'tokenEnv') };
    const svNote = h('div', { class: 'ctl-note' });
    p.append(card('Add a service', h('div', { class: 'ctl-grid' }, ...Object.values(sv).map((f) => f.row)),
      h('button', {
        type: 'button', class: 'btn', text: 'Add service', onclick: async () => {
          const body = { name: sv.name.el.value.trim() };
          const set = (k, f) => { const v = f.el.value.trim(); if (v) body[k] = v; };
          set('env', sv.env); set('baseUrl', sv.url); set('webStart', sv.web); set('androidPackage', sv.pkg); set('tokenEnv', sv.tok);
          const r = await api('POST', '/api/config/service', body);
          note(svNote, r, r.ok ? (r.data.message || 'Service added.') : '');
        },
      }), svNote));

    // Add an environment.
    const ev = { name: input('Name', 'name'), hosts: input('Hosts (comma separated)', 'hosts') };
    const kind = h('select', null, h('option', { value: 'test', text: 'test' }), h('option', { value: 'production', text: 'production' }));
    const eff = h('select', null, h('option', { value: '', text: 'default' }), h('option', { value: 'test_data', text: 'test_data' }), h('option', { value: 'read_only', text: 'read_only' }));
    const evNote = h('div', { class: 'ctl-note' });
    p.append(card('Add an environment', h('div', { class: 'ctl-grid' }, ev.name.row, ev.hosts.row,
      h('label', { class: 'field' }, 'Kind', kind), h('label', { class: 'field' }, 'Effects', eff)),
    h('button', {
      type: 'button', class: 'btn', text: 'Add environment', onclick: async () => {
        const body = { name: ev.name.el.value.trim(), kind: kind.value, hosts: csv(ev.hosts.el.value) };
        if (eff.value) body.effects = eff.value;
        const r = await api('POST', '/api/config/env', body);
        note(evNote, r, r.ok ? (r.data.message || 'Environment added.') : '');
      },
    }), evNote));

    // Add an account.
    const ac = { name: input('Name', 'name'), tok: input('Token variable', 'tokenEnv'), user: input('Web user', 'webUser'), pw: input('Web password variable', 'webPasswordEnv') };
    const acNote = h('div', { class: 'ctl-note' });
    p.append(card('Add an account', h('div', { class: 'hint', text: 'Names of variables only. The value goes in the secrets below.' }),
      h('div', { class: 'ctl-grid' }, ...Object.values(ac).map((f) => f.row)),
      h('button', {
        type: 'button', class: 'btn', text: 'Add account', onclick: async () => {
          const body = { name: ac.name.el.value.trim() };
          const set = (k, f) => { const v = f.el.value.trim(); if (v) body[k] = v; };
          set('tokenEnv', ac.tok); set('webUser', ac.user); set('webPasswordEnv', ac.pw);
          if (!body.tokenEnv) body.noToken = true;
          const r = await api('POST', '/api/config/account', body);
          note(acNote, r, r.ok ? (r.data.message || 'Account added.') : '');
        },
      }), acNote));

    // Secrets.
    const keysOut = h('div', { class: 'ctl-out' });
    const keyNote = h('div', { class: 'ctl-note' });
    const kn = input('Variable name', 'name');
    const kv = h('input', { type: 'password', name: 'value', autocomplete: 'new-password', spellcheck: false });
    async function loadKeys() {
      const r = await api('GET', '/api/auth/keys');
      clear(keysOut);
      if (!r.ok) { note(keyNote, r); return; }
      keysOut.append(table(['Name', 'Where', ''], r.data.keys.map((k) => [
        k.name + (k.referenced ? ' (used by this repo)' : ''), k.status,
        h('button', {
          type: 'button', class: 'btn quiet', text: 'Remove', onclick: async () => {
            const d = await api('DELETE', '/api/auth/key', { name: k.name });
            note(keyNote, d, 'Removed.');
            loadKeys();
          },
        }),
      ])));
    }
    p.append(card('Secrets', h('div', { class: 'hint', text: 'Values go to the keychain of this machine and are never shown again.' }),
      h('div', { class: 'ctl-grid' }, kn.row, h('label', { class: 'field' }, 'Value', kv)),
      h('div', { class: 'ctl-row' },
        h('button', {
          type: 'button', class: 'btn', text: 'Store', onclick: async () => {
            const body = { name: kn.el.value.trim(), value: kv.value };
            kv.value = '';
            const r = await api('POST', '/api/auth/key', body);
            body.value = '';
            note(keyNote, r, 'Stored.');
            loadKeys();
          },
        }),
        h('button', { type: 'button', class: 'btn', text: 'Refresh list', onclick: loadKeys })),
      keyNote, keysOut));

    // MCP install.
    const clientSel = h('select');
    function fillClients() {
      clear(clientSel);
      for (const id of ['auto', 'all']) clientSel.append(h('option', { value: id, text: id }));
      for (const c of clients) clientSel.append(h('option', { value: c.id, text: c.name || c.id }));
    }
    fillClients();
    const surf = input('Surfaces (optional, comma separated)', 'surfaces');
    const scope = h('select', null, h('option', { value: 'user', text: 'user' }), h('option', { value: 'project', text: 'project' }));
    const rules = h('input', { type: 'checkbox' });
    const dry = h('input', { type: 'checkbox', checked: true });
    const mcpOut = h('pre', { class: 'ctl-pre', tabindex: '0' });
    const mcpNote = h('div', { class: 'ctl-note' });
    p.append(card('Connect an IDE (MCP)', h('div', { class: 'ctl-grid' }, h('label', { class: 'field' }, 'Client', clientSel), surf.row, h('label', { class: 'field' }, 'Scope', scope)),
      h('label', { class: 'ctl-check' }, rules, ' Also write agent rule files'),
      h('label', { class: 'ctl-check' }, dry, ' Preview only (change nothing)'),
      h('button', {
        type: 'button', class: 'btn', text: 'Install', onclick: async () => {
          const r = await api('POST', '/api/mcp/install', { client: clientSel.value, surfaces: csv(surf.el.value), scope: scope.value, rules: rules.checked, dryRun: dry.checked });
          note(mcpNote, r, dry.checked ? 'Preview only: nothing was written.' : 'Installed.');
          mcpOut.textContent = r.ok ? r.data.plan : '';
        },
      }), mcpNote, mcpOut));

    p.onShow = () => { loadDoctor(); loadKeys(); };
  }

  // --- Record ---

  function buildRecord() {
    const p = panels.record;
    const sub = h('div', { class: 'seg ctl-sub', role: 'group', 'aria-label': 'What to record' });
    const subBtns = {};
    const apiPane = h('div', { class: 'ctl-pane' });
    const webPane = h('div', { class: 'ctl-pane' });
    for (const [id, label] of [['mobile', 'Mobile'], ['api', 'API proxy'], ['web', 'Web']]) {
      subBtns[id] = h('button', { type: 'button', class: 'btn', text: label, onclick: () => showSub(id) });
      sub.append(subBtns[id]);
    }
    p.append(sub, apiPane, webPane);

    function showSub(id) {
      recordSub = id;
      for (const [k, b] of Object.entries(subBtns)) {
        b.classList.toggle('seg-on', k === id);
        b.setAttribute('aria-pressed', String(k === id));
      }
      apiPane.hidden = id !== 'api';
      webPane.hidden = id !== 'web';
      applyWorkVisibility();
      stopPollers();
      if (id === 'api') { loadProxy(); pollers.push(setInterval(loadProxy, 2000)); }
    }
    p.showSub = showSub;

    // API proxy.
    const tg = input('Target URL (default: the service)', 'target');
    const sv = input('Service (optional)', 'service');
    const ls = input('Listen (loopback)', 'listen', { placeholder: '127.0.0.1:0' });
    const pNote = h('div', { class: 'ctl-note' });
    const pState = h('div', { class: 'ctl-out' });
    const sid = input('Scenario ID', 'id');
    const stk = input('Ticket (optional)', 'ticket');
    const sfx = input('Also save a fixture with this ID (optional)', 'saveFixture');
    async function loadProxy() {
      const r = await api('GET', '/api/proxy/state');
      if (r.ok) drawProxy(r.data);
    }
    function drawProxy(s) {
      clear(pState);
      if (s.running) {
        pState.append(h('div', { class: 'hint', text: 'Send your requests to ' + s.addr + ' (forwarded to ' + s.target + '). ' + s.entries.length + ' captured.' }));
      } else {
        pState.append(h('div', { class: 'hint', text: 'The proxy is not running.' }));
      }
      if (s.entries.length) {
        pState.append(table(['#', 'Method', 'Path', 'Status', 'ms', ''], s.entries.map((e) => [e.id, e.method, e.path, e.status, e.durationMs,
          h('button', {
            type: 'button', class: 'btn quiet', text: 'Delete', onclick: async () => {
              const d = await api('DELETE', '/api/proxy/entries/' + encodeURIComponent(e.id), {});
              if (d.ok) drawProxy(d.data); else note(pNote, d);
            },
          })])));
      }
      if (s.saved) pState.append(h('div', { class: 'ctl-note ok', text: 'Saved ' + s.saved.steps + ' step(s): ' + s.saved.files.join(', ') }));
    }
    apiPane.append(card('API proxy recorder',
      h('div', { class: 'hint', text: 'Point your app or a client at the proxy address. Secrets in headers, queries, and bodies are removed before anything is kept.' }),
      h('div', { class: 'ctl-grid' }, tg.row, sv.row, ls.row),
      h('div', { class: 'ctl-row' },
        h('button', {
          type: 'button', class: 'btn primary', text: 'Start proxy', onclick: async () => {
            const body = {};
            if (tg.el.value.trim()) body.target = tg.el.value.trim();
            if (sv.el.value.trim()) body.service = sv.el.value.trim();
            if (ls.el.value.trim()) body.listen = ls.el.value.trim();
            const r = await api('POST', '/api/proxy/start', body);
            note(pNote, r, 'Proxy started.');
            if (r.ok) drawProxy(r.data);
          },
        }),
        h('button', {
          type: 'button', class: 'btn', text: 'Stop', onclick: async () => {
            const r = await api('POST', '/api/proxy/stop', {});
            note(pNote, r, 'Stopped.');
            if (r.ok) drawProxy(r.data);
          },
        })),
      pNote, pState,
      h('div', { class: 'ctl-grid' }, sid.row, stk.row, sfx.row),
      h('button', {
        type: 'button', class: 'btn primary', text: 'Save as a scenario', onclick: async () => {
          const body = { id: sid.el.value.trim() };
          if (stk.el.value.trim()) body.ticket = stk.el.value.trim();
          if (sfx.el.value.trim()) body.saveFixture = sfx.el.value.trim();
          const r = await api('POST', '/api/proxy/save', body);
          note(pNote, r, 'Saved.');
          if (r.ok) drawProxy(r.data);
        },
      })));

    // Web.
    const wid = input('Scenario ID', 'id');
    const wsv = input('Service (optional)', 'service');
    const wop = input('First page (a path, optional)', 'open');
    const was = input('Account (optional)', 'as');
    const wNote = h('div', { class: 'ctl-note' });
    const wOut = h('pre', { class: 'ctl-pre', tabindex: '0' });
    webPane.append(card('Web recorder',
      h('div', { class: 'hint', text: 'Opens a Chrome window on Semar\'s own profile. Close the window to finish: Semar then writes the scenario and replays it.' }),
      h('div', { class: 'ctl-grid' }, wid.row, wsv.row, wop.row, was.row),
      h('button', {
        type: 'button', class: 'btn primary', text: 'Open Chrome and record', onclick: async () => {
          const body = { id: wid.el.value.trim() };
          if (wsv.el.value.trim()) body.service = wsv.el.value.trim();
          if (wop.el.value.trim()) body.open = wop.el.value.trim();
          if (was.el.value.trim()) body.as = was.el.value.trim();
          const r = await api('POST', '/api/web/record', body);
          note(wNote, r, 'Recording. Close the Chrome window when you are done.');
          if (r.ok) watchJob(wNote, wOut);
        },
      }), wNote, wOut));

    p.onShow = () => showSub(recordSub);
    showSub('mobile');
  }

  // watchJob follows the one background job until it ends.
  function watchJob(noteEl, outEl, onEnd) {
    const id = setInterval(async () => {
      const r = await api('GET', '/api/run/status');
      if (!r.ok) { clearInterval(id); note(noteEl, r); return; }
      const j = r.data;
      if (j.state === 'running') {
        noteEl.textContent = 'Running (' + j.kind + ')…';
        noteEl.className = 'ctl-note';
        return;
      }
      clearInterval(id);
      outEl.textContent = j.summary || '';
      if (j.state === 'failed') { noteEl.textContent = j.error; noteEl.className = 'ctl-note bad'; } else {
        noteEl.textContent = (j.passed ? 'Passed' : 'Finished, exit code ' + j.code) + (j.runId ? ' (run ' + j.runId + ')' : '') + '.';
        noteEl.className = 'ctl-note ' + (j.passed ? 'ok' : 'bad');
      }
      if (onEnd) onEnd(j);
    }, 1500);
  }

  function applyWorkVisibility() {
    const work = document.getElementById('work');
    const showWork = current === 'record' && recordSub === 'mobile';
    if (work) work.hidden = !showWork;
    const host = document.querySelector('.ctl-host');
    if (host) host.classList.toggle('grow', !showWork);
  }

  // --- Run & Smoke ---

  function buildRun() {
    const p = panels.run;
    const scList = h('div', { class: 'ctl-list' });
    const suList = h('div', { class: 'ctl-list' });
    const envIn = input('Environment (optional)', 'env');
    const retries = input('Retries (0 to 5)', 'retries', { type: 'number', min: '0', max: '5' });
    const all = h('input', { type: 'checkbox' });
    const runNote = h('div', { class: 'ctl-note' });
    const runOut = h('pre', { class: 'ctl-pre', tabindex: '0' });
    const catNote = h('div', { class: 'ctl-note' });
    const specSel = h('select');

    async function loadCatalog() {
      const r = await api('GET', '/api/catalog');
      clear(scList); clear(suList); clear(specSel);
      if (!r.ok) { note(catNote, r); return; }
      catNote.textContent = r.data.problem || '';
      catNote.className = 'ctl-note ' + (r.data.problem ? 'bad' : '');
      for (const s of r.data.scenarios) {
        const cb = h('input', { type: 'checkbox', value: s.id, 'data-kind': 'scenario' });
        scList.append(h('label', { class: 'ctl-check' }, cb, ' ' + s.id + (s.surface ? ' [' + s.surface + ']' : '') + (s.title ? ' ' + s.title : '')));
      }
      if (!r.data.scenarios.length) scList.append(h('div', { class: 'hint', text: 'No scenarios yet.' }));
      for (const s of r.data.suites) {
        suList.append(h('label', { class: 'ctl-check' }, h('input', { type: 'checkbox', value: s, 'data-kind': 'suite' }), ' ' + s));
      }
      specSel.append(h('option', { value: '', text: 'auto-detect' }));
      for (const s of r.data.specs) specSel.append(h('option', { value: s, text: s }));
    }

    p.append(card('Run scenarios',
      h('label', { class: 'ctl-check' }, all, ' Run everything (all scenarios and critical journeys)'),
      h('div', { class: 'hint', text: 'Scenarios' }), scList,
      h('div', { class: 'hint', text: 'Suites' }), suList,
      h('div', { class: 'ctl-grid' }, envIn.row, retries.row),
      h('button', {
        type: 'button', class: 'btn primary', text: 'Run', onclick: async () => {
          const body = { all: all.checked };
          const pick = (kind) => Array.from(p.querySelectorAll('input[data-kind="' + kind + '"]')).filter((c) => c.checked).map((c) => c.value);
          const sc = pick('scenario'); const su = pick('suite');
          if (sc.length) body.scenarios = sc;
          if (su.length) body.suites = su;
          if (envIn.el.value.trim()) body.env = envIn.el.value.trim();
          if (retries.el.value !== '') body.retries = parseInt(retries.el.value, 10);
          const r = await api('POST', '/api/run/start', body);
          note(runNote, r, 'Started.');
          runOut.textContent = '';
          if (r.ok) watchJob(runNote, runOut, (j) => { if (j.runId) repairId.el.value = j.runId; });
        },
      }), catNote, runNote, runOut));

    // Smoke.
    const sUrl = input('Base URL (optional)', 'baseUrl');
    const sEnv = input('Environment (optional)', 'env');
    const sMax = input('Max time per request (e.g. 500ms)', 'maxTime');
    const sWrites = h('input', { type: 'checkbox' });
    const sNote = h('div', { class: 'ctl-note' });
    const sOut = h('div', { class: 'ctl-out' });
    p.append(card('API contract smoke',
      h('div', { class: 'hint', text: 'Read only by default: GET and HEAD. Writes need the box below and a test environment.' }),
      h('div', { class: 'ctl-grid' }, sUrl.row, h('label', { class: 'field' }, 'OpenAPI spec', specSel), sEnv.row, sMax.row),
      h('label', { class: 'ctl-check' }, sWrites, ' Also run writes and edge cases'),
      h('button', {
        type: 'button', class: 'btn primary', text: 'Run smoke', onclick: async () => {
          const body = { allowWrites: sWrites.checked };
          if (sUrl.el.value.trim()) body.baseUrl = sUrl.el.value.trim();
          if (specSel.value) body.spec = specSel.value;
          if (sEnv.el.value.trim()) body.env = sEnv.el.value.trim();
          if (sMax.el.value.trim()) body.maxTime = sMax.el.value.trim();
          sNote.textContent = 'Running…'; sNote.className = 'ctl-note';
          const r = await api('POST', '/api/smoke/run', body);
          clear(sOut);
          note(sNote, r, r.ok ? (r.data.passed + ' passed, ' + r.data.failed + ' failed, ' + r.data.skipped + ' skipped.') : '');
          if (r.ok) {
            sNote.className = 'ctl-note ' + (r.data.failed ? 'bad' : 'ok');
            sOut.append(table(['Result', 'Method', 'Path', 'Kind', 'Status', 'ms', 'Why'], r.data.results.map((x) => [
              badge(x.skipped ? 'skipped' : x.passed ? 'ok' : 'missing'), x.method, x.path, x.kind, x.status || '', x.durationMs || '',
              (x.failures || []).join('; ') || x.skipReason || ''])));
          }
        },
      }), sNote, sOut));

    // Locator repair.
    const repairId = input('Run ID', 'runId');
    const repairOut = h('pre', { class: 'ctl-pre', tabindex: '0' });
    const repairNote = h('div', { class: 'ctl-note' });
    const apply = input('Apply (e.g. Board.card=1, comma separated)', 'apply');
    p.append(card('Locator repair',
      h('div', { class: 'hint', text: 'Shows the elements that a run did not find and the candidates. Applying rewrites the screens file and nothing else.' }),
      h('div', { class: 'ctl-grid' }, repairId.row, apply.row),
      h('div', { class: 'ctl-row' },
        h('button', {
          type: 'button', class: 'btn', text: 'Show misses', onclick: async () => {
            const r = await api('GET', '/api/repair/' + encodeURIComponent(repairId.el.value.trim()));
            note(repairNote, r, 'Done.');
            repairOut.textContent = r.ok ? r.data.output : '';
          },
        }),
        h('button', {
          type: 'button', class: 'btn primary', text: 'Apply', onclick: async () => {
            const r = await api('POST', '/api/repair/' + encodeURIComponent(repairId.el.value.trim()) + '/apply', { apply: csv(apply.el.value) });
            note(repairNote, r, 'Applied. The next run uses it.');
            repairOut.textContent = r.ok ? r.data.output : '';
          },
        })),
      repairNote, repairOut));
    p.setRepair = (id) => { repairId.el.value = id; };
    p.onShow = loadCatalog;
  }

  // --- Reports ---

  function buildReports() {
    const p = panels.reports;
    const list = h('div', { class: 'ctl-out' });
    const note1 = h('div', { class: 'ctl-note' });
    const detail = h('div', { class: 'ctl-out' });

    async function load() {
      const r = await api('GET', '/api/runs');
      clear(list);
      if (!r.ok) { note(note1, r); return; }
      note1.textContent = '';
      if (!r.data.runs.length) { list.append(h('div', { class: 'hint', text: 'No runs yet. Run something in the Run & Smoke tab.' })); return; }
      list.append(table(['Run', 'Environment', 'Started', 'Builds', 'Outcomes', ''], r.data.runs.map((x) => [
        x.id, x.env || '', x.startedAt ? new Date(x.startedAt).toLocaleString() : (x.interrupted ? 'interrupted' : ''), (x.builds || []).join(' '),
        Object.entries(x.outcomes || {}).map(([k, v]) => v + ' ' + k).join(', '),
        h('button', { type: 'button', class: 'btn', text: 'Open', onclick: () => open(x) }),
      ])));
    }

    let openSeq = 0;
    async function open(run) {
      // Two clicks in a row: only the answers of the last one are drawn.
      const mine = ++openSeq;
      clear(detail);
      const s = await api('GET', '/api/runs/' + encodeURIComponent(run.id) + '/summary');
      if (mine !== openSeq) return;
      const out = h('div', { class: 'ctl-note' });
      detail.append(h('h2', { text: 'Run ' + run.id }));
      if (s.ok && s.data.summary) detail.append(h('pre', { class: 'ctl-pre', text: s.data.summary, tabindex: '0' }));
      detail.append(h('div', { class: 'ctl-row' },
        h('button', {
          type: 'button', class: 'btn', text: 'Export bug bundle', onclick: async () => {
            out.textContent = 'Building…'; out.className = 'ctl-note';
            const r = await api('POST', '/api/repro/export', { runId: run.id });
            note(out, r, r.ok ? 'Redacted bundle saved to your downloads (' + r.data.size + ' bytes).' : '');
            if (r.ok) download(r.data.name, r.data.data);
          },
        }),
        h('button', {
          type: 'button', class: 'btn', text: 'Repair locators', onclick: () => { panels.run.setRepair(run.id); select('run'); },
        })), out);
      if (run.hasHtml) {
        // The frame cannot send the token and the token stays out of every address, so the server gives a
        // one-use address. The report comes with a policy of its own that allows styles and no script, and
        // sandbox="" gives it no origin: it is only a picture of the report.
        const r = await api('POST', '/api/runs/' + encodeURIComponent(run.id) + '/report-ticket', {});
        if (mine !== openSeq) return;
        if (r.ok && typeof r.data.url === 'string' && r.data.url.startsWith('/report/')) {
          detail.append(h('iframe', { class: 'ctl-report', sandbox: '', src: r.data.url, title: 'Report of run ' + run.id }));
        } else {
          detail.append(h('div', { class: 'ctl-note bad', text: 'The report could not be read.' }));
        }
      } else {
        detail.append(h('div', { class: 'hint', text: 'This run has no report.html.' }));
      }
    }

    p.append(card('Runs', h('button', { type: 'button', class: 'btn', text: 'Refresh', onclick: load }), note1, list), card('Run', detail));
    p.onShow = load;
  }

  function download(name, b64) {
    const bin = atob(b64);
    const bytes = new Uint8Array(bin.length);
    for (let i = 0; i < bin.length; i++) bytes[i] = bin.charCodeAt(i);
    const url = URL.createObjectURL(new Blob([bytes], { type: 'application/zip' }));
    const a = h('a', { href: url, download: name.replace(/[^A-Za-z0-9._-]/g, '_') });
    document.body.append(a);
    a.click();
    a.remove();
    setTimeout(() => URL.revokeObjectURL(url), 10000);
  }

  // --- tabs ---

  function select(id) {
    if (!panels[id]) id = 'record';
    current = id;
    stopPollers();
    for (const [k, el] of Object.entries(panels)) {
      el.hidden = k !== id;
      tabBtns[k].classList.toggle('seg-on', k === id);
      tabBtns[k].setAttribute('aria-pressed', String(k === id));
    }
    applyWorkVisibility();
    if (panels[id].onShow) panels[id].onShow();
  }

  async function start() {
    const r = await api('GET', '/api/state');
    if (!r.ok || !r.data.controlEnabled) return;
    const bar = h('nav', { class: 'ctl-tabs seg', 'aria-label': 'Studio' });
    const top = document.querySelector('.topbar');
    const anchor = document.getElementById('banner') || (top && top.nextSibling);
    const host = h('div', { class: 'ctl-host' });
    for (const [id, label] of TABS) {
      tabBtns[id] = h('button', { type: 'button', class: 'btn', text: label, onclick: () => select(id) });
      bar.append(tabBtns[id]);
      panels[id] = h('div', { class: 'ctl-panel', id: 'ctl-' + id });
      host.append(panels[id]);
    }
    document.body.insertBefore(bar, anchor);
    document.body.insertBefore(host, document.getElementById('work'));
    buildSetup(); buildRecord(); buildRun(); buildReports();
    select(r.data.tab || (TABS.some(([k]) => k === hashTab) ? hashTab : 'record'));
  }

  if (document.readyState === 'loading') document.addEventListener('DOMContentLoaded', start);
  else start();
})();
