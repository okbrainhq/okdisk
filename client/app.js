'use strict';
(() => {
  const $ = id => document.getElementById(id);
  const tabs = [...document.querySelectorAll('[data-tab]')];
  const config = $('save-config');
  const startMount = $('start-mount');
  let endpoint = null;
  let currentFolder = null;
  let selection = null;
  let generation = 0;
  let showingMounts = false;
  let refreshingMounts = false;
  let mutatingMounts = false;

  function element(tag, text) {
    const e = document.createElement(tag);
    if (text !== undefined) e.textContent = text;
    return e;
  }

  function action(label, run) {
    const button = element('button', label);
    button.type = 'button';
    button.addEventListener('click', run);
    return button;
  }

  function showStatus(id, message, error = false) {
    const e = $(id);
    e.textContent = message;
    e.classList.toggle('error', error);
    (e.closest('[data-status-container]') || e).hidden = !message;
  }

  async function api(path, data) {
    const opts = { cache: 'no-store', mode: 'same-origin', redirect: 'error' };
    if (data) {
      opts.method = 'POST';
      opts.headers = { 'X-OKDisk-UI-Token': endpoint.token };
      opts.body = new URLSearchParams(data);
    }
    const response = await fetch(path, opts);
    const result = await response.json().catch(() => null);
    if (!response.ok) throw new Error(result?.message || result?.error || `Request failed (HTTP ${response.status})`);
    if (!result || typeof result !== 'object') throw new Error('Invalid API response');
    return result;
  }

  function tab(name) {
    for (const button of tabs) {
      const active = button.dataset.tab === name;
      $(button.dataset.tab).hidden = !active;
      if (active) button.setAttribute('aria-current', 'page');
      else button.removeAttribute('aria-current');
    }
    showingMounts = name === 'mounts';
    if (showingMounts) void mounts();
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

  function shareRoute(id) { return `/v1/dirs/${id}`; }
  function fileURL(id, path) { return `${shareRoute(id)}/files/${path.split('/').map(encodeURIComponent).join('/')}`; }
  function validID(s) { return typeof s === 'string' && /^[0-9a-f]{32}$/.test(s); }
  function isEntry(e, loc) {
    if (!e || !['folder', 'file'].includes(e.kind) || typeof e.name !== 'string' || !e.name ||
        e.name === '.' || e.name === '..' || /[\/\\\x00-\x1f\x7f]/.test(e.name)) return false;
    return e.path === (loc.path ? `${loc.path}/${e.name}` : e.name);
  }

  async function browse(loc) {
    currentFolder = loc;
    const request = ++generation;
    const list = $('entries');
    const table = $('browse-table');
    const crumb = $('breadcrumbs');
    const mountButton = $('mount-location');
    mountButton.hidden = true;
    $('browse-title').textContent = loc ? 'Folder' : 'Directories';
    list.replaceChildren();
    table.hidden = true;
    crumb.replaceChildren();
    crumb.hidden = !loc;
    if (loc) {
      crumb.append(action('Directories', () => browse(null)));
      const levels = loc.path ? loc.path.split('/') : [];
      const names = [loc.name, ...levels];
      names.forEach((name, i) => {
        const path = levels.slice(0, i).join('/');
        const item = i === names.length - 1 ? element('strong', name) : action(name, () => browse({ ...loc, path }));
        if (i === names.length - 1) item.setAttribute('aria-current', 'location');
        crumb.append(element('span', '/'), item);
      });
    }
    if (!endpoint?.port) { showStatus('browse-status', 'Add a remote API endpoint in Settings.'); return; }
    showStatus('browse-status', 'Loading…');
    try {
      const data = await api(loc ? `${shareRoute(loc.id)}/browse?path=${encodeURIComponent(loc.path)}` : '/v1/dirs');
      if (request !== generation) return;
      const items = loc ? data.entries : data.dirs;
      if (!Array.isArray(items) || (loc && (data.dir !== loc.id || data.path !== loc.path))) throw new Error('Invalid listing returned by the remote API');
      const rows = document.createDocumentFragment();
      for (const entry of items) {
        const row = element('tr');
        const name = element('td');
        const detail = element('td');
        if (!loc) {
          if (!entry || !validID(entry.id) || typeof entry.name !== 'string') continue;
          name.append(action(entry.name, () => browse({ id: entry.id, name: entry.name, path: '' })));
          detail.textContent = entry.latest_unknown ? 'Latest generation unknown' : `${Number(entry.replicas) || 0} replica(s)`;
        } else {
          if (!isEntry(entry, loc)) continue;
          if (entry.kind === 'folder') {
            name.append(action(entry.name, () => browse({ ...loc, path: entry.path })));
            detail.textContent = 'Folder';
          } else {
            const link = element('a', entry.name);
            link.href = fileURL(loc.id, entry.path);
            link.target = '_blank';
            link.rel = 'noopener';
            link.title = 'Download verified file';
            name.append(link);
            detail.textContent = Number.isSafeInteger(entry.size) ? `${entry.size.toLocaleString()} bytes` : 'File';
          }
        }
        detail.className = 'muted';
        if (name.firstChild.tagName === 'BUTTON') name.firstChild.className = 'text-button';
        row.append(name, detail);
        rows.append(row);
      }
      const empty = !rows.childElementCount;
      list.replaceChildren(rows);
      table.hidden = empty;
      mountButton.hidden = !loc;
      const warning = loc && (data.latest_unknown || data.degraded) ? 'Remote reports that this listing may be degraded or not the latest.' : '';
      showStatus('browse-status', empty ? `${loc ? 'This folder is empty.' : 'No directories found.'} ${warning}`.trim() : warning, Boolean(warning));
    } catch (err) {
      if (request === generation) showStatus('browse-status', err.message, true);
    }
  }

  async function mounts() {
    if (refreshingMounts || mutatingMounts) return;
    refreshingMounts = true;
    try {
      const data = await api('/ui/mounts');
      if (!Array.isArray(data.mounts)) throw new Error('Invalid mount list');
      if (mutatingMounts) return;
      const list = $('mount-list');
      const snapshot = JSON.stringify(data.mounts);
      // Preserve focus and open diagnostics on unchanged poll results.
      if (list.dataset.snapshot === snapshot) return;
      const rows = document.createDocumentFragment();
      for (const m of data.mounts) {
        const row = element('tr');
        const info = element('td');
        const actions = element('td');
        actions.className = 'row-actions';
        info.append(element('strong', m.mountpoint));
        const source = element('p', `${address(m.host, m.port)} · ${m.dir} /${m.path}`);
        source.className = 'muted';
        info.append(source);
        const states = { starting: 'Starting — awaiting mount confirmation', mounted: 'Mounted',
          stopping: 'Stopping — awaiting detach', stopped: 'Unmounted', failed: 'Failed' };
        const badge = element('span', states[m.status] || 'Unknown state');
        const tone = { starting: 'attention', mounted: 'good', stopping: 'attention', failed: 'error' };
        badge.className = `badge ${tone[m.status] || 'muted'}`;
        const state = element('p');
        state.append(badge);
        info.append(state);
        if (m.message) info.append(element('p', m.message));
        if (m.diagnostic) {
          const diag = element('details');
          diag.append(element('summary', 'Helper diagnostics'), element('pre', m.diagnostic));
          info.append(diag);
        }
        if (m.status === 'starting' || m.status === 'mounted') {
          actions.append(action(m.status === 'starting' ? 'Cancel' : 'Unmount', () => unmount(m.id)));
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
      showStatus('mount-status', err.message, true);
    } finally { refreshingMounts = false; }
  }

  async function unmount(id) {
    if (mutatingMounts) return;
    mutatingMounts = true;
    try {
      await api('/ui/unmount', { id });
      showStatus('mount-status', 'Stop requested. The mount list shows the outcome.');
    } catch (err) { showStatus('mount-status', err.message, true); }
    finally { mutatingMounts = false; void mounts(); }
  }

  for (const button of tabs) button.addEventListener('click', () => tab(button.dataset.tab));
  $('reload').addEventListener('click', () => browse(currentFolder));
  $('refresh-mounts').addEventListener('click', () => mounts());
  $('mount-location').addEventListener('click', () => {
    if (!currentFolder) return;
    selection = { ...currentFolder };
    $('selection').textContent = `Remote folder: ${selection.name} /${selection.path}`;
    $('mount-form').hidden = false;
    showStatus('mount-status', '');
    tab('mounts');
    $('mountpoint').focus();
  });

  startMount.addEventListener('submit', async event => {
    event.preventDefault();
    if (mutatingMounts || !selection) return;
    mutatingMounts = true;
    try {
      await api('/ui/mounts', { dir: selection.id, path: selection.path, mountpoint: $('mountpoint').value });
      showStatus('mount-status', 'Mount requested. Waiting for the helper to confirm success.');
      $('mount-form').hidden = true;
      $('mountpoint').value = '';
      selection = null;
    } catch (err) { showStatus('mount-status', err.message, true); }
    finally { mutatingMounts = false; void mounts(); }
  });

  config.addEventListener('submit', async event => {
    event.preventDefault();
    const submit = config.querySelector('button');
    if (!endpoint || submit.disabled) return;
    submit.disabled = true;
    try {
      endpointSet(await api('/ui/config', { host: $('host').value.trim(), port: $('port').value }));
      showStatus('config-status', 'Saved. Existing mounts keep the endpoint they started with.');
      selection = null;
      $('mount-form').hidden = true;
      tab('browse');
      void browse(null);
    } catch (err) { showStatus('config-status', err.message, true); }
    finally { submit.disabled = false; }
  });

  setInterval(() => { if (showingMounts && !document.hidden) void mounts(); }, 1000);
  api('/ui/config').then(result => {
    endpointSet(result);
    if (!result.port) tab('settings');
    void browse(null);
  }).catch(err => showStatus('browse-status', err.message, true));
})();
