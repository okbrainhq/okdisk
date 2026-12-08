'use strict';
(() => {
  const {el, button, flash, initActions, createFileBrowser, selectOptions} = OKDiskWeb;
  const $ = id => document.getElementById(id);
  const tabs = [...document.querySelectorAll('[data-tab]')];
  const config = $('save-config');
  const mountSource = $('mount-source');
  const mountSubmit = $('start-mount-submit');
  let endpoint = null;
  let activeTab = 'browse';
  let sources = [];
  let sourceVersion = 0;
  let refreshingMounts = false;
  let mountsVersion = 0;
  let mutatingMounts = false;

  function showStatus(id, message, error = false) {
    const e = $(id);
    e.textContent = message;
    e.classList.toggle('error', error);
    (e.closest('[data-status-container]') || e).hidden = !message;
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
    mount: location => startMount(location, true), showHealth: true});

  function tab(name) {
    activeTab = name;
    for (const control of tabs) {
      const active = control.dataset.tab === name;
      $(control.dataset.tab).hidden = !active;
      if (active) control.setAttribute('aria-current', 'page');
      else control.removeAttribute('aria-current');
    }
    if (name === 'mounts') {
      void refreshSources();
      void mounts();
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

  async function refreshSources() {
    const version = ++sourceVersion;
    const location = browser.location();
    sources = [];
    mountSource.disabled = true;
    mountSubmit.disabled = true;
    selectOptions(mountSource, [], 'Loading directories…');
    showStatus('mount-source-status', '');
    try {
      const {dirs} = await filesAPI('GET', '');
      if (version !== sourceVersion) return;
      sources = dirs.map(dir => ({id: dir.id, name: dir.name || dir.id, path: ''}));
      const currentDir = location?.path && dirs.find(dir => dir.id === location.id);
      if (currentDir) sources.unshift({...location, name: currentDir.name || currentDir.id});
      selectOptions(mountSource, sources.map(({name, path}, i) => [i, path ? `${name} / ${path}` : name]),
        sources.length ? 'Select a remote location' : 'No directories available');
      mountSource.disabled = !sources.length;
    } catch (err) {
      if (version !== sourceVersion) return;
      selectOptions(mountSource, [], 'Directories unavailable');
      showStatus('mount-source-status', err.message, true);
    }
  }

  async function mounts() {
    if (refreshingMounts || mutatingMounts) return;
    const version = mountsVersion;
    refreshingMounts = true;
    try {
      const data = await request('GET', '/ui/mounts');
      if (!Array.isArray(data.mounts)) throw new Error('Invalid mount list');
      if (version !== mountsVersion) return;
      showStatus('mount-poll-status', '');
      const list = $('mount-list');
      const snapshot = JSON.stringify(data.mounts);
      // Preserve focus and open diagnostics on unchanged poll results.
      if (list.dataset.snapshot === snapshot) return;
      const rows = document.createDocumentFragment();
      for (const m of data.mounts) {
        const row = el('tr');
        const info = el('td');
        const actions = el('td', null, 'row-actions');
        info.append(el('strong', m.volume_name || m.mountpoint));
        if (m.volume_name && m.mountpoint) info.append(el('p', m.mountpoint, 'muted'));
        info.append(el('p', `${address(m.host, m.port)} · ${m.dir} /${m.path}`, 'muted'));
        const states = {starting: 'Starting — awaiting mount confirmation', mounted: 'Attached to macOS',
          stopping: 'Ejecting — awaiting detach', stopped: 'Ejected', failed: 'Failed'};
        const tone = {starting: 'attention', mounted: 'good', stopping: 'attention', failed: 'error'};
        const state = el('p');
        state.append(el('span', states[m.status] || 'Unknown state', `badge ${tone[m.status] || 'muted'}`));
        info.append(state);
        if (m.status === 'mounted') info.append(el('p', 'File access depends on the permissions of Finder or the app opening the volume.', 'muted'));
        if (m.message) info.append(el('p', m.message));
        if (m.diagnostic) {
          const diag = el('details');
          diag.append(el('summary', 'Helper diagnostics'), el('pre', m.diagnostic));
          info.append(diag);
        }
        if (m.can_eject) {
          actions.append(button(m.status === 'starting' ? 'Cancel' : m.status === 'failed' ? 'Retry eject' : 'Eject', () => eject(m.id)));
        }
        row.append(info, actions);
        rows.append(row);
      }
      const empty = !rows.childElementCount;
      $('mount-table').hidden = empty;
      $('mount-empty').hidden = !empty;
      list.replaceChildren(rows);
      list.dataset.snapshot = snapshot;
    } catch (err) {
      if (version === mountsVersion) showStatus('mount-poll-status', err.message, true);
    } finally {
      refreshingMounts = false;
      if (version !== mountsVersion && !mutatingMounts) void mounts();
    }
  }

  async function mountChange(path, fields, message) {
    if (mutatingMounts) return;
    mutatingMounts = true;
    ++mountsVersion;
    mountSubmit.disabled = true;
    showStatus('mount-status', 'Sending request…');
    try {
      await request('POST', path, fields, {form: true});
      showStatus('mount-status', message);
    } catch (err) {
      showStatus('mount-status', err.message, true);
    } finally {
      mutatingMounts = false;
      mountSubmit.disabled = mountSource.disabled || mountSource.value === '';
      void mounts();
    }
  }

  function startMount(location, fromBrowse = false) {
    if (!location || mutatingMounts) return;
    const {id: dir, path, name} = location;
    if (fromBrowse) {
      tab('mounts');
      $('mounts-title').focus();
    }
    void mountChange('/ui/mounts', {dir, path, name: path ? path.split('/').pop() : name},
      'Mount requested. Waiting for the helper to confirm success.');
  }

  function eject(id) {
    void mountChange('/ui/unmount', {id}, 'Eject requested. The mount list shows the outcome.');
  }

  for (const control of tabs) control.addEventListener('click', () => tab(control.dataset.tab));
  $('reload').addEventListener('click', () => browser.refreshDirs());
  $('refresh-mounts').addEventListener('click', () => { void mounts(); void refreshSources(); });
  mountSource.addEventListener('change', () => { mountSubmit.disabled = mutatingMounts || mountSource.value === ''; });
  $('start-mount').addEventListener('submit', event => {
    event.preventDefault();
    if (mountSource.value !== '') startMount(sources[Number(mountSource.value)]);
  });

  config.addEventListener('submit', async event => {
    event.preventDefault();
    const submit = config.querySelector('button');
    if (!endpoint || submit.disabled) return;
    submit.disabled = true;
    try {
      endpointSet(await request('POST', '/ui/config', {host: $('host').value.trim(), port: $('port').value}, {form: true}));
      const message = 'Saved. Existing mounts keep the endpoint they started with.';
      showStatus('config-status', message);
      flash(message);
      ++sourceVersion;
      showStatus('mount-status', '');
      tab('browse');
      void browser.refreshDirs(null, true);
    } catch (err) { showStatus('config-status', err.message, true); }
    finally { submit.disabled = false; }
  });

  setInterval(() => { if (activeTab === 'mounts' && !document.hidden) void mounts(); }, 1000);
  request('GET', '/ui/config').then(result => {
    endpointSet(result);
    if (!result.port) tab('settings');
    void browser.refreshDirs();
  }).catch(err => { $('endpoint').textContent = 'Connection settings unavailable'; flash(err.message, true); });
})();
