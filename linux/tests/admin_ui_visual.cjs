/* Real Chromium visual/interaction pass. Run with Playwright available to Node:
 *   node linux/tests/admin_ui_visual.cjs /tmp/okdisk-ui
 * Pass --sharing-only or --bin-only to run a focused browser flow without screenshots.
 * Optionally set PLAYWRIGHT_MODULE and CHROMIUM_PATH for externally installed tools.
 * No browser fixture or dependency is shipped with the admin console. */
const assert = require('node:assert/strict');
const fs = require('node:fs/promises');
const http = require('node:http');
const os = require('node:os');
const path = require('node:path');
const {chromium} = require(process.env.PLAYWRIGHT_MODULE || 'playwright');

const dirsPath = '/admin/files/v1/dirs';
const root = path.join(__dirname, '../server/static');
const csp = "default-src 'none'; script-src 'self'; style-src 'self'; font-src 'self'; connect-src 'self'; img-src 'self'; form-action 'self'; frame-ancestors 'none'; base-uri 'none'";
const example = {id: 'sample', name: 'Studio archive', replicas: 2};
const candidate = 'cand-20261207T000001Z-abcdef01.db';
const studio = {
  dirs: [example, {id: 'second', name: 'Workshop', replicas: 1}],
  entries: {
    'Client projects': {kind: 'folder'}, 'Exports': {kind: 'folder'}, 'Reference': {kind: 'folder'},
    'Inventory.csv': {kind: 'file', bytes: Buffer.alloc(2458)}, 'Project notes.md': {kind: 'file', bytes: Buffer.alloc(1126)},
    'Storage map.pdf': {kind: 'file', bytes: Buffer.alloc(441310)}, 'Client projects/Brief.txt': {kind: 'file', bytes: Buffer.from('sample')},
  },
};
function fixture(bin = []) {
  let dirs = [...studio.dirs], trees = {sample: {...studio.entries}, second: {}}, serial = 0;
  let stores = [
    {id: '0123456789abcdef0123456789abcdef', path: '/mnt/replica-a', online: true},
    {id: 'fedcba9876543210fedcba9876543210', path: '/mnt/replica-b', online: true},
    {id: '0123456789abcdef0123456789abcd00', path: '/mnt/replica-c', online: false, reason: 'not_mounted'},
  ];
  const trashed_dirs = [{id: 'a'.repeat(32), name: 'Binned directory'}];
  const purged_dirs = [{id: 'b'.repeat(32), name: 'Purged directory', stores: [stores[0].id], state: 'ok'}];
  let config = {enabled: false, host: '127.0.0.1', port: 8771, allowed_hosts: [], max_upload_bytes: 1073741824};
  const jobs = [];
  const candidates = [];
  const calls = [];
  let error = false, insightsError = false;
  let share = {enabled: true, host: '127.0.0.1', port: 8773, writable: false, backend: 'native'};
  const serving = (backend) => ({running: true, host: share.host, port: share.port, writable: share.acl?.length ? share.acl.some((r) => r.access === 'rw') : share.writable, acl_rules: share.acl?.length || 0, backend, error: null});
  let shareStatus = serving('native');
  let switchFails = false, shareReadFails = false;
  const listener = () => ({config, status: config.enabled ? {running: true, host: config.host, port: config.port} : {running: false}});
  return {calls, hideActiveDirectories() { dirs = []; }, resetCatalog() { stores = []; dirs = []; }, failStatus() { error = true; }, failInsights() { insightsError = true; },
    failSwitch() { switchFails = true; }, failShareRead() { shareReadFails = true; },
    useLegacyShare() { delete share.backend; shareStatus = serving(undefined); },
    async handle(route) {
    const req = route.request();
    assert.equal(req.headers()['x-okdisk-admin'], '1');
    const url = new URL(req.url());
    const routePath = url.pathname;
    const method = req.method();
    const data = req.headers()['content-type'] === 'application/json' && req.postDataJSON();
    const bytes = req.postDataBuffer() || Buffer.alloc(0);
    calls.push({method, path: routePath, data, bytes});
    const json = (obj, status = 200) => route.fulfill({status, json: obj});
    const missing = () => json({error: 'not_found', message: 'Not found on this service.'}, 404);
    if (routePath === '/api/status') {
      if (error) { error = false; return json({error: 'unavailable', message: 'Service unavailable.'}, 503); }
      return json({service: {cli: '/usr/bin/okdiskctl', cli_available: true, state: '/var/lib/okdisk/state', service_dir: '/var/lib/okdisk/service', listener: listener().status}, core: {initialized: true, stores, trashed_dirs, purged_dirs, dirs: dirs.map((d) => ({...d, stores_online: d.replicas, state: 'ok', writable: true}))}});
    }
    if (routePath === '/api/insights') {
      if (insightsError) { insightsError = false; return json({error: 'unavailable', message: 'Insights unavailable.'}, 503); }
      const dirStats = dirs.map((d, idx) => {
        const tree = trees[d.id] || {};
        const files = Object.entries(tree).filter(([, e]) => e.kind === 'file');
        const sizeBytes = files.reduce((s, [, e]) => s + (e.bytes?.length || 0), 0);
        const topMap = new Map();
        for (const [k, e] of files) {
          const slash = k.indexOf('/');
          const name = slash >= 0 ? k.slice(0, slash) : k;
          const kind = slash >= 0 ? 'folder' : 'file';
          const cur = topMap.get(`${kind}:${name}`) || {name, kind, size_bytes: 0, file_count: 0};
          cur.size_bytes += e.bytes?.length || 0;
          cur.file_count += 1;
          topMap.set(`${kind}:${name}`, cur);
        }
        const assigned = stores.slice(0, Math.min(d.replicas || 1, stores.length)).map((st) => st.id);
        return {
          id: d.id, name: d.name, replicas: d.replicas || 1, state: 'ok',
          size_bytes: sizeBytes, replicated_bytes: sizeBytes * (d.replicas || 1), file_count: files.length,
          stores: assigned, stores_online: assigned.filter((sid) => stores.find((st) => st.id === sid)?.online).length,
          trash_bytes: 0, trash_file_count: 0,
          top_entries: [...topMap.values()].sort((a, b) => b.size_bytes - a.size_bytes),
          largest_files: files.map(([k, e]) => ({path: k, size_bytes: e.bytes?.length || 0})).sort((a, b) => b.size_bytes - a.size_bytes).slice(0, 10),
        };
      }).sort((a, b) => b.size_bytes - a.size_bytes);
      const storeStats = stores.map((st, idx) => {
        const sdirs = dirStats.filter((d) => d.stores.includes(st.id));
        const live = sdirs.reduce((sum, d) => sum + d.size_bytes, 0);
        const trash = st.online ? (idx === 0 ? 90000000 : 45000000) : 0;
        const other = st.online ? (idx === 0 ? 520000000 : 210000000) : 0;
        const used = live + trash + other;
        return {
          ...st, fs_dev: idx + 1, writable: st.online,
          ...(st.online ? {total_bytes: 1000000000, used_bytes: used, free_bytes: 1000000000 - used, available_bytes: 980000000 - used} : {}),
          dir_count: sdirs.length, live_bytes: live, unique_live_bytes: live,
          file_count: sdirs.reduce((sum, d) => sum + d.file_count, 0),
          trash_bytes: trash, trash_file_count: trash ? 4 : 0,
          dirs: sdirs.map((d) => ({id: d.id, name: d.name, replicas: d.replicas, state: d.state, size_bytes: d.size_bytes, file_count: d.file_count})),
        };
      });
      const largestFiles = dirStats.flatMap((d) => d.largest_files.map((f) => ({dir_id: d.id, dir_name: d.name, path: f.path, size_bytes: f.size_bytes}))).sort((a, b) => b.size_bytes - a.size_bytes).slice(0, 20);
      return json({
        core: {
          initialized: true, catalog_id: '0'.repeat(32), kind: 'authoritative',
          stores: storeStats, dirs: dirStats, largest_files: largestFiles,
          summary: {
            total_live_bytes: dirStats.reduce((s, d) => s + d.size_bytes, 0),
            total_replicated_bytes: dirStats.reduce((s, d) => s + d.replicated_bytes, 0),
            total_live_files: dirStats.reduce((s, d) => s + d.file_count, 0),
            total_trash_bytes: 0, total_trash_files: 0,
            dir_count: dirStats.length, store_count: stores.length,
            stores_online: stores.filter((s) => s.online).length,
          },
        },
      });
    }
    if (routePath === '/api/stores') { stores.push({id: 'store-new', path: data.path, online: true}); return json({id: 'store-new'}); }
    if (routePath === '/api/stores/remove') {
      assert.equal(method, 'POST');
      assert.equal(data.confirm, true);
      const i = stores.findIndex((s) => s.id === data.id);
      if (i < 0) return missing();
      if (stores[i].path === '/mnt/replica-a') return json({error: 'conflict', message: 'Rebalance assigned replicas first.'}, 409);
      stores.splice(i, 1);
      return json({ok: true, id: data.id});
    }
    if (routePath === '/api/listener') {
      if (method === 'PUT') {
        assert.deepEqual(Object.keys(data).sort(), ['allowed_hosts', 'enabled', 'host', 'max_upload_bytes', 'port']);
        config = data;
      }
      return json(listener());
    }
    if (routePath === '/api/share') {
      if (method === 'GET' && shareReadFails) {
        shareReadFails = false;
        return json({error: 'unavailable', message: 'Share status unavailable.'}, 503);
      }
      if (method === 'PUT') {
        const allowed = new Set([...Object.keys(share), 'acl']);
        for (const k of Object.keys(data)) assert(allowed.has(k), `Unexpected share key: ${k}`);
        if (switchFails) {
          switchFails = false;
          shareStatus = {running: false, backend: null, error: 'Could not restart WebDAV.'};
          return json({error: 'start_failed', message: shareStatus.error}, 409);
        }
        share = data;
        if (Array.isArray(share.acl) && !share.acl.length) delete share.acl;
        // The listener can be serving a different engine than the configured one.
        shareStatus = serving(Object.hasOwn(share, 'backend') ? 'native' : undefined);
      } else assert.equal(method, 'GET');
      return json({config: share, status: shareStatus});
    }
    if (routePath === '/api/jobs') return json({jobs, running: null});
    if (routePath.startsWith('/api/jobs/')) return json(jobs.find((job) => `/api/jobs/${job.id}` === routePath));
    if (routePath === '/api/recovery/candidates') return json({candidates});
    if (routePath === '/api/recovery/discard') { candidates.splice(0, candidates.length); return json({ok: true}); }
    const kinds = {'/api/check': 'check', '/api/repair': 'repair', '/api/rebalance': 'rebalance', '/api/cleanup/plan': 'cleanup-plan', '/api/cleanup/apply': 'cleanup-apply', '/api/recovery/rebuild': 'rebuild', '/api/recovery/promote': 'promote'};
    if (kinds[routePath]) {
      const kind = kinds[routePath];
      const result = kind === 'cleanup-plan' ? {plan_id: 'a'.repeat(32), items: [{path: 'example'}]} : {ok: true};
      if (kind === 'rebuild') candidates.push({name: candidate, size: 512, modified: '2026-12-07T00:00:01Z'});
      const job = {id: `job-${++serial}`, kind, state: 'succeeded', started_at: 1796608800, params: data, result};
      jobs.unshift(job);
      return json({...job, state: 'running'}, 202);
    }
    if (routePath === '/admin/bin') return json({items: bin});
    const binBrowse = routePath.match(/^\/admin\/bin\/([0-9a-f]{32})\/browse$/);
    if (binBrowse) {
      const item = bin.find((entry) => entry.id === binBrowse[1]);
      if (!item || item.kind !== 'folder') return missing();
      const path = url.searchParams.get('path') || '';
      const parent = path ? `${item.path}/${path}` : item.path;
      if (item.payload[parent]?.kind !== 'folder') return missing();
      const entries = Object.entries(item.payload).filter(([key]) => key.split('/').slice(0, -1).join('/') === parent)
        .map(([key, entry]) => ({name: key.split('/').at(-1), path: key.slice(item.path.length + 1), kind: entry.kind, size: entry.bytes?.length}));
      return json({...item, path, original_path: item.path, entries});
    }
    if (routePath === '/admin/bin/purge') {
      assert.equal(method, 'POST');
      assert.equal(data.confirm, true);
      if (!bin.some((item) => item.id === data.id)) return missing();
      bin = bin.filter((item) => item.id !== data.id);
      return json({ok: true});
    }
    if (routePath === '/admin/bin/empty') {
      assert.equal(method, 'POST');
      assert.equal(data.confirm, true);
      const purged = bin.length;
      bin = [];
      return json({ok: true, purged});
    }
    if (routePath === '/admin/bin/restore') {
      const item = bin.find((i) => i.id === data.id);
      if (!item) return missing();
      Object.assign(trees[item.dir], item.payload);
      bin = bin.filter((i) => i !== item);
      return json({ok: true});
    }
    if (routePath === dirsPath) {
      if (method === 'POST') {
        const id = `dir-${++serial}`;
        dirs.push({id, ...data}); trees[id] = {};
        return json({id}, 201);
      }
      return json({dirs});
    }
    if (routePath.startsWith(`${dirsPath}/`)) {
      const [id, sub, ...segments] = routePath.slice(dirsPath.length + 1).split('/').map(decodeURIComponent);
      const dir = dirs.find((d) => d.id === id);
      const tree = trees[id];
      if (!dir || !tree) return missing();
      const group = (p) => Object.keys(tree).filter((key) => key === p || key.startsWith(`${p}/`));
      const remove = (p) => {
        const deleted = group(p);
        const payload = Object.fromEntries(deleted.map((key) => [key, tree[key]]));
        if (tree[p].kind === 'folder') {
          const nested = bin.filter((item) => item.dir === id && item.path.startsWith(`${p}/`));
          for (const item of nested) Object.assign(payload, item.payload);
          bin = bin.filter((item) => !nested.includes(item));
        }
        bin.push({id: (++serial).toString(16).padStart(32, '0'), dir: id, dir_name: dir.name, path: p, kind: tree[p].kind, payload});
        deleted.forEach((key) => delete tree[key]);
        return json({ok: true});
      };
      if (!sub && method === 'PATCH') { Object.assign(dir, data); return json({ok: true}); }
      if (!sub && method === 'DELETE') { dirs = dirs.filter((d) => d !== dir); delete trees[id]; return json({ok: true}); }
      if (sub === 'browse') {
        const p = url.searchParams.get('path');
        if (p && !tree[p]) return missing();
        return json({entries: Object.entries(tree).filter(([key]) => (key.split('/').slice(0, -1).join('/') === p)).map(([key, entry]) => ({name: key.split('/').at(-1), path: key, kind: entry.kind, size: entry.bytes?.length}))});
      }
      if (sub === 'folders' && method === 'POST') { tree[data.path] = {kind: 'folder'}; return json({ok: true}); }
      if (sub === 'folders' && method === 'PATCH') {
        group(data.path).forEach((key) => { tree[data.new_path + key.slice(data.path.length)] = tree[key]; delete tree[key]; });
        return json({ok: true});
      }
      if (sub === 'folders' && method === 'DELETE') return remove(data.path);
      if (sub === 'files') {
        const p = segments.join('/');
        if (method === 'PUT') {
          assert.equal(req.headers()['content-type'], 'application/octet-stream');
          tree[p] = {kind: 'file', bytes}; return json({ok: true});
        }
        if (method === 'DELETE') return remove(p);
        if (!tree[p]) return missing();
        return route.fulfill({contentType: 'application/octet-stream', body: tree[p].bytes});
      }
    }
    throw new Error(`Unexpected fixture request: ${method} ${routePath}`);
  }};
}

async function main() {
  const sharingOnly = process.argv.includes('--sharing-only');
  const binOnly = process.argv.includes('--bin-only');
  const rebalanceOnly = process.argv.includes('--rebalance-only');
  const out = sharingOnly || binOnly || rebalanceOnly ? null : process.argv[2] || await fs.mkdtemp(path.join(os.tmpdir(), 'okdisk-ui-'));
  if (out) await fs.mkdir(out, {recursive: true});
  const staticFiles = {'/': ['index.html', 'text/html; charset=utf-8'], '/static/app.css': ['app.css', 'text/css; charset=utf-8'], '/static/app.js': ['app.js', 'text/javascript; charset=utf-8'], '/static/browser.js': ['browser.js', 'text/javascript; charset=utf-8'], '/static/jetbrains-mono.woff2': ['jetbrains-mono.woff2', 'font/woff2']};
  const server = http.createServer(async (req, res) => {
    const file = staticFiles[req.url];
    if (!file) { res.writeHead(404).end(); return; }
    res.writeHead(200, {'Content-Type': file[1], 'Content-Security-Policy': csp});
    res.end(await fs.readFile(path.join(root, file[0])));
  });
  await new Promise((resolve) => server.listen(0, '127.0.0.1', resolve));
  const origin = `http://127.0.0.1:${server.address().port}`;
  let browser;
  try {
    browser = await chromium.launch({executablePath: process.env.CHROMIUM_PATH, env: {...process.env, LANG: "C.UTF-8", LC_ALL: "C.UTF-8"}});
    const errors = [];
    async function session(viewport, touch = false, state = fixture()) {
      const p = await browser.newPage({viewport, hasTouch: touch, isMobile: touch, deviceScaleFactor: 1, locale: 'en-US', timezoneId: 'UTC', reducedMotion: 'reduce'});
      p.setDefaultTimeout(5000);
      p.on('pageerror', (e) => errors.push(e));
      p.on('console', (m) => { if (m.type() === 'error' && /Content Security Policy/.test(m.text())) errors.push(new Error(m.text())); });
      await p.route('**/*', async (route) => {
        try {
          const url = new URL(route.request().url());
          assert.equal(url.origin, origin, 'UI must not request remote resources');
          if (staticFiles[url.pathname]) await route.continue();
          else await state.handle(route);
        } catch (e) { errors.push(e); await route.abort(); }
      });
      return [p, state];
    }
    const go = (p, section) => p.getByRole('navigation', {name: 'Workspace'}).getByRole('link', {name: section, exact: true}).click();
    const press = (p, name) => p.getByRole('button', {name, exact: true}).click();
    const shown = (p, text) => p.getByText(text, {exact: true}).filter({visible: true}).waitFor({state: 'visible'});
    const g = (p) => p.getByRole('dialog');
    async function submit(p, label) { await g(p).getByRole('button', {name: label, exact: true}).click(); await g(p).waitFor({state: 'hidden'}); }
    async function noOverflow(p) {
      assert.equal(await p.evaluate(() => document.documentElement.scrollWidth === window.innerWidth), true, `Page overflow at ${p.viewportSize().width}px on ${p.url()}`);
    }
    async function shot(p, name, fullPage = false) {
      await noOverflow(p);
      await p.screenshot({path: path.join(out, `${name}.png`), animations: 'disabled', fullPage});
    }

    if (!sharingOnly && !binOnly) {
      const [p, state] = await session({width: 1440, height: 900});
      const options = p.locator('#rebalance-form select[name=dir] option');
      await p.goto(`${origin}/#maintenance`);
      await options.filter({hasText: example.name}).waitFor({state: 'attached'});
      assert.deepEqual(await options.allTextContents(), ['Select directory', example.name, 'Workshop']);
      assert.deepEqual(await p.locator('#repair-form select option').allTextContents(), [
        'Select directory', example.name, 'Workshop', 'Binned directory · In Recycle Bin', 'Purged directory · Deleted history (bbbbbbbb)',
      ]);
      assert.equal(await p.locator('#rebalance-form button').isEnabled(), true);
      state.hideActiveDirectories();
      await p.reload();
      await options.first().filter({hasText: 'No active directories available'}).waitFor({state: 'attached'});
      assert.equal(await options.count(), 1);
      assert.equal(await p.locator('#rebalance-form button').isDisabled(), true);
      await p.close();
      assert.equal(errors.length, 0, errors.map(String).join('\n'));
      console.log('Rebalance: Chromium active-only directory picker passed.');
      if (rebalanceOnly) return;
    }

    if (!sharingOnly) {
      const folder = {id: 'a'.repeat(32), dir: 'sample', dir_name: example.name, path: 'Old folder', kind: 'folder', deleted_generation: 8, deleted_at: 1796608800,
        payload: {'Old folder': {kind: 'folder'}, 'Old folder/Note.txt': {kind: 'file', bytes: Buffer.from('draft')}}};
      const file = {id: 'b'.repeat(32), dir: 'sample', dir_name: example.name, path: 'Old file.txt', kind: 'file', deleted_generation: 5, deleted_at: 1796608800};
      const older = {...file, id: 'c'.repeat(32), deleted_generation: 3};
      const [p, f] = await session({width: 390, height: 844}, true, fixture([folder, file, older]));
      await p.goto(`${origin}/#files/bin`);
      await shown(p, folder.path);
      await noOverflow(p);
      const binLayoutOk = await p.evaluate(() => {
        const card = document.querySelector('#bin').getBoundingClientRect();
        const ths = [...document.querySelectorAll('#bin-entries th')];
        const btns = [...document.querySelectorAll('#bin-entries button')];
        return ths.length === 2 && ths.every((t) => t.getBoundingClientRect().height < 60) &&
          btns.length > 0 && btns.every((b) => {
            const r = b.getBoundingClientRect();
            return r.width >= 60 && r.height <= 64 && r.right <= card.right + 1;
          });
      });
      assert(binLayoutOk, 'Recycle bin headers and action buttons must stay within the card without vertical character wrapping');
      await p.getByRole('row').filter({hasText: 'Generation 3'}).getByRole('button', {name: `Delete permanently: ${file.path}`}).click();
      assert.match(await p.locator('#action-description').textContent(), /Studio archive · Deleted .* · Generation 3/);
      assert.equal(await p.evaluate(() => document.activeElement.textContent), 'Cancel');
      await press(p, 'Cancel');
      assert.equal(f.calls.filter((c) => c.method === 'POST').length, 0);
      await p.getByRole('link', {name: folder.path, exact: true}).click();
      await shown(p, 'Note.txt');
      await press(p, `Delete permanently: ${folder.path}`);
      await submit(p, 'Delete permanently');
      await p.getByRole('row').filter({hasText: 'Generation 5'}).waitFor({state: 'visible'});
      assert.equal(new URL(p.url()).hash, '#files/bin');
      await press(p, 'Empty Recycle Bin');
      await press(p, 'Cancel');
      assert.deepEqual(f.calls.filter((c) => c.method === 'POST').map((c) => [c.path, c.data]), [
        ['/admin/bin/purge', {id: folder.id, confirm: true}],
      ]);
      await press(p, 'Empty Recycle Bin');
      await submit(p, 'Empty Recycle Bin');
      await shown(p, 'Recycle bin is empty');
      assert.equal(await p.getByRole('button', {name: 'Empty Recycle Bin', exact: true}).isDisabled(), true);
      assert.deepEqual(f.calls.filter((c) => c.method === 'POST').at(-1).data, {confirm: true});
      await p.close();
      assert.equal(errors.length, 0, errors.map(String).join('\n'));
      console.log('Recycle bin: Chromium confirmation, permanent deletion, and empty passed.');
      if (binOnly) return;
    }

    const [sharing, shareState] = await session({width: 390, height: 844});
    await sharing.goto(origin);
    const sharingLink = sharing.getByRole('link', {name: 'Sharing', exact: true});
    const shareStatus = sharing.locator('#share-status');
    const statusText = (text) => shareStatus.filter({hasText: text}).waitFor({state: 'visible'});
    const saveShare = sharing.locator('#share-form').getByRole('button', {name: 'Save settings'});
    const shareCalls = () => shareState.calls.filter((c) => c.path === '/api/share');
    await sharingLink.focus();
    await sharing.keyboard.press('Enter');
    await statusText('http://127.0.0.1:8773/ · read-only');
    assert.deepEqual(shareCalls().map((c) => c.method), ['GET']);
    await sharing.locator('#share-form [name=port]').fill('8888');
    await saveShare.click();
    await statusText('http://127.0.0.1:8888/');
    assert.deepEqual(shareCalls().at(-1).data, {enabled: true, host: '127.0.0.1', port: 8888, writable: false, backend: 'native'});
    await noOverflow(sharing);
    await sharing.close();
    assert.equal(errors.length, 0, errors.map(String).join('\n'));
    console.log('Sharing: Chromium flow and GET/PUT passed.');
    if (sharingOnly) return;

    const [desktop, state] = await session({width: 1440, height: 900});
    await desktop.goto(origin);
    await shown(desktop, 'Directory sizes by assigned stores');
    await shown(desktop, 'Store status & capacity');
    assert.deepEqual(state.calls.map((c) => c.path), ['/api/insights']);
    const nav = desktop.getByRole('navigation', {name: 'Workspace'});
    assert.deepEqual(await nav.getByRole('link').allTextContents(), ['Insights', 'Stores', 'Files', 'Maintenance', 'API', 'Sharing', 'Logs']);
    const legacyInsights = desktop.waitForResponse((res) => new URL(res.url()).pathname === '/api/insights' && res.status() === 200);
    await desktop.goto(`${origin}/#status`);
    await legacyInsights;
    await shown(desktop, 'Directory sizes by assigned stores');
    assert.equal(await nav.getByRole('link', {name: 'Insights', exact: true}).getAttribute('aria-current'), 'page');
    assert.equal(state.calls.some((c) => c.path === '/api/status'), false, 'Default and legacy #status routes must open Insights without requesting /api/status');
    assert.equal(await desktop.getByRole('heading', {name: 'Biggest items'}).count(), 0, 'Biggest items must not appear on main Insights page');
    const centerBefore = await desktop.locator('.donut-center').textContent();
    const inspectHeightBefore = await desktop.locator('.donut-inspect').evaluate((n) => n.getBoundingClientRect().height);
    await desktop.locator('.insight-row').first().hover();
    assert.equal(await desktop.locator('.donut-center').textContent(), centerBefore, 'Donut center text must stay intact on hover');
    assert.equal(await desktop.locator('.donut-inspect').evaluate((n) => n.getBoundingClientRect().height), inspectHeightBefore, 'Donut inspect box must not change height on hover');
    assert.match(await desktop.locator('.donut-inspect').textContent(), /Studio archive/);
    // Verify offline store error styling is reddish (.error / .is-error).
    const offlineCard = desktop.locator('.store-insight-card').filter({hasText: 'replica-c'});
    assert.equal(await offlineCard.locator('.badge.error').count(), 1, 'Offline store badge must use error (reddish) tone');
    assert.equal(await offlineCard.locator('.store-offline-note.is-error').count(), 1, 'Offline store message must use error (reddish) styling');
    // Verify single thick clickable store bar ordering, details on click, and deterministic colors.
    const storeACard = desktop.locator('.store-insight-card').filter({hasText: 'replica-a'});
    const storeBCard = desktop.locator('.store-insight-card').filter({hasText: 'replica-b'});
    const segKindsA = await storeACard.locator('.store-bar-seg').evaluateAll((els) => els.map((e) => e.dataset.segKind));
    assert.deepEqual(segKindsA, ['other', 'bin', 'dir', 'free'], 'Store bar segments must be ordered biggest to smallest followed by free');
    const dirColorA = await storeACard.locator('.store-bar-seg[data-seg-id="dir:sample"]').evaluate((e) => getComputedStyle(e).backgroundColor);
    const dirColorB = await storeBCard.locator('.store-bar-seg[data-seg-id="dir:sample"]').evaluate((e) => getComputedStyle(e).backgroundColor);
    assert.equal(dirColorA, dirColorB, 'Same directory must keep identical color across stores');
    const binColorA = await storeACard.locator('.store-bar-seg[data-seg-kind="bin"]').evaluate((e) => getComputedStyle(e).backgroundColor);
    const binColorB = await storeBCard.locator('.store-bar-seg[data-seg-kind="bin"]').evaluate((e) => getComputedStyle(e).backgroundColor);
    assert.equal(binColorA, binColorB, 'Recycle bin must always use the same color');
    assert.notEqual(dirColorA, binColorA, 'Directory color must not collide with recycle bin color');
    await storeACard.locator('.store-bar-seg[data-seg-id="dir:sample"]').click();
    assert.match(await storeACard.locator('.store-seg-detail').textContent(), /Studio archive/);
    assert.match(await storeACard.locator('.store-seg-detail').textContent(), /Inspect directory/);
    await storeBCard.locator('.store-bar-seg[data-seg-kind="bin"]').click();
    assert.match(await storeBCard.locator('.store-seg-detail').textContent(), /Recycle bin/);
    await shot(desktop, 'insights-desktop', true);
    // Reload and verify deterministic directory & recycle bin colors persist.
    await desktop.reload();
    await shown(desktop, 'Store status & capacity');
    const dirColorAfterReload = await desktop.locator('.store-insight-card').filter({hasText: 'replica-a'}).locator('.store-bar-seg[data-seg-id="dir:sample"]').evaluate((e) => getComputedStyle(e).backgroundColor);
    assert.equal(dirColorAfterReload, dirColorA, 'Directory color must stay identical after reload');
    await desktop.locator('.insight-slice').first().click();
    await shown(desktop, 'Inside “Studio archive”');
    await shown(desktop, 'Storage map.pdf');
    await press(desktop, 'All directories');
    await shown(desktop, 'Directory sizes by assigned stores');
    await nav.getByRole('link', {name: 'Stores'}).focus();
    await desktop.keyboard.press('Enter');
    await shown(desktop, '/mnt/replica-c');
    assert.equal(await desktop.evaluate(() => document.activeElement.id), 'stores-title');
    await press(desktop, 'Register store');
    assert.equal(await desktop.evaluate(() => document.activeElement.name), 'path');
    await desktop.keyboard.press('Escape');
    await g(desktop).waitFor({state: 'hidden'});
    assert.equal(await desktop.evaluate(() => document.activeElement.id), 'register-store');
    await press(desktop, 'Register store');
    await g(desktop).getByLabel('Store path').fill('/mnt/demo-replica');
    await submit(desktop, 'Register store');
    await shown(desktop, '/mnt/demo-replica');
    const removalCalls = () => state.calls.filter((c) => c.path === '/api/stores/remove');
    await press(desktop, 'Remove store /mnt/replica-c');
    await shown(desktop, 'Remove “/mnt/replica-c” from this catalog? Files on the disk will not be erased.');
    assert.equal(await desktop.evaluate(() => document.activeElement.id), 'action-cancel');
    await g(desktop).getByRole('button', {name: 'Cancel'}).click();
    await g(desktop).waitFor({state: 'hidden'});
    assert.equal(removalCalls().length, 0);
    await shown(desktop, '/mnt/replica-c');
    await press(desktop, 'Remove store /mnt/replica-a');
    await g(desktop).getByRole('button', {name: 'Remove store', exact: true}).click();
    await shown(desktop, 'Rebalance assigned replicas first.');
    await g(desktop).getByRole('button', {name: 'Cancel'}).click();
    await shown(desktop, '/mnt/replica-a');
    await press(desktop, 'Remove store /mnt/replica-c');
    await submit(desktop, 'Remove store');
    await shown(desktop, 'Store removed.');
    await desktop.getByText('/mnt/replica-c', {exact: true}).waitFor({state: 'detached'});
    assert.deepEqual(removalCalls().at(-1).data, {id: '0123456789abcdef0123456789abcd00', confirm: true});
    await go(desktop, 'Files');
    await shown(desktop, 'Inventory.csv');
    await shot(desktop, 'files-desktop');
    await press(desktop, 'Client projects');
    await shown(desktop, 'Brief.txt');
    assert.equal(await desktop.evaluate(() => document.activeElement.textContent), 'Client projects');
    await press(desktop, 'New folder');
    await g(desktop).getByLabel('Folder name').fill('2026 # work');
    await submit(desktop, 'Create folder');
    await shown(desktop, '2026 # work');
    await press(desktop, 'Rename 2026 # work');
    await g(desktop).getByLabel('Folder name').fill('Final & notes');
    await submit(desktop, 'Rename folder');
    await press(desktop, 'Final & notes');
    await shown(desktop, 'This folder is empty');
    await press(desktop, 'New file');
    await g(desktop).getByLabel('File name').fill('Café #1.txt');
    await submit(desktop, 'Create file');
    await shown(desktop, '0 B');
    assert(state.calls.some((c) => c.method === 'PUT' && c.path.endsWith('Client%20projects/Final%20%26%20notes/Caf%C3%A9%20%231.txt') && c.bytes.length === 0));
    await press(desktop, 'Upload');
    await g(desktop).getByLabel('File to upload').setInputFiles({name: 'Café #1.txt', mimeType: 'text/plain', buffer: Buffer.from('raw bytes')});
    await g(desktop).getByRole('button', {name: 'Upload file'}).click();
    await g(desktop).getByRole('alert').waitFor();
    await g(desktop).getByLabel('Replace an existing file with the same name').check();
    await submit(desktop, 'Upload file');
    await shown(desktop, '9 B');
    const download = desktop.waitForEvent('download');
    await press(desktop, 'Download Café #1.txt');
    const downloaded = await download;
    assert.equal(downloaded.suggestedFilename(), 'Café #1.txt');
    assert.equal(await fs.readFile(await downloaded.path(), 'utf8'), 'raw bytes');
    await press(desktop, 'Delete Café #1.txt');
    assert.equal(await desktop.evaluate(() => document.activeElement.textContent), 'Cancel');
    await submit(desktop, 'Delete file');
    await shown(desktop, 'This folder is empty');
    await desktop.getByRole('navigation', {name: 'Folder path'}).getByRole('button', {name: 'Client projects'}).click();
    await press(desktop, 'Delete Final & notes');
    await submit(desktop, 'Delete folder');
    const [directBin] = await session({width: 390, height: 844}, true, state);
    await directBin.goto(`${origin}/#files/bin`); // No directory inventory has been loaded.
    await shown(directBin, 'Client projects/Final & notes');
    const bin = directBin.getByRole('table', {name: 'Deleted items'});
    assert.equal(await bin.getByText(/Studio archive ·/).count(), 1);
    await directBin.close();
    await desktop.getByRole('link', {name: 'Recycle bin'}).click();
    await shown(desktop, 'Client projects/Final & notes');
    await press(desktop, 'Restore Client projects/Final & notes');
    await submit(desktop, 'Restore item');
    await press(desktop, 'Restore Client projects/Final & notes/Café #1.txt');
    await submit(desktop, 'Restore item');
    await shown(desktop, 'Recycle bin is empty');
    await desktop.goBack();
    await shown(desktop, 'Brief.txt');
    await press(desktop, 'New directory');
    await g(desktop).getByLabel('Directory name').fill('Samples');
    await submit(desktop, 'Create directory');
    await shown(desktop, 'This folder is empty');
    assert.equal(await desktop.locator('#file-dir option:checked').textContent(), 'Samples');
    await press(desktop, 'Rename directory');
    await g(desktop).getByLabel('Directory name').fill('Samples updated');
    await submit(desktop, 'Rename directory');
    await desktop.locator('#file-dir option:checked').filter({hasText: 'Samples updated'}).waitFor({state: 'attached'});
    await press(desktop, 'Delete directory');
    await submit(desktop, 'Delete directory');
    await shown(desktop, 'Inventory.csv');

    await go(desktop, 'Maintenance');
    await press(desktop, 'Run check');
    await shown(desktop, 'Check finished.');
    await desktop.locator('#repair-form select').selectOption(example.id);
    await press(desktop, 'Repair');
    await shown(desktop, 'Repair finished.');
    await desktop.locator('#rebalance-form select[name=dir]').selectOption(example.id);
    await desktop.locator('#rebalance-form select[name=old_store]').selectOption({index: 1});
    await desktop.locator('#rebalance-form select[name=new_store]').selectOption({index: 2});
    await press(desktop, 'Rebalance');
    await submit(desktop, 'Rebalance');
    await shown(desktop, 'Rebalance finished.');
    await press(desktop, 'Generate plan');
    await desktop.getByLabel('I reviewed this plan.').check();
    await press(desktop, 'Apply cleanup');
    await submit(desktop, 'Apply cleanup');
    await shown(desktop, 'Cleanup apply finished.');
    await desktop.getByText('Catalog recovery', {exact: true}).click();
    await desktop.getByLabel('Store paths (one absolute path per line)').fill('/mnt/replica-a\n/mnt/replica-b');
    await press(desktop, 'Build candidate');
    await desktop.getByRole('combobox', {name: 'Candidate', exact: true}).selectOption(candidate);
    await desktop.getByLabel('Type PROMOTE to confirm').fill('PROMOTE');
    await press(desktop, 'Promote');
    await submit(desktop, 'Promote candidate');
    await shown(desktop, 'Promote finished.');
    await press(desktop, 'Discard');
    await submit(desktop, 'Discard candidate');
    await shown(desktop, 'No recovery candidates yet.');
    await go(desktop, 'Logs');
    const checkRow = desktop.locator('#jobs-table .job-row').filter({hasText: 'Consistency check'}).first();
    await checkRow.focus();
    await desktop.keyboard.press('Enter');
    assert.equal(await checkRow.getAttribute('aria-expanded'), 'true');
    const checkBody = desktop.locator(`#${await checkRow.getAttribute('aria-controls')}`);
    assert.equal(await checkBody.isVisible(), true);
    assert.match(await checkBody.textContent(), /"kind": "check"/);
    await go(desktop, 'API');
    const apiForm = desktop.locator('#listener-form');
    await apiForm.getByLabel('Enable user API').check();
    await apiForm.getByLabel('IP address').fill('192.0.2.20');
    await apiForm.getByLabel('Port', {exact: true}).fill('8800');
    await press(desktop, 'Save settings');
    await shown(desktop, '192.0.2.20:8800');
    await noOverflow(desktop);
    await desktop.close();

    const [mobile] = await session({width: 390, height: 844}, true);
    await mobile.goto(`${origin}/#insights`);
    await shown(mobile, 'Store status & capacity');
    await mobile.locator('.store-insight-card').first().locator('.store-bar-seg[data-seg-id="dir:sample"]').click();
    await shot(mobile, 'insights-mobile', true);
    await mobile.goto(`${origin}/#files`);
    await shown(mobile, 'Inventory.csv');
    const navFits = await mobile.locator('.navigation a').evaluateAll((items) => items.every((item) => {
      const r = document.createRange();
      r.selectNode(item.lastChild);
      const text = r.getBoundingClientRect(), frame = item.getBoundingClientRect();
      return text.left >= frame.left && text.right <= frame.right;
    }));
    assert(navFits, 'Mobile nav labels should not stray into adjacent tabs');
    await shot(mobile, 'files-mobile');
    await press(mobile, 'Delete Client projects');
    await shot(mobile, 'dialog-mobile');
    await mobile.keyboard.press('Escape');
    await g(mobile).waitFor({state: 'hidden'});
    await go(mobile, 'Maintenance');
    await noOverflow(mobile);
    await mobile.getByText('Catalog recovery', {exact: true}).click();
    await shown(mobile, 'No recovery candidates yet.');
    await noOverflow(mobile);
    await mobile.close();

    const [small] = await session({width: 320, height: 740}, true);
    await small.goto(`${origin}/#files`);
    await shown(small, 'Inventory.csv');
    await noOverflow(small);
    await small.close();

    const [narrow, emptyState] = await session({width: 320, height: 740}, true);
    emptyState.resetCatalog();
    emptyState.failInsights();
    await narrow.goto(origin);
    await shown(narrow, 'Insights unavailable');
    await press(narrow, 'Try again');
    await shown(narrow, 'Start by registering a store');
    await shot(narrow, 'insights-empty-mobile', true);
    emptyState.failStatus();
    await go(narrow, 'Stores');
    await shown(narrow, 'Store inventory unavailable');
    await press(narrow, 'Try again');
    await shown(narrow, 'No stores registered');
    await go(narrow, 'Files');
    await shown(narrow, 'No directories yet');
    await noOverflow(narrow);
    assert.equal(errors.length, 0, errors.map(String).join('\n'));
    console.log(`Chromium ${browser.version()}: desktop 1440×900; touch mobile 390×844 and 320×740. Contract, keyboard, errors, and overflow passed. Screenshots: ${out}`);
  } finally {
    if (browser) await browser.close();
    server.close();
  }
}
main().catch((e) => { console.error(e); process.exitCode = 1; });
