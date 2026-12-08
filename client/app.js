'use strict';
(() => {
  const {flash, initActions, createFileBrowser} = OKDiskWeb;
  const $ = id => document.getElementById(id);
  const tabs = [...document.querySelectorAll('[data-tab]')];
  const config = $('save-config');
  let endpoint = null;
  let activeTab = 'browse';

  function showStatus(id, message, error = false) {
    const e = $(id);
    e.textContent = message;
    e.classList.toggle('error', error);
    e.hidden = !message;
  }

  // The browser talks only to the local C backend, including for binary transfers.
  // Endpoint host/port are display/settings data, never a browser request destination.
  async function request(method, path, body, {raw = false, form = false, download = false} = {}) {
    const opts = {method, headers: {}, cache: 'no-store', mode: 'same-origin', redirect: 'error'};
    if (method !== 'GET') {
      if (!endpoint?.token) throw new Error('Reload the page to get a local session.');
      opts.headers['X-OKDisk-UI-Token'] = endpoint.token;
    }
    if (body !== undefined) {
      if (!form) opts.headers['Content-Type'] = raw ? 'application/octet-stream' : 'application/json';
      opts.body = form ? new URLSearchParams(body) : raw ? body : JSON.stringify(body);
    }
    const response = await fetch(path, opts);
    if (response.ok && download) return response.blob();
    if (response.status === 204) return null;
    const result = await response.json().catch(() => null);
    if (!response.ok) throw new Error(result?.message || result?.error || `Request failed (HTTP ${response.status})`);
    if (!result || typeof result !== 'object') throw new Error('Invalid API response');
    return result;
  }

  const validID = id => typeof id === 'string' && /^[0-9a-f]{32}$/.test(id);
  async function filesAPI(method, suffix, body, options) {
    if (!endpoint?.port) throw new Error('Add a remote API endpoint in Settings.');
    const result = await request(method, `/v1/dirs${suffix}`, body, options);
    if (method === 'GET' && !suffix) {
      if (!Array.isArray(result?.dirs)) throw new Error('Invalid directory list returned by the remote API');
      result.dirs = result.dirs.filter(dir => validID(dir?.id) && typeof dir.name === 'string');
    } else if (method === 'GET' && /^\/[0-9a-f]{32}\/browse\?/.test(suffix)) {
      const path = new URLSearchParams(suffix.split('?')[1]).get('path');
      if (!Array.isArray(result?.entries) || result.dir !== suffix.split('/')[1] || result.path !== path) {
        throw new Error('Invalid folder list returned by the remote API');
      }
      result.entries = result.entries.filter(entry => entry && ['folder', 'file'].includes(entry.kind) &&
        typeof entry.name === 'string' && entry.name && entry.name !== '.' && entry.name !== '..' &&
        !/[\/\\\x00-\x1f\x7f]/.test(entry.name) && entry.path === (path ? `${path}/${entry.name}` : entry.name));
    }
    return result;
  }

  const browser = createFileBrowser({api: filesAPI, action: initActions(() => $(`${activeTab}-title`)),
    showHealth: true});

  function tab(name) {
    activeTab = name;
    for (const control of tabs) {
      const active = control.dataset.tab === name;
      $(control.dataset.tab).hidden = !active;
      if (active) control.setAttribute('aria-current', 'page');
      else control.removeAttribute('aria-current');
    }
  }

  function address(host, port) {
    return host.includes(':') ? `[${host}]:${port}` : `${host}:${port}`;
  }

  function endpointSet(result) {
    endpoint = result;
    $('host').value = result.host;
    $('port').value = result.port || 8771;
    $('endpoint').textContent = result.port ? `Remote: ${address(result.host, result.port)}` : 'Remote API not configured';
  }

  for (const control of tabs) control.addEventListener('click', () => tab(control.dataset.tab));
  $('reload').addEventListener('click', () => browser.refreshDirs());
  config.addEventListener('submit', async event => {
    event.preventDefault();
    const submit = config.querySelector('button');
    if (!endpoint || submit.disabled) return;
    submit.disabled = true;
    try {
      endpointSet(await request('POST', '/ui/config', {host: $('host').value.trim(), port: $('port').value}, {form: true}));
      const message = 'Saved.';
      showStatus('config-status', message);
      flash(message);
      tab('browse');
      void browser.refreshDirs(null, true);
    } catch (err) { showStatus('config-status', err.message, true); }
    finally { submit.disabled = false; }
  });

  request('GET', '/ui/config').then(result => {
    endpointSet(result);
    if (!result.port) tab('settings');
    void browser.refreshDirs();
  }).catch(err => { $('endpoint').textContent = 'Connection settings unavailable'; flash(err.message, true); });
})();
