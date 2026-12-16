#!/usr/bin/env node
/* Focused UI test for Settings > User API listener per-file upload limit control.
 * Offline mock mode (default, zero network/dependencies):
 *   node linux/tests/listener_upload_ui_test.cjs
 * Live daemon mode (against a fresh scratch Go okdiskd on 127.0.0.1):
 *   node linux/tests/listener_upload_ui_test.cjs --base-url http://127.0.0.1:<port> --service-dir <dir>
 */
'use strict';

const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vm = require('node:vm');

const staticDir = path.join(__dirname, '../server/static');
const indexHtmlPath = path.join(staticDir, 'index.html');
const appJsPath = path.join(staticDir, 'app.js');

const GiB = 1024 ** 3;
const TiB = 1024 ** 4;
const ODD_BYTES = 123456789;

function parseArgs(argv) {
  const opts = {baseUrl: null, serviceDir: null};
  for (let i = 0; i < argv.length; i++) {
    if (argv[i] === '--base-url' && argv[i + 1]) opts.baseUrl = argv[++i].replace(/\/+$/, '');
    else if (argv[i] === '--service-dir' && argv[i + 1]) opts.serviceDir = argv[++i];
  }
  return opts;
}

function makeElement(tag, initial = {}) {
  const attrs = new Map();
  const listeners = new Map();
  return {
    tagName: tag.toUpperCase(),
    value: '',
    checked: false,
    disabled: false,
    hidden: false,
    textContent: '',
    className: '',
    focused: false,
    ...initial,
    setAttribute(k, v) { attrs.set(k, String(v)); },
    getAttribute(k) { return attrs.has(k) ? attrs.get(k) : null; },
    removeAttribute(k) { attrs.delete(k); },
    addEventListener(type, fn) {
      if (!listeners.has(type)) listeners.set(type, []);
      listeners.get(type).push(fn);
    },
    dispatch(type) {
      for (const fn of listeners.get(type) || []) fn({target: this});
    },
    focus() { this.focused = true; },
  };
}

function extractListenerBlock(appJs) {
  // Syntax-check the entire app.js first.
  new vm.Script(appJs, {filename: 'app.js'});
  const startMarker = '// User API listener:';
  const endMarker = '// Network share (WebDAV):';
  const start = appJs.indexOf(startMarker);
  const end = appJs.indexOf(endMarker);
  assert(start >= 0 && end > start, 'Could not locate User API listener block in app.js');
  return appJs.slice(start, end);
}

function checkIndexHtml(html) {
  const sectionMatch = html.match(/<section data-panel="api"[\s\S]*?<\/section>/);
  assert(sectionMatch, 'Missing API listener section in index.html');
  const section = sectionMatch[0];
  assert.match(section, /id="listener-upload-value"[^>]*name="upload_value"/, 'Missing upload_value input');
  assert.match(section, /id="listener-upload-value"[^>]*maxlength="64"/, 'Upload input must bound maxlength="64"');
  assert.match(section, /aria-describedby="listener-upload-hint"/, 'Upload input must reference hint via aria-describedby');
  assert.match(section, /id="listener-upload-unit"[^>]*name="upload_unit"/, 'Missing upload_unit select');
  for (const unit of ['B', 'KiB', 'MiB', 'GiB', 'TiB']) {
    assert(section.includes(`<option value="${unit}">`), `Missing unit option ${unit}`);
  }
  assert.match(section, /id="listener-upload-hint"[^>]*class="muted"/, 'Missing muted upload hint');
  assert.match(section, /Files and the user API/, 'Hint must note Files and the user API');
  assert.match(section, /WebDAV/, 'Hint must mention WebDAV');
  assert.match(section, /okdisk:\/\//, 'Hint must mention okdisk://');
  assert.match(section, /temporary space/i, 'Hint must mention temporary space');
  assert.match(section, /staging limit/i, 'Hint must explain the staging limit');
  assert.match(section, /--max-temp-bytes/, 'Hint must include --max-temp-bytes instructions');
  assert.match(section, /id="listener-upload-error"[^>]*role="alert"[^>]*hidden/, 'Missing alert error element');
}

function createHarness(appJs, apiImpl) {
  const block = extractListenerBlock(appJs);
  const enabled = makeElement('input', {name: 'enabled', type: 'checkbox'});
  const host = makeElement('input', {name: 'host'});
  const port = makeElement('input', {name: 'port'});
  const uploadValue = makeElement('input', {id: 'listener-upload-value', name: 'upload_value'});
  const uploadUnit = makeElement('select', {id: 'listener-upload-unit', name: 'upload_unit', value: 'GiB'});
  const uploadError = makeElement('p', {id: 'listener-upload-error', hidden: true});
  const statusEl = makeElement('p', {id: 'listener-status'});
  const badgeEl = makeElement('span', {id: 'listener-badge', hidden: true});
  const refreshBtn = makeElement('button', {id: 'refresh-listener'});
  const fieldset = makeElement('fieldset', {disabled: true});
  const form = makeElement('form', {
    id: 'listener-form',
    elements: {enabled, host, port, upload_value: uploadValue, upload_unit: uploadUnit},
    querySelector(sel) {
      if (sel === 'fieldset') return fieldset;
      return null;
    },
  });

  const nodes = {
    '#listener-form': form,
    '#listener-upload-value': uploadValue,
    '#listener-upload-unit': uploadUnit,
    '#listener-upload-error': uploadError,
    '#listener-status': statusEl,
    '#listener-badge': badgeEl,
    '#refresh-listener': refreshBtn,
  };
  const flashes = [];
  const inflight = new Set();
  const trackedApi = (...args) => {
    const p = Promise.resolve().then(() => apiImpl(...args));
    inflight.add(p);
    p.finally(() => inflight.delete(p));
    return p;
  };

  const ctx = {
    $: (sel) => {
      assert(nodes[sel], `Unexpected selector: ${sel}`);
      return nodes[sel];
    },
    address: (h, p) => `${h.includes(':') ? `[${h}]` : h}:${p}`,
    formData: () => {
      const out = {
        host: host.value,
        port: String(port.value),
        upload_value: uploadValue.value,
        upload_unit: uploadUnit.value,
      };
      if (enabled.checked) out.enabled = 'on';
      return out;
    },
    flash: (text, isError = false) => flashes.push({text, isError}),
    api: trackedApi,
  };

  vm.runInNewContext(`${block}\nthis.__exports = {formatUploadLimit, parseUploadLimit, renderListener, refreshListener};`, ctx, {
    filename: 'app.js#listener',
  });

  async function submit() {
    let prevented = false;
    form.onsubmit({preventDefault() { prevented = true; }});
    assert.equal(prevented, true, 'Submit should preventDefault');
    while (inflight.size > 0) await Promise.allSettled([...inflight]);
    await new Promise((r) => setImmediate(r));
  }

  return {
    ...ctx.__exports,
    els: {form, fieldset, enabled, host, port, uploadValue, uploadUnit, uploadError, statusEl, badgeEl, refreshBtn},
    flashes,
    submit,
  };
}

async function runOfflineTests(appJs) {
  let state = {
    enabled: false,
    host: '127.0.0.1',
    port: 8771,
    max_upload_bytes: ODD_BYTES,
    allowed_hosts: ['nas.local'],
  };
  const calls = [];
  const h = createHarness(appJs, async (method, reqPath, body) => {
    calls.push({method, reqPath, body});
    assert.equal(reqPath, '/api/listener');
    if (method === 'PUT') {
      assert.deepEqual(Object.keys(body).sort(), ['allowed_hosts', 'enabled', 'host', 'max_upload_bytes', 'port']);
      state = {...body};
    }
    return {
      config: {...state, allowed_hosts: [...state.allowed_hosts]},
      status: state.enabled ? {running: true, host: state.host, port: state.port, error: null} : {running: false, error: null},
    };
  });

  // 1. Exact round-trip unit conversions across 1 B .. 1 TiB.
  for (const [bytes, expectedValue, expectedUnit] of [
    [1, '1', 'B'],
    [1024, '1', 'KiB'],
    [512 * 1024, '512', 'KiB'],
    [16 * 1024 * 1024, '16', 'MiB'],
    [1536 * 1024 * 1024, '1536', 'MiB'],
    [GiB, '1', 'GiB'],
    [4 * GiB, '4', 'GiB'],
    [TiB, '1', 'TiB'],
    [ODD_BYTES, String(ODD_BYTES), 'B'],
    [GiB + 1, String(GiB + 1), 'B'],
  ]) {
    const f = h.formatUploadLimit(bytes);
    assert.deepEqual({...f}, {value: expectedValue, unit: expectedUnit});
    assert.deepEqual({...h.parseUploadLimit(f.value, f.unit)}, {bytes});
  }
  assert.deepEqual({...h.parseUploadLimit('1.5', 'GiB')}, {bytes: 1536 * 1024 * 1024});
  assert.deepEqual({...h.parseUploadLimit('1024', 'GiB')}, {bytes: TiB});
  assert.deepEqual({...h.parseUploadLimit('0.0000000000009094947017729282379150390625', 'TiB')}, {bytes: 1});

  // 2. Precise validation errors.
  assert.match(h.parseUploadLimit('', 'GiB').error, /1 B and 1 TiB/);
  assert.match(h.parseUploadLimit('1.' + '0'.repeat(63), 'GiB').error, /at most 64 characters/);
  assert.match(h.parseUploadLimit('9'.repeat(65), 'B').error, /at most 64 characters/);
  for (const badUnit of ['toString', 'constructor', '__proto__', 'PB']) {
    assert.match(h.parseUploadLimit('1', badUnit).error, /valid upload limit unit/);
  }
  assert.match(h.parseUploadLimit('0', 'GiB').error, /at least 1 byte/);
  assert.match(h.parseUploadLimit('-4', 'GiB').error, /at least 1 byte/);
  assert.match(h.parseUploadLimit('abc', 'GiB').error, /positive number/);
  assert.match(h.parseUploadLimit('1.5', 'B').error, /whole number/);
  assert.match(h.parseUploadLimit('0.1', 'KiB').error, /whole number of bytes/);
  assert.match(h.parseUploadLimit('1025', 'GiB').error, /cannot exceed 1 TiB/);
  assert.match(h.parseUploadLimit(String(TiB + 1), 'B').error, /cannot exceed 1 TiB/);

  // 3. Initial load of odd preexisting byte value while listener disabled; edit port only -> preserves odd value + allowed_hosts exactly.
  await h.refreshListener();
  assert.equal(h.els.fieldset.disabled, false);
  assert.equal(h.els.enabled.checked, false);
  assert.equal(h.els.uploadValue.value, String(ODD_BYTES));
  assert.equal(h.els.uploadUnit.value, 'B');

  h.els.port.value = '8781';
  await h.submit();
  assert.equal(calls.at(-1).method, 'PUT');
  assert.equal(calls.at(-1).body.max_upload_bytes, ODD_BYTES);
  assert.deepEqual(calls.at(-1).body.allowed_hosts, ['nas.local']);
  assert.equal(calls.at(-1).body.enabled, false);
  assert.equal(calls.at(-1).body.port, 8781);

  // 4. Invalid input blocks submit, sets accessible error, and clears on input.
  const callsBeforeInvalid = calls.length;
  h.els.uploadValue.value = '2048';
  h.els.uploadUnit.value = 'GiB';
  await h.submit();
  assert.equal(calls.length, callsBeforeInvalid, 'Invalid upload limit must not send PUT');
  assert.equal(h.els.uploadError.hidden, false);
  assert.match(h.els.uploadError.textContent, /cannot exceed 1 TiB/);
  assert.equal(h.els.uploadValue.getAttribute('aria-invalid'), 'true');
  assert.equal(h.els.uploadValue.focused, true);
  h.els.uploadValue.dispatch('input');
  assert.equal(h.els.uploadError.hidden, true);
  assert.equal(h.els.uploadValue.getAttribute('aria-invalid'), null);

  // 5. Raise limit to 4 GiB while listener disabled, save, and reload.
  h.els.uploadValue.value = '4';
  h.els.uploadUnit.value = 'GiB';
  await h.submit();
  assert.equal(calls.at(-1).body.max_upload_bytes, 4 * GiB);
  assert.equal(calls.at(-1).body.enabled, false);
  await h.refreshListener();
  assert.equal(h.els.uploadValue.value, '4');
  assert.equal(h.els.uploadUnit.value, 'GiB');
  assert.deepEqual(state.allowed_hosts, ['nas.local']);
}

async function runLiveDaemonTests(baseUrl, serviceDir) {
  // Verify daemon serves our updated index.html and app.js.
  const htmlRes = await fetch(`${baseUrl}/`);
  assert.equal(htmlRes.status, 200);
  checkIndexHtml(await htmlRes.text());

  const jsRes = await fetch(`${baseUrl}/static/app.js`);
  assert.equal(jsRes.status, 200);
  const liveAppJs = await jsRes.text();

  const liveApi = async (method, reqPath, body) => {
    const opts = {method, headers: {'X-OKDisk-Admin': '1'}};
    if (body !== undefined) {
      opts.headers['Content-Type'] = 'application/json';
      opts.body = JSON.stringify(body);
    }
    const res = await fetch(`${baseUrl}${reqPath}`, opts);
    const data = await res.json();
    if (!res.ok) throw new Error(data?.message || data?.error || `HTTP ${res.status}`);
    return data;
  };

  const h = createHarness(liveAppJs, liveApi);

  // 1. Load preexisting odd byte value (123456789) while listener disabled; edit port -> preserves exact byte value + allowed_hosts.
  await h.refreshListener();
  assert.equal(h.els.enabled.checked, false);
  assert.equal(h.els.uploadValue.value, String(ODD_BYTES));
  assert.equal(h.els.uploadUnit.value, 'B');

  h.els.port.value = '8792';
  await h.submit();
  await h.refreshListener();
  assert.equal(h.els.port.value, 8792);
  assert.equal(h.els.uploadValue.value, String(ODD_BYTES));
  assert.equal(h.els.uploadUnit.value, 'B');
  if (serviceDir) {
    const saved = JSON.parse(fs.readFileSync(path.join(serviceDir, 'service.json'), 'utf8'));
    assert.equal(saved.user_listener.max_upload_bytes, ODD_BYTES);
    assert.deepEqual(saved.user_listener.allowed_hosts, ['nas.local']);
  }

  // 2. Change upload limit to 4 GiB while listener disabled -> save + reload persists 4 GiB.
  h.els.uploadValue.value = '4';
  h.els.uploadUnit.value = 'GiB';
  await h.submit();
  await h.refreshListener();
  assert.equal(h.els.uploadValue.value, '4');
  assert.equal(h.els.uploadUnit.value, 'GiB');
  if (serviceDir) {
    const saved = JSON.parse(fs.readFileSync(path.join(serviceDir, 'service.json'), 'utf8'));
    assert.equal(saved.user_listener.max_upload_bytes, 4 * GiB);
    assert.equal(saved.user_listener.enabled, false);
    assert.deepEqual(saved.user_listener.allowed_hosts, ['nas.local']);
  }
}

async function main() {
  const opts = parseArgs(process.argv.slice(2));
  const html = fs.readFileSync(indexHtmlPath, 'utf8');
  const appJs = fs.readFileSync(appJsPath, 'utf8');
  checkIndexHtml(html);
  await runOfflineTests(appJs);
  if (opts.baseUrl) {
    await runLiveDaemonTests(opts.baseUrl, opts.serviceDir);
    console.log(`PASS: offline + live daemon (${opts.baseUrl}) listener upload limit UI tests`);
  } else {
    console.log('PASS: offline listener upload limit UI tests');
  }
}

main().catch((err) => {
  console.error(err);
  process.exit(1);
});
