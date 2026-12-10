/* Real Chromium visual/interaction pass. Run with Playwright available to Node:
 *   node linux/tests/admin_ui_visual.cjs /tmp/okdisk-ui
 * Pass --sharing-only or --bin-only to run a focused browser flow without screenshots, or
 * --shared-only (with an output directory) for the shared directory flows and their screenshots.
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
// Shared directories (pools) for the fixture: ids, stores on distinct and on shared filesystems,
// and four shared directories in the states the admin can meet.
const SA = '0123456789abcdef0123456789abcdef', SB = 'fedcba9876543210fedcba9876543210', SC = '0123456789abcdef0123456789abcd00';
const SD = '5'.repeat(32), SE = '6'.repeat(32);
const P_RAW = '1'.repeat(32), P_SCANS = '2'.repeat(32), P_REVIEW = '3'.repeat(32), P_GONE = '4'.repeat(32);
const G_PORTO = '9'.repeat(32), G_LISBON = '8'.repeat(32), T_NOTES = '7'.repeat(32);
const GiB = 1024 ** 3, raw = (size, member) => ({kind: 'file', size, member}), dirOn = (member) => ({kind: 'folder', member});
const sharedStores = () => [
  {id: SA, path: '/mnt/disk-a', online: true, fs_dev: 1, shares_filesystem: true, total: 3726 * GiB, avail: 1810 * GiB},
  {id: SB, path: '/mnt/disk-b', online: true, fs_dev: 2, total: 3726 * GiB, avail: 2440 * GiB},
  {id: SC, path: '/mnt/disk-c', online: false, reason: 'not_mounted', fs_dev: 3},
  {id: SD, path: '/mnt/disk-d', online: true, fs_dev: 4, total: 7452 * GiB, avail: 7100 * GiB},
  {id: SE, path: '/mnt/disk-a/scratch', online: true, fs_dev: 1, shares_filesystem: true, total: 3726 * GiB, avail: 1810 * GiB},
];
const sharedPools = () => [
  {id: P_RAW, name: 'Raw photos', state: 'live', created: 1795000000, members: [{seq: 1, store: SA}, {seq: 2, store: SB}],
    ops: [{id: 'f'.repeat(32), kind: 'folder_delete', state: 'done', pending: 0, args: {path: '2026-10 Porto'}, created: 1796600000, finished: 1796600002, ordered: false,
      members: [{seq: 1, action: 'folder_delete', state: 'done', result: 'applied', attempts: 1}, {seq: 2, action: 'folder_delete', state: 'done', result: 'applied', attempts: 1}]}],
    tree: {
      '2026-11 Lisbon': dirOn(1), '2026-11 Lisbon/IMG_0001.CR3': raw(31457280, 1), '2026-11 Lisbon/IMG_0001.xmp': raw(6120, 1), '2026-11 Lisbon/IMG_0002.CR3': raw(30408704, 1),
      '2026-12 Studio': dirOn(2), '2026-12 Studio/IMG_0200.CR3': raw(32505856, 2), '2026-12 Studio/IMG_0201.CR3': raw(31981568, 2),
      'Contact sheet.pdf': raw(2411724, 1),
    }},
  {id: P_SCANS, name: 'Scans', state: 'live', created: 1795100000, members: [{seq: 1, store: SA}, {seq: 2, store: SC}, {seq: 3, store: SB}],
    // A folder rename that reached one disk only: writes are refused until it has finished.
    ops: [
      {id: 'e'.repeat(32), kind: 'folder_rename', state: 'stuck', pending: 1, args: {path: 'Prints', new_path: 'Prints 2026'}, created: 1796605200, ordered: true,
        members: [{seq: 1, action: 'folder_rename', state: 'done', result: 'applied', attempts: 1},
          {seq: 3, action: 'folder_rename', state: 'pending', waiting_for: 'error', error: 'io_error: could not sync the commit record: Input/output error', attempts: 4}]},
      {id: 'd'.repeat(32), kind: 'folder_delete', state: 'waiting', pending: 1, args: {path: 'Drafts'}, created: 1796601600, ordered: false,
        members: [{seq: 1, action: 'folder_delete', state: 'done', result: 'applied', trash_id: 'c'.repeat(32), attempts: 1},
          {seq: 2, action: 'folder_delete', state: 'pending', waiting_for: 'unavailable', error: "the member's store is not available", hide: 'Drafts', attempts: 3}]},
    ],
    tree: {
      'Negatives': dirOn(1), 'Negatives/roll-01.tif': raw(188743680, 1), 'Negatives/roll-02.tif': raw(201326592, 2),
      'Lost roll': dirOn(2), 'Lost roll/frame-01.tif': raw(96468992, 2),
      'Prints': dirOn(3), 'Prints/print-01.tif': raw(73400320, 3),
      'Index.csv': raw(18220, 2), 'Readme.txt': raw(912, 1),
    }},
  {id: P_REVIEW, name: 'Old shoots', state: 'needs_review', created: 1796500000, members: [{seq: 1, store: SA}, {seq: 2, store: SB, where: 'bin', trash_id: 'b'.repeat(32)}], ops: [],
    tree: {'2019': dirOn(1), '2019/IMG_9001.CR3': raw(25165824, 1)}},
  {id: P_GONE, name: 'Workshop', state: 'deleted', created: 1794000000, deleted_at: 1796608800,
    members: [{seq: 1, store: SA, where: 'bin', trash_id: 'a1'.repeat(16)}, {seq: 2, store: SB, where: 'bin', trash_id: 'a2'.repeat(16)}], ops: [],
    tree: {'Jigs': dirOn(1), 'Jigs/dovetail.step': raw(4404019, 1), 'Cut list.csv': raw(2048, 2)}},
];
// The bin of the shared fixture: the parts of one folder delete as one row (twice: one that can
// be restored and one whose place is taken), one item of a single disk, and a plain item.
const sharedBin = () => [
  {id: G_PORTO, group: true, dir: P_RAW, dir_name: 'Raw photos', mode: 'shared', path: '2026-10 Porto', kind: 'folder', operation: 'folder_delete', items: 2,
    trash_ids: ['b1'.repeat(16), 'b2'.repeat(16)], members: [1, 2], pending_members: 0, files: 2, size: 61865984, deleted_at: 1796608800, latest_unknown: false,
    payload: {'2026-10 Porto': dirOn(1), '2026-10 Porto/IMG_0100.CR3': raw(30408704, 1), '2026-10 Porto/IMG_0101.CR3': raw(31457280, 2)}},
  {id: G_LISBON, group: true, dir: P_RAW, dir_name: 'Raw photos', mode: 'shared', path: '2026-11 Lisbon', kind: 'folder', operation: 'folder_delete', items: 2,
    trash_ids: ['b3'.repeat(16), 'b4'.repeat(16)], members: [1, 2], pending_members: 0, files: 3, size: 92274688, deleted_at: 1796522400, latest_unknown: false,
    payload: {'2026-11 Lisbon': dirOn(1), '2026-11 Lisbon/IMG_0001.CR3': raw(31457280, 1)}},
  {id: T_NOTES, dir: P_RAW, dir_name: 'Raw photos', mode: 'shared', member: 2, path: 'Notes.txt', kind: 'file', deleted_generation: 12, deleted_at: 1796436000, files: 1, size: 420},
  {id: 'c'.repeat(32), dir: 'sample', dir_name: example.name, path: 'Old file.txt', kind: 'file', deleted_generation: 5, deleted_at: 1796608800},
];
function fixture(bin = [], {shared = false} = {}) {
  let dirs = [...studio.dirs], trees = {sample: {...studio.entries}, second: {}}, serial = 0;
  let stores = shared ? sharedStores() : [
    {id: '0123456789abcdef0123456789abcdef', path: '/mnt/replica-a', online: true},
    {id: 'fedcba9876543210fedcba9876543210', path: '/mnt/replica-b', online: true},
    {id: '0123456789abcdef0123456789abcd00', path: '/mnt/replica-c', online: false, reason: 'not_mounted'},
  ];
  let pools = shared ? sharedPools() : [];
  const bytesOf = (e) => e.size ?? e.bytes?.length ?? 0;
  const storeById = (id) => stores.find((st) => st.id === id);
  const livePools = () => pools.filter((p) => p.state === 'live');
  const liveMembers = (p) => p.members.filter((m) => (m.where || 'live') === 'live');
  const awayMembers = (p) => liveMembers(p).filter((m) => !storeById(m.store)?.online);
  const poolHealth = (p) => awayMembers(p).length || p.members.some((m) => m.where === 'bin') ? 'degraded' : 'ok';
  const memberUse = (p, seq) => {
    const files = Object.values(p.tree).filter((e) => e.kind === 'file' && e.member === seq);
    return {size_bytes: files.reduce((sum, e) => sum + bytesOf(e), 0), file_count: files.length};
  };
  const poolEntry = (p) => ({id: p.id, name: p.name, mode: 'shared', replicas: 1, members: p.members.length, state: poolHealth(p), latest_unknown: poolHealth(p) !== 'ok'});
  // The directories as the files API lists them: by name, a live shared directory once.
  const listDirs = () => shared ? [...dirs, ...livePools().map(poolEntry)].sort((a, b) => a.name.localeCompare(b.name)) : dirs;
  const treeOf = (id) => trees[id] || pools.find((p) => p.id === id)?.tree;
  const nameTaken = (name, except) => dirs.some((d) => d.name === name) || livePools().some((p) => p.name === name && p !== except);
  const poolActions = {live: ['rename', 'delete', 'add_member'], deleted: ['restore', 'purge'], needs_review: ['restore', 'delete'], purging: []};
  // Taking a disk out (forget a lost one, drain a healthy one): the drain of each pool, the lists
  // of lost files, the bin items of a member, and refusals a test asks for once.
  const drains = {}, binItems = {}, refusals = {};
  let lostFiles = [];
  const lostReasons = new Set(['path_missing', 'marker_missing']);
  const memberDir = (p, seq) => `${p.id.slice(0, 16)}${String(seq).padStart(16, '0')}`;
  const draining = (p) => Boolean(drains[p.id]) && !['done', 'cancelled'].includes(drains[p.id].state);

  function poolSummary(p) {
    const open = p.ops.filter((op) => op.state !== 'done');
    const out = {id: p.id, name: p.name, mode: 'shared', replicas: 1, state: p.state, created: p.created, settings: {group_depth: 0, reserve_bytes: GiB},
      members: p.members.length, members_live: liveMembers(p).length, members_in_bin: p.members.filter((m) => m.where === 'bin').length, members_missing: 0,
      pending_operations: open.length, waiting_operations: open.filter((op) => op.state === 'waiting').length, stuck_operations: open.filter((op) => op.state === 'stuck').length,
      actions: poolActions[p.state]};
    if (p.deleted_at) out.deleted_at = p.deleted_at;
    if (p.state === 'live') Object.assign(out, {health: poolHealth(p), served_name: p.name});
    return out;
  }
  function poolDetail(p) {
    const problems = [];
    const layout = p.members.map((m) => {
      const st = storeById(m.store), where = m.where || 'live';
      const row = {seq: m.seq, dir: `${p.id.slice(0, 16)}${String(m.seq).padStart(16, '0')}`, where,
        pending_steps: p.ops.flatMap((op) => op.members.filter((x) => x.seq === m.seq && x.state !== 'done').map((x) => x.action))};
      row.draining = draining(p) && drains[p.id].member === m.seq;
      row.actions = [];
      if (where === 'bin') {
        row.trash_id = m.trash_id;
        row.health = p.state === 'live' ? 'pending_restore' : 'in_bin';
        if (p.state === 'live') problems.push(`member ${m.seq}: still in the bin; the shared directory is read-only until it is restored`);
        return row;
      }
      Object.assign(row, {state: 'ok', writable: Boolean(st?.online), latest_unknown: !st?.online, store: m.store, store_path: st?.path, store_online: Boolean(st?.online),
        store_writable: Boolean(st?.online), ...memberUse(p, m.seq), trash_bytes: 0, trash_file_count: 0, health: st?.online ? 'ok' : 'unavailable'});
      if (st?.online) Object.assign(row, {store_total_bytes: st.total, store_available_bytes: st.avail});
      else if (p.state === 'live') problems.push(`member ${m.seq}: its store is not available`);
      // As the service decides them (pool_disks.go, addDiskViews).
      if (st && !st.online) row.store_reason = st.reason;
      if (st && !st.online && lostReasons.has(st.reason)) row.actions = ['forget'];
      else if (!draining(p) && st?.online && p.state === 'live' && p.members.length >= 2) row.actions = ['drain'];
      if (p.state === 'deleted') row.health = 'pending_delete';
      return row;
    });
    if (p.state === 'needs_review') problems.push('rebuilt from the catalog with some members live and some in the bin: restore all of it or delete all of it');
    const out = {...poolSummary(p), layout, problems, operations: p.ops.map((op) => ({...op, pool: p.id, pool_name: p.name})),
      drain: drains[p.id] || null, lost_files: lostFiles.filter((f) => f.pool === p.id).map(({body, ...f}) => f)};
    if (p.state === 'live') {
      const usable = liveMembers(p).map((m) => storeById(m.store)).filter((st) => st?.online);
      const room = usable.map((st) => Math.max(0, st.avail - GiB));
      out.capacity = usable.length ? {total_bytes: usable.reduce((sum, st) => sum + st.total, 0), free_bytes: usable.reduce((sum, st) => sum + st.avail, 0),
        available_bytes: room.reduce((sum, n) => sum + n, 0), total_files: 400000000, free_files: 399000000, available_files: 399000000, mode: 'shared',
        largest_file_bytes: Math.min(Math.max(...room), GiB), members: p.members.length, members_available: usable.length, reserve_bytes: GiB} : null;
    }
    return out;
  }
  const lifecycle = (p, extra = {}) => ({ok: true, id: p.id, mode: 'shared', name: p.name, state: p.state, members: p.members.length,
    pending_members: p.members.filter((m) => !storeById(m.store)?.online).length, operations: [], ...extra});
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
  // The test moves a drain on: the service's runner does it in the background.
  function stepDrain(id, patch) {
    const p = pools.find((item) => item.id === id), dr = drains[id];
    Object.assign(dr, patch, {updated: (dr.updated || dr.started) + 60});
    for (const key of Object.keys(dr)) if (dr[key] === undefined) delete dr[key];
    const over = dr.state === 'removing' || dr.state === 'done';
    Object.assign(dr, {files_remaining: over ? 0 : Math.max(0, dr.files_total - dr.files_done), bytes_remaining: over ? 0 : Math.max(0, dr.bytes_total - dr.bytes_done),
      can_cancel: ['moving', 'waiting', 'stuck'].includes(dr.state), active: !['done', 'cancelled'].includes(dr.state)});
    const op = p.ops.find((item) => item.id === dr.operation);
    Object.assign(op.members[0], dr.error ? {waiting_for: dr.state === 'waiting' ? 'unavailable' : 'error', error: dr.error, attempts: 3} : {attempts: 1});
    if (!dr.error) { delete op.members[0].waiting_for; delete op.members[0].error; }
    op.state = dr.state === 'stuck' || dr.state === 'waiting' ? dr.state : 'pending';
    if (dr.state === 'done') {
      // Every file went to the other disk, and the member left the shared directory.
      const to = p.members.find((m) => m.seq !== dr.member).seq;
      for (const e of Object.values(p.tree)) if (e.member === dr.member) e.member = to;
      p.members = p.members.filter((m) => m.seq !== dr.member);
      Object.assign(dr, {files_done: dr.files_total, bytes_done: dr.bytes_total, finished: dr.updated});
      delete dr.current;
      Object.assign(op, {state: 'done', pending: 0, finished: dr.updated, members: op.members.map(({seq, ...step}) => ({...step, state: 'done', result: 'applied'}))});
    }
  }
  return {calls, stepDrain, drainOf: (id) => drains[id], loseStore(id, reason) { Object.assign(storeById(id), {online: false, reason}); },
    refuseOnce(kind, status, body) { refusals[kind] = {status, body}; }, setBin(id, seq, n) { binItems[`${id}:${seq}`] = n; },
    hideActiveDirectories() { dirs = []; }, resetCatalog() { stores = []; dirs = []; }, failStatus() { error = true; }, failInsights() { insightsError = true; },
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
    const refused = (kind) => { const r = refusals[kind]; delete refusals[kind]; return json(r.body, r.status); };
    const missing = () => json({error: 'not_found', message: 'Not found on this service.'}, 404);
    if (routePath === '/api/status') {
      if (error) { error = false; return json({error: 'unavailable', message: 'Service unavailable.'}, 503); }
      const poolDirs = livePools().map((p) => ({...poolEntry(p), stores: liveMembers(p).map((m) => m.store), stores_online: liveMembers(p).length - awayMembers(p).length, writable: !awayMembers(p).length}));
      const pool_members = pools.flatMap((p) => p.members.map((m) => ({id: `${p.id.slice(0, 16)}${String(m.seq).padStart(16, '0')}`, name: `.okdisk-pool/${p.id}/${m.seq}/${p.name}`,
        replicas: 1, state: 'ok', stores: [m.store], pool: p.id, pool_name: p.name, pool_state: p.state, seq: m.seq, where: m.where || 'live'})));
      return json({service: {cli: '/usr/bin/okdiskctl', cli_available: true, state: '/var/lib/okdisk/state', service_dir: '/var/lib/okdisk/service', listener: listener().status},
        core: {initialized: true, stores, trashed_dirs, purged_dirs, ...(shared ? {pool_members} : {}), dirs: [...dirs.map((d) => ({...d, stores_online: d.replicas, state: 'ok', writable: true})), ...poolDirs]}});
    }
    if (routePath === '/api/insights') {
      if (insightsError) { insightsError = false; return json({error: 'unavailable', message: 'Insights unavailable.'}, 503); }
      // A shared directory is one entry: the sum of its members, on the stores of its members.
      const dirStats = [...dirs, ...livePools()].map((d, idx) => {
        const tree = treeOf(d.id) || {};
        const files = Object.entries(tree).filter(([, e]) => e.kind === 'file');
        const sizeBytes = files.reduce((s, [, e]) => s + bytesOf(e), 0);
        const topMap = new Map();
        for (const [k, e] of files) {
          const slash = k.indexOf('/');
          const name = slash >= 0 ? k.slice(0, slash) : k;
          const kind = slash >= 0 ? 'folder' : 'file';
          const cur = topMap.get(`${kind}:${name}`) || {name, kind, size_bytes: 0, file_count: 0};
          cur.size_bytes += bytesOf(e);
          cur.file_count += 1;
          topMap.set(`${kind}:${name}`, cur);
        }
        const assigned = d.members ? liveMembers(d).map((m) => m.store) : stores.slice(0, Math.min(d.replicas || 1, stores.length)).map((st) => st.id);
        return {
          id: d.id, name: d.name, replicas: d.replicas || 1, state: 'ok', ...(d.members ? poolEntry(d) : {}),
          size_bytes: sizeBytes, replicated_bytes: sizeBytes * (d.replicas || 1), file_count: files.length,
          stores: assigned, stores_online: assigned.filter((sid) => stores.find((st) => st.id === sid)?.online).length,
          trash_bytes: 0, trash_file_count: 0,
          top_entries: [...topMap.values()].sort((a, b) => b.size_bytes - a.size_bytes),
          largest_files: files.map(([k, e]) => ({path: k, size_bytes: bytesOf(e)})).sort((a, b) => b.size_bytes - a.size_bytes).slice(0, 10),
        };
      }).sort((a, b) => b.size_bytes - a.size_bytes);
      const storeStats = stores.map((st, idx) => {
        // What a store holds of a shared directory is the part of the member that is on it.
        const sdirs = dirStats.filter((d) => d.stores.includes(st.id)).map((d) => {
          const pool = livePools().find((p) => p.id === d.id);
          return pool ? {...d, ...memberUse(pool, pool.members.find((m) => m.store === st.id).seq)} : d;
        });
        const live = sdirs.reduce((sum, d) => sum + d.size_bytes, 0);
        const trash = st.online ? (idx === 0 ? 90000000 : 45000000) : 0;
        const other = st.online ? (idx === 0 ? 520000000 : 210000000) : 0;
        const used = st.total ? st.total - st.avail : live + trash + other;
        const total = st.total || 1000000000;
        return {
          ...st, fs_dev: st.fs_dev ?? idx + 1, writable: st.online,
          ...(st.online ? {total_bytes: total, used_bytes: used, free_bytes: total - used, available_bytes: st.avail ?? 980000000 - used} : {}),
          dir_count: sdirs.length, live_bytes: live, unique_live_bytes: live,
          file_count: sdirs.reduce((sum, d) => sum + d.file_count, 0),
          trash_bytes: trash, trash_file_count: trash ? 4 : 0,
          dirs: sdirs.map((d) => ({id: d.id, name: d.name, replicas: d.replicas, state: d.state, size_bytes: d.size_bytes, file_count: d.file_count, ...(d.mode ? {mode: d.mode} : {})})),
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
    // Shared directories: creation, the list, one of them, and the operations on it as a whole.
    if (routePath === '/api/dirs') {
      assert.equal(method, 'POST');
      assert.deepEqual(Object.keys(data).sort(), ['mode', 'name', 'stores']);
      assert.equal(data.mode, 'shared');
      if (nameTaken(data.name)) return json({error: 'exists', message: `name already in use: a directory named "${data.name}" exists`}, 409);
      if (new Set(data.stores.map((id) => storeById(id).fs_dev)).size < 2) {
        return json({error: 'insufficient_stores', message: 'not enough stores: a shared directory needs stores on at least 2 distinct filesystems, the chosen stores are on 1', rolled_back: true}, 503);
      }
      const p = {id: (++serial).toString(16).padStart(32, 'c'), name: data.name, state: 'live', created: 1796608800, ops: [], tree: {}, members: data.stores.map((store, i) => ({seq: i + 1, store}))};
      pools.push(p);
      return json({ok: true, id: p.id, name: p.name, mode: 'shared', replicas: 1, members: p.members.length, state: 'ok', stores: data.stores,
        layout: p.members.map(({seq, store}) => ({seq, store})), settings: {group_depth: 0, reserve_bytes: GiB},
        // As the service does: one warning per chosen store that shares its filesystem, by store id.
        warnings: [...data.stores.filter((id) => storeById(id).shares_filesystem).map((id) => ({code: 'stores_share_filesystem', message: `store ${id} shares its filesystem with another store`})),
          {code: 'no_redundancy', message: 'a shared directory keeps a single copy of each file: losing a store loses the files on it'}]});
    }
    const journal = {path: '/var/lib/okdisk/service/pool-ops.json', loaded: true, reconcile_interval_seconds: 30, pending: 0, waiting: 0, stuck: 0};
    if (routePath === '/api/pools/ops') return json({journal, ops: pools.flatMap((p) => p.ops.map((op) => ({...op, pool: p.id, pool_name: p.name})))});
    if (routePath === '/api/pools/check') {
      const findings = pools.flatMap((p) => p.ops.filter((op) => op.state === 'stuck').map((op) => ({kind: 'stuck_operation', pool: p.id, pool_name: p.name, op: op.id,
        detail: `${op.kind} ${op.args.path}: ${op.members.find((m) => m.error).error}`})));
      return json({ok: !findings.length, pools: livePools().length, folders: 9, truncated: false, findings, pending_ops: 2, waiting_ops: 1, stuck_ops: findings.length, checked_at: 1796608800, seconds: 0.02});
    }
    if (routePath === '/api/pools') {
      assert.equal(method, 'GET');
      return json({registry: {path: '/var/lib/okdisk/service/pools.json', loaded: true}, journal, pools: pools.map(poolSummary).sort((a, b) => a.name.localeCompare(b.name))});
    }
    if (routePath === '/api/pools/lost-files') { assert.equal(method, 'GET'); return json({files: lostFiles.map(({body, ...f}) => f)}); }
    const lostList = routePath.match(/^\/api\/pools\/lost-files\/(.+)$/);
    if (lostList) {
      const f = lostFiles.find((item) => item.name === lostList[1]);
      if (!f) return missing();
      return route.fulfill({status: 200, contentType: 'application/x-ndjson', headers: {'Content-Disposition': `attachment; filename="${f.name}"`}, body: f.body});
    }
    const poolRoute = routePath.match(/^\/api\/pools\/([0-9a-f]{32})(?:\/(\w+(?:\/\w+)?))?$/);
    if (poolRoute) {
      const p = pools.find((item) => item.id === poolRoute[1]);
      if (!p) return json({error: 'not_found', message: 'shared directory not found'}, 404);
      const op = poolRoute[2];
      if (!op) { assert.equal(method, 'GET'); return json(poolDetail(p)); }
      if (op === 'drain' && method === 'GET') return json({id: p.id, drain: drains[p.id] || null});
      assert.equal(method, 'POST');
      if (op === 'forget') return forgetMember(p, data);
      if (op === 'drain') return startDrain(p, data);
      if (op === 'drain/cancel') return cancelDrain(p, data);
      const conflict = (message) => json({error: 'conflict', message}, 409);
      if (op === 'rename') {
        if (nameTaken(data.name, p)) return json({error: 'exists', message: `name already in use: a directory named "${data.name}" exists`}, 409);
        const old_name = p.name;
        p.name = data.name;
        return json(lifecycle(p, {old_name}));
      }
      if (op === 'members') {
        assert.deepEqual(Object.keys(data), ['store']);
        const seq = Math.max(...p.members.map((m) => m.seq)) + 1;
        p.members.push({seq, store: data.store});
        return json(lifecycle(p, {member: {seq, store: data.store, dir: `${p.id.slice(0, 16)}${String(seq).padStart(16, '0')}`}, pending_members: 0}));
      }
      if (op === 'delete') {
        if (p.state === 'purging') return conflict('the shared directory is not in the right state: it is being deleted permanently');
        p.state = 'deleted';
        p.deleted_at = 1796608800;
        // A member whose store is away stays live until the store returns.
        p.members.forEach((m) => { if (storeById(m.store)?.online) Object.assign(m, {where: 'bin', trash_id: `${m.seq}`.repeat(32)}); });
        return json(lifecycle(p, {deleted_at: p.deleted_at, trash_ids: p.members.filter((m) => m.trash_id).map((m) => m.trash_id)}));
      }
      if (op === 'restore') return restorePool(p, data);
      if (op === 'purge') return purgePool(p, data);
      return missing();
    }
    function forgetMember(p, body) {
      assert.deepEqual(body, {member: body.member, confirm: true});
      const m = p.members.find((item) => item.seq === body.member);
      if (!m) return json({error: 'not_found', message: `the shared directory has no member ${body.member}`}, 404);
      const st = storeById(m.store);
      if (refusals.forget) return refused('forget');
      if (st.online) return json({error: 'store_reachable', message: `the store of member ${m.seq} is online`, store: st.id, store_path: st.path}, 409);
      if (!lostReasons.has(st.reason)) return json({error: 'store_not_missing', message: `the store of member ${m.seq} is away but not missing from disk (${st.reason})`, store: st.id, store_path: st.path, reason: st.reason}, 409);
      const opId = (++serial).toString(16).padStart(32, 'e');
      const gone = Object.entries(p.tree).filter(([, e]) => e.member === m.seq);
      const files = gone.filter(([, e]) => e.kind === 'file');
      const bytes = files.reduce((sum, [, e]) => sum + bytesOf(e), 0);
      const name = `lost-${p.id}-m${m.seq}-${opId}.jsonl`;
      const body_ = [{type: 'header', format: 'okdisk-lost-files-v1', pool: p.id, pool_name: p.name, member: m.seq, dir: memberDir(p, m.seq), store: st.id, store_path: st.path,
        created: 1796612400, operation: opId, index_available: true}, ...files.map(([path, e]) => ({type: 'file', path, size: bytesOf(e), sha256: 'ab'.repeat(32), generation: 7})),
      {type: 'summary', files: files.length, bytes, complete: true}].map((line) => JSON.stringify(line)).join('\n') + '\n';
      const entry = {name, pool: p.id, pool_name: p.name, member: m.seq, dir: memberDir(p, m.seq), store: st.id, store_path: st.path, created: 1796612400, operation: opId,
        files: files.length, bytes, complete: true, index_available: true, size_bytes: Buffer.byteLength(body_), format: 'okdisk-lost-files-v1', download: `/api/pools/lost-files/${name}`, body: body_};
      lostFiles.unshift(entry);
      for (const [path] of gone) delete p.tree[path];
      p.members = p.members.filter((item) => item !== m);
      // Steps other operations still owed the member are closed.
      for (const op of p.ops) {
        for (const step of op.members) if (step.seq === m.seq && step.state !== 'done') { Object.assign(step, {state: 'done', result: 'member_gone'}); delete step.seq; delete step.waiting_for; }
        if (op.state !== 'done' && op.members.every((step) => step.state === 'done')) Object.assign(op, {state: 'done', pending: 0, finished: 1796612400});
      }
      const operation = {id: opId, kind: 'member_forget', state: 'done', pending: 0, args: {seq: String(m.seq), store: st.id, file: name}, created: 1796612400, finished: 1796612400, ordered: true,
        members: ['lost_export', 'dir_forget', 'store_unregister'].map((action) => ({action, state: 'done', result: 'applied', attempts: 1}))};
      p.ops.unshift(operation);
      const {body: _, ...lost} = entry;
      return json({ok: true, id: p.id, name: p.name, mode: 'shared', state: p.state, members: p.members.length, member: {seq: m.seq, dir: memberDir(p, m.seq)}, lost_files: lost,
        store: {id: st.id, unregistered: false, kept: '2 other directories still live on it'}, operation,
        ...(p.members.length < 2 ? {warnings: [{code: 'members_below_minimum', message: `the shared directory has ${p.members.length} member left; add a disk to spread it over several again`}]} : {})});
    }
    function startDrain(p, body) {
      assert.deepEqual(Object.keys(body).sort(), ['discard_bin', 'member']);
      const m = p.members.find((item) => item.seq === body.member);
      if (!m) return json({error: 'not_found', message: `the shared directory has no member ${body.member}`}, 404);
      if (refusals.drain) return refused('drain');
      if (draining(p)) return json({error: 'operation_in_progress', message: `another operation that takes a disk out of this shared directory has not finished (${drains[p.id].operation})`, operation: drains[p.id].operation, kind: 'member_drain'}, 409);
      if (p.members.length < 2) return json({error: 'last_member', message: 'the shared directory has no other disk to move the files to: add a disk first, or delete the shared directory'}, 409);
      const bin = binItems[`${p.id}:${m.seq}`] || 0;
      if (bin && !body.discard_bin) {
        return json({error: 'bin_not_empty', bin_items: bin, member: m.seq, message: `the bin of member ${m.seq} holds ${bin} items; they cannot be moved and are deleted for good with the member. Restore what is needed (it is then moved with the rest) or purge them, or set discard_bin`}, 409);
      }
      const use = memberUse(p, m.seq), opId = (++serial).toString(16).padStart(32, 'd');
      drains[p.id] = {operation: opId, member: m.seq, dir: memberDir(p, m.seq), store: m.store, state: 'moving', files_total: use.file_count, bytes_total: use.size_bytes,
        files_done: 0, bytes_done: 0, files_remaining: use.file_count, bytes_remaining: use.size_bytes, folders_created: 0, started: 1796612400, active: true, can_cancel: true};
      p.ops.unshift({id: opId, kind: 'member_drain', state: 'pending', pending: 2, args: {seq: String(m.seq), store: m.store, files_total: String(use.file_count), bytes_total: String(use.size_bytes)},
        created: 1796612400, ordered: true, members: ['drain_move', 'drain_remove'].map((action) => ({seq: m.seq, action, state: 'pending', attempts: 0}))});
      return json({ok: true, id: p.id, mode: 'shared', drain: drains[p.id],
        ...(body.discard_bin && bin ? {warnings: [{code: 'bin_discarded', message: `the ${bin} items in the bin of member ${m.seq} are deleted for good when the member is removed`}]} : {})}, 202);
    }
    function cancelDrain(p, body) {
      assert.deepEqual(body, {});
      if (refusals.cancel) return refused('cancel');
      const dr = drains[p.id];
      if (!draining(p)) return json({error: 'not_draining', message: 'no disk of this shared directory is being drained'}, 409);
      if (dr.state === 'removing') return json({error: 'drain_finishing', message: 'every file is moved; the member is being removed'}, 409);
      Object.assign(dr, {state: 'cancelled', finished: (dr.updated || dr.started) + 60, can_cancel: false, active: false});
      for (const key of ['current', 'error', 'error_code']) delete dr[key];
      const op = p.ops.find((item) => item.id === dr.operation);
      Object.assign(op, {state: 'done', pending: 0, finished: dr.finished, members: op.members.map((step) => ({seq: step.seq, action: step.action, state: 'done', result: 'cancelled', attempts: step.attempts}))});
      return json({ok: true, id: p.id, mode: 'shared', drain: dr});
    }
    function restorePool(p, body) {
      if (p.state === 'live' || p.state === 'purging') return json({error: 'conflict', message: 'the shared directory is not in the right state: it is not deleted'}, 409);
      const name = body.name || p.name;
      if (nameTaken(name)) {
        return json({error: 'conflict', message: `a restore never takes a name that is in use: name already in use: a directory named "${name}" exists; restore it under another name ("name")`,
          suggested_name: `${p.name}~${p.id.slice(0, 8)}`}, 409);
      }
      const old_name = p.name;
      Object.assign(p, {name, state: 'live'});
      delete p.deleted_at;
      // A binned member on a store that is away stays in the bin: read-only until it is back.
      p.members.forEach((m) => { if (storeById(m.store)?.online) { delete m.where; delete m.trash_id; } });
      return json(lifecycle(p, {...(old_name !== name ? {old_name} : {}), pending_members: p.members.filter((m) => m.where === 'bin').length}));
    }
    function purgePool(p, body) {
      assert.equal(body.confirm, true);
      if (p.state !== 'deleted') return json({error: 'conflict', message: 'the shared directory is not in the right state: only a deleted shared directory can be deleted permanently'}, 409);
      pools = pools.filter((item) => item !== p);
      return json({ok: true, id: p.id, mode: 'shared', name: p.name, state: 'purged', removed: true, pending_members: 0, operations: []});
    }
    const deletedPool = (id) => pools.find((p) => p.id === id && p.state === 'deleted');
    // The bin never lists a member: a deleted shared directory is one row.
    const poolBinRow = (p) => ({id: p.id, dir: p.id, dir_name: p.name, path: '', kind: 'dir', mode: 'shared', pool_state: 'deleted', deleted_at: p.deleted_at,
      members: p.members.length, members_in_bin: p.members.filter((m) => m.where === 'bin').length, pending_members: p.members.filter((m) => m.where !== 'bin').length,
      files: Object.values(p.tree).filter((e) => e.kind === 'file').length, size: Object.values(p.tree).reduce((sum, e) => sum + bytesOf(e), 0), latest_unknown: false});
    if (routePath === '/admin/bin') return json({items: [...bin.map(({payload, ...item}) => item), ...pools.filter((p) => p.state === 'deleted').map(poolBinRow)]});
    const binBrowse = routePath.match(/^\/admin\/bin\/([0-9a-f]{32})\/browse$/);
    if (binBrowse) {
      const gone = deletedPool(binBrowse[1]);
      const item = gone ? {...poolBinRow(gone), payload: gone.tree} : bin.find((entry) => entry.id === binBrowse[1]);
      if (!item || (item.kind !== 'folder' && !gone)) return missing();
      const path = url.searchParams.get('path') || '';
      const parent = [item.path, path].filter(Boolean).join('/');
      if (parent && item.payload[parent]?.kind !== 'folder') return missing();
      const entries = Object.entries(item.payload).filter(([key]) => key.split('/').slice(0, -1).join('/') === parent)
        .map(([key, entry]) => ({name: key.split('/').at(-1), path: item.path ? key.slice(item.path.length + 1) : key, kind: entry.kind, size: entry.kind === 'file' ? bytesOf(entry) : undefined}));
      // A row of a shared directory answers with the union of its members' items.
      if (item.mode === 'shared' && (item.group || gone)) {
        return json({id: item.id, dir: item.dir, dir_name: item.dir_name, mode: 'shared', path, kind: item.kind, original_path: item.path, deleted_at: item.deleted_at,
          entries, members: gone ? item.members_in_bin : item.members.length, incomplete: item.pending_members > 0});
      }
      const {payload, ...row} = item;
      return json({...row, path, original_path: item.path, entries});
    }
    if (routePath === '/admin/bin/purge') {
      assert.equal(method, 'POST');
      assert.equal(data.confirm, true);
      if (deletedPool(data.id)) return purgePool(deletedPool(data.id), data);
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
      if (deletedPool(data.id)) return restorePool(deletedPool(data.id), data);
      const item = bin.find((i) => i.id === data.id);
      if (!item) return missing();
      // In a shared directory a restore never merges: nothing may be at the item's path on any disk.
      if (item.mode === 'shared' && treeOf(item.dir)[item.path]) {
        return json({error: 'conflict', message: `path conflict: something exists at "${item.path}" (member 1)`}, 409);
      }
      Object.assign(treeOf(item.dir), item.payload);
      bin = bin.filter((i) => i !== item);
      return json(item.mode === 'shared' ? {ok: true, id: item.id, dir: item.dir, mode: 'shared', group: Boolean(item.group), path: item.path, kind: item.kind, restored: item.trash_ids || [item.id]} : {ok: true});
    }
    if (routePath === dirsPath) {
      if (method === 'POST') {
        assert.deepEqual(Object.keys(data).sort(), ['name', 'replicas']);
        const id = `dir-${++serial}`;
        dirs.push({id, ...data}); trees[id] = {};
        return json({id}, 201);
      }
      return json({dirs: listDirs()});
    }
    if (routePath.startsWith(`${dirsPath}/`)) {
      const [id, sub, ...segments] = routePath.slice(dirsPath.length + 1).split('/').map(decodeURIComponent);
      const pool = livePools().find((p) => p.id === id);
      const dir = pool || dirs.find((d) => d.id === id);
      const tree = treeOf(id);
      if (!dir || !tree) return missing();
      // What a shared directory refuses before it writes anything.
      const refuse = (status, error, message, more = {}) => route.fulfill({status, json: {error, message, ...more}, headers: status === 503 ? {'Retry-After': '30'} : {}});
      const gated = (p) => p?.ops.some((op) => op.state === 'stuck');
      const refuseGated = () => refuse(503, 'replica_unavailable', 'pool member unavailable: an earlier operation on this shared directory has not finished on every disk yet; it is retried automatically');
      if (pool && method !== 'GET') {
        if (gated(pool)) return refuseGated();
        if (sub === 'files' && method === 'PUT' && /huge/.test(segments.at(-1))) return refuse(507, 'no_space', 'no member has room: no member has room');
        if (!sub && method === 'PATCH') { pool.name = data.name; return json(lifecycle(pool)); }
        if (!sub && method === 'DELETE') {
          Object.assign(pool, {state: 'deleted', deleted_at: 1796608800});
          pool.members.forEach((m) => Object.assign(m, {where: 'bin', trash_id: `${m.seq}`.repeat(32)}));
          return json(lifecycle(pool));
        }
      }
      const group = (p) => Object.keys(tree).filter((key) => key === p || key.startsWith(`${p}/`));
      const remove = (p) => {
        const deleted = group(p);
        const payload = Object.fromEntries(deleted.map((key) => [key, tree[key]]));
        if (tree[p].kind === 'folder') {
          const nested = bin.filter((item) => item.dir === id && item.path.startsWith(`${p}/`));
          for (const item of nested) Object.assign(payload, item.payload);
          bin = bin.filter((item) => !nested.includes(item));
        }
        // A folder of a shared directory with parts on several disks goes to the bin as one row.
        const disks = [...new Set(Object.values(payload).map((e) => e.member).filter(Boolean))].sort();
        const sharedItem = !pool ? {} : disks.length > 1
          ? {mode: 'shared', group: true, operation: 'folder_delete', items: disks.length, members: disks, pending_members: 0, files: deleted.filter((key) => tree[key].kind === 'file').length,
            size: deleted.reduce((sum, key) => sum + bytesOf(tree[key]), 0), deleted_at: 1796608800}
          : {mode: 'shared', member: disks[0] || 1, deleted_generation: 20, deleted_at: 1796608800};
        bin.push({id: (++serial).toString(16).padStart(32, '0'), dir: id, dir_name: dir.name, path: p, kind: tree[p].kind, payload, ...sharedItem});
        deleted.forEach((key) => delete tree[key]);
        return json({ok: true});
      };
      if (!sub && method === 'PATCH') { Object.assign(dir, data); return json({ok: true}); }
      if (!sub && method === 'DELETE') { dirs = dirs.filter((d) => d !== dir); delete trees[id]; return json({ok: true}); }
      if (sub === 'transfer' && method === 'POST') {
        // To another directory, file by file: copy, then remove the original. A shared destination
        // can refuse it up front, or stop the run at a file that fits on none of its disks.
        assert.deepEqual(Object.keys(data).sort(), ['copy', 'new_path', 'path', 'to_dir']);
        const toPool = livePools().find((p) => p.id === data.to_dir), target = treeOf(data.to_dir);
        if (!(toPool || dirs.some((d) => d.id === data.to_dir)) || !target || !tree[data.path]) return missing();
        if (gated(toPool)) return refuseGated();
        const parent = data.new_path.split('/').slice(0, -1).join('/');
        if (parent && !target[parent]) return missing();
        const keys = group(data.path).sort(), files = keys.filter((key) => tree[key].kind === 'file');
        const report = {id, to_dir: data.to_dir, path: data.path, new_path: data.new_path, operation: data.copy ? 'copy' : 'move', kind: tree[data.path].kind,
          complete: true, files: files.length, copied: 0, already_present: 0};
        for (const key of keys) {
          const {member, ...entry} = tree[key];
          if (toPool && entry.kind === 'file' && /huge/.test(key)) {
            const remaining = files.slice(files.indexOf(key));
            return refuse(507, 'no_space', 'no member has room: no member has room', {transfer: {...report, complete: false, remaining, remaining_count: remaining.length}});
          }
          target[data.new_path + key.slice(data.path.length)] = toPool ? {...entry, member: 1} : entry;
          if (entry.kind !== 'file') continue;
          report.copied++;
          if (!data.copy) delete tree[key];
        }
        if (!data.copy) keys.forEach((key) => delete tree[key]);
        return json(report);
      }
      if (sub === 'browse') {
        const p = url.searchParams.get('path');
        if (p && !tree[p]) return missing();
        const children = Object.entries(tree).filter(([key]) => (key.split('/').slice(0, -1).join('/') === p));
        if (pool) {
          // The union of the members; what lives on a disk that is away is listed as unavailable.
          const away = new Set(awayMembers(pool).map((m) => m.seq));
          const reachable = (key, entry) => entry.kind === 'file' ? !away.has(entry.member)
            : !away.has(entry.member) || Object.entries(tree).some(([k, e]) => k.startsWith(`${key}/`) && e.kind === 'file' && !away.has(e.member));
          return json({dir: id, path: p, mode: 'shared', degraded: away.size > 0, unavailable_members: awayMembers(pool).map((m) => ({seq: m.seq, store: m.store})),
            entries: children.map(([key, entry]) => ({name: key.split('/').at(-1), path: key, kind: entry.kind, available: reachable(key, entry), ...(entry.kind === 'file' ? {size: bytesOf(entry)} : {})}))});
        }
        return json({entries: children.map(([key, entry]) => ({name: key.split('/').at(-1), path: key, kind: entry.kind, size: entry.bytes?.length}))});
      }
      if (sub === 'folders' && method === 'POST') { tree[data.path] = {kind: 'folder', ...(pool ? {member: 1} : {})}; return json({ok: true}); }
      if (sub === 'folders' && method === 'PATCH') {
        group(data.path).forEach((key) => { tree[data.new_path + key.slice(data.path.length)] = tree[key]; delete tree[key]; });
        return json({ok: true});
      }
      if (sub === 'folders' && method === 'DELETE') return remove(data.path);
      if (sub === 'files') {
        const p = segments.join('/');
        if (method === 'PUT') {
          assert.equal(req.headers()['content-type'], 'application/octet-stream');
          tree[p] = {kind: 'file', bytes, ...(pool ? {member: 1} : {})}; return json({ok: true});
        }
        if (method === 'DELETE') return remove(p);
        if (!tree[p]) return missing();
        return route.fulfill({contentType: 'application/octet-stream', body: tree[p].bytes || Buffer.alloc(0)});
      }
    }
    throw new Error(`Unexpected fixture request: ${method} ${routePath}`);
  }};
}

async function main() {
  const sharingOnly = process.argv.includes('--sharing-only');
  const binOnly = process.argv.includes('--bin-only');
  const rebalanceOnly = process.argv.includes('--rebalance-only');
  const sharedOnly = process.argv.includes('--shared-only');
  const outArg = process.argv.slice(2).find((arg) => !arg.startsWith('--'));
  const out = sharingOnly || binOnly || rebalanceOnly ? null : outArg || await fs.mkdtemp(path.join(os.tmpdir(), 'okdisk-ui-'));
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
    // Match on the card head: the detail box of one store can name another ("Also on: replica-b").
    const storeCard = (p, name) => p.locator('.store-insight-card').filter({has: p.locator('.store-card-head', {hasText: name})});
    async function submit(p, label) { await g(p).getByRole('button', {name: label, exact: true}).click(); await g(p).waitFor({state: 'hidden'}); }
    async function noOverflow(p) {
      assert.equal(await p.evaluate(() => document.documentElement.scrollWidth === window.innerWidth), true, `Page overflow at ${p.viewportSize().width}px on ${p.url()}`);
    }
    async function shot(p, name, fullPage = false) {
      await noOverflow(p);
      await p.screenshot({path: path.join(out, `${name}.png`), animations: 'disabled', fullPage});
    }

    // Shared directories: the create dialog, the lists, the page of one, the file browser inside
    // one, and the bin. Every flow runs against the shared fixture; the flows further down keep
    // using the plain one, so they also show that plain directories did not change.
    async function sharedFlows() {
      const alert = (p) => g(p).getByRole('alert');
      const flashed = (p, text) => p.locator('#flash').filter({hasText: text}).waitFor({state: 'visible'});
      const posts = (f, prefix) => f.calls.filter((c) => c.method !== 'GET' && c.path.startsWith(prefix)).map((c) => [c.method, c.path, c.data]);
      const filesViews = (p) => p.getByRole('navigation', {name: 'Files views'});
      const rowsOf = (p) => p.locator('#pool-content tbody tr').evaluateAll((rows) => rows.map((row) => [row.querySelector('a').textContent, row.querySelector('.badge').textContent]));
      const members = (p) => p.locator('.pool-member').evaluateAll((rows) => rows.map((row) => [row.querySelector('.entry-label span').textContent,
        row.querySelector('.entry-label small').textContent, row.querySelector('.badge').textContent]));
      const fits = async (p) => assert.equal(await p.evaluate(() => [...document.querySelectorAll('main .badge, main button, main .button, dialog[open] label')].every((node) => {
        const box = node.getBoundingClientRect();
        return box.width === 0 || (box.left >= 0 && box.right <= window.innerWidth + 0.5);
      })), true, `A control leaves the viewport at ${p.viewportSize().width}px on ${p.url()}`);

      // 1. Directory list and the create dialog in shared mode.
      const [d, f] = await session({width: 1440, height: 900}, false, fixture(sharedBin(), {shared: true}));
      await d.goto(`${origin}/#files`);
      await shown(d, 'Contact sheet.pdf');
      assert.deepEqual(await d.locator('#file-dir option').allTextContents(), ['Raw photos · Shared · 2 disks', 'Scans · Shared · 3 disks · Degraded', example.name, 'Workshop'],
        'A shared directory is listed once, with its disks and state; member directories never are');
      assert.deepEqual(await d.locator('#dir-badges .badge').allTextContents(), ['Shared', '2 disks']);
      await d.locator('#file-dir').selectOption('sample');
      await shown(d, 'Inventory.csv');
      assert.equal(await d.locator('#dir-badges').isHidden(), true, 'A plain directory shows no badges');
      await press(d, 'New directory');
      await g(d).getByLabel('Directory name').fill('Timelapse');
      assert.equal(await g(d).getByRole('radio', {name: /^Replicated/}).isChecked(), true);
      assert.equal(await g(d).getByLabel('Replicas').isVisible(), true);
      await g(d).getByRole('radio', {name: /^Shared/}).check();
      await g(d).locator('.store-check').first().waitFor({state: 'visible'});
      assert.equal(await g(d).getByLabel('Replicas').isVisible(), false);
      assert.match(await g(d).locator('.shared-create .notice').textContent(), /One copy only\. .*If a disk dies, the files on it are lost for good/);
      const checklist = () => g(d).locator('.store-check').evaluateAll((rows) => rows.map((row) => {
        const box = row.querySelector('input');
        return [row.querySelector('.store-check-text > span').textContent, row.querySelector('small').textContent, box.checked, box.disabled];
      }));
      assert.deepEqual(await checklist(), [
        ['/mnt/disk-a', '1.8 TiB free · Shares a filesystem', true, false],
        ['/mnt/disk-b', '2.4 TiB free', true, false],
        ['/mnt/disk-c', 'Offline · Not mounted', false, true],
        ['/mnt/disk-d', '6.9 TiB free', true, false],
        ['/mnt/disk-a/scratch', '1.8 TiB free · Shares a filesystem', true, false],
      ], 'Every online store is chosen by default, with its free space; an offline one cannot be chosen');
      assert.match(await g(d).locator('.store-check-summary').textContent(), /^4 of 4 online stores chosen · 12\.9 TiB free in all/);
      assert.match(await g(d).locator('.store-check-warn').textContent(), /“\/mnt\/disk-a” and “\/mnt\/disk-a\/scratch” share a filesystem with another store/);
      await shot(d, 'create-shared-desktop');
      const store = (name) => g(d).getByRole('checkbox', {name: new RegExp(`^${name} `)});
      for (const name of ['/mnt/disk-b', '/mnt/disk-d', '/mnt/disk-a/scratch']) await store(name).uncheck();
      await g(d).getByRole('button', {name: 'Create directory'}).click();
      assert.match(await alert(d).textContent(), /^Choose at least 2 stores\./);
      assert.deepEqual(posts(f, '/api/dirs'), [], 'Fewer than 2 stores is refused before anything is sent');
      assert.equal(await store('/mnt/disk-c').isDisabled(), true, 'An offline store stays unavailable after a refused attempt');
      // The service's refusal is shown in plain words, with its own message word for word.
      await store('/mnt/disk-a/scratch').check();
      assert.match(await g(d).locator('.store-check-warn').textContent(), /The chosen stores are all on one filesystem/);
      await g(d).getByRole('button', {name: 'Create directory'}).click();
      await alert(d).filter({hasText: 'A shared directory needs at least 2 stores on different filesystems'}).waitFor();
      assert.match(await alert(d).textContent(), /\(not enough stores: a shared directory needs stores on at least 2 distinct filesystems, the chosen stores are on 1\) Nothing was created\.$/);
      await store('/mnt/disk-a/scratch').uncheck();
      await store('/mnt/disk-b').check();
      await store('/mnt/disk-d').check();
      assert.equal(await g(d).locator('.store-check-warn').isHidden(), false, 'disk-a still shares its filesystem');
      await submit(d, 'Create directory');
      assert.deepEqual(posts(f, '/api/dirs').at(-1), ['POST', '/api/dirs', {name: 'Timelapse', mode: 'shared', stores: [SA, SB, SD]}]);
      await flashed(d, 'Shared directory created on 3 disks. It keeps one copy of each file. One of its stores shares a filesystem with another store: stores on one filesystem are one physical disk and fail together.');
      assert.doesNotMatch(await d.locator('#flash').textContent(), /[0-9a-f]{32}/, 'A warning of the service is not shown with raw store ids');
      await shown(d, 'This folder is empty');
      assert.equal(await d.locator('#file-dir option:checked').textContent(), 'Timelapse · Shared · 3 disks');
      assert.match(await d.locator('#file-entries [role=status]').textContent(), /^Shared directory: each file has one copy, on one disk\./);

      // 2. The file browser inside a shared directory: the same operations as in a plain one.
      await d.locator('#file-dir').selectOption(P_RAW);
      await shown(d, 'Contact sheet.pdf');
      await press(d, 'New folder');
      await g(d).getByLabel('Folder name').fill('Selects');
      await submit(d, 'Create folder');
      await press(d, 'Rename Selects');
      await g(d).getByLabel('Folder name').fill('Picks');
      await submit(d, 'Rename folder');
      await press(d, 'Picks');
      await shown(d, 'This folder is empty');
      await press(d, 'Upload');
      await g(d).getByLabel('File to upload').setInputFiles({name: 'IMG_0300.CR3', mimeType: 'application/octet-stream', buffer: Buffer.from('raw sensor data')});
      await submit(d, 'Upload file');
      await shown(d, '15 B');
      const poolDownload = d.waitForEvent('download');
      await press(d, 'Download IMG_0300.CR3');
      assert.equal(await fs.readFile(await (await poolDownload).path(), 'utf8'), 'raw sensor data');
      // No disk has room: a clear message instead of a bare failure.
      await press(d, 'Upload');
      await g(d).getByLabel('File to upload').setInputFiles({name: 'huge-panorama.tif', mimeType: 'image/tiff', buffer: Buffer.from('x')});
      await g(d).getByRole('button', {name: 'Upload file'}).click();
      await alert(d).filter({hasText: 'No disk of this shared directory has room for this file.'}).waitFor();
      assert.match(await alert(d).textContent(), /it has to fit on a single disk\. Free some space or add a disk\. \(no member has room: no member has room\)$/);
      await press(d, 'Cancel');
      await press(d, 'Delete IMG_0300.CR3');
      await submit(d, 'Delete file');
      await shown(d, 'This folder is empty');
      await d.getByRole('navigation', {name: 'Folder path'}).getByRole('button', {name: 'Raw photos'}).click();
      await press(d, 'Delete Picks');
      await submit(d, 'Delete folder');
      await shown(d, 'Contact sheet.pdf');
      assert.deepEqual(posts(f, `${dirsPath}/${P_RAW}`).map(([method, route]) => `${method} ${route.slice(dirsPath.length + 33)}`), [
        'POST /folders', 'PATCH /folders', 'PUT /files/Picks/IMG_0300.CR3', 'PUT /files/Picks/huge-panorama.tif', 'DELETE /files/Picks/IMG_0300.CR3', 'DELETE /folders',
      ]);
      // Moving to another directory: the dialog every directory has, with shared ones named in its
      // picker. A refusal says what happened to the files, also when only the destination is shared.
      await press(d, 'Move Contact sheet.pdf to another directory');
      const destination = g(d).getByLabel('Destination directory');
      assert.deepEqual(await destination.locator('option:not([value=""])').allTextContents(), ['Scans · Shared · 3 disks · Degraded', example.name, 'Timelapse · Shared · 3 disks', 'Workshop']);
      await destination.selectOption(P_SCANS);
      await g(d).getByRole('button', {name: 'Move', exact: true}).click();
      await alert(d).filter({hasText: 'A disk this needs is offline, or an earlier operation on a shared directory is still being finished.'}).waitFor();
      assert.match(await alert(d).textContent(), /still being finished\. No file was moved or copied\. \(pool member unavailable: an earlier operation on this shared directory has not finished on every disk yet; it is retried automatically\)$/);
      await shot(d, 'files-shared-move-desktop');
      await destination.selectOption('sample');
      await g(d).getByLabel('Keep the original').check();
      await submit(d, 'Move');
      await flashed(d, 'Copied to the other directory.');
      await shown(d, 'Contact sheet.pdf');
      assert.deepEqual(posts(f, `${dirsPath}/${P_RAW}/transfer`).map((c) => c[2]), [
        {path: 'Contact sheet.pdf', to_dir: P_SCANS, new_path: 'Contact sheet.pdf', copy: false}, {path: 'Contact sheet.pdf', to_dir: 'sample', new_path: 'Contact sheet.pdf', copy: true},
      ]);
      // A folder out of a plain directory that stops half way: one file fits on no disk.
      await d.locator('#file-dir').selectOption('sample');
      await shown(d, 'Contact sheet.pdf');
      await press(d, 'Client projects');
      await shown(d, 'Brief.txt');
      await press(d, 'Upload');
      await g(d).getByLabel('File to upload').setInputFiles({name: 'huge-panorama.tif', mimeType: 'image/tiff', buffer: Buffer.from('x')});
      await submit(d, 'Upload file');
      await shown(d, 'huge-panorama.tif');
      await d.getByRole('navigation', {name: 'Folder path'}).getByRole('button', {name: example.name}).click();
      await press(d, 'Move Client projects to another directory');
      await g(d).getByLabel('Destination directory').selectOption({label: 'Timelapse · Shared · 3 disks'});
      await g(d).getByRole('button', {name: 'Move', exact: true}).click();
      await alert(d).filter({hasText: 'The destination has no room for this.'}).waitFor();
      assert.match(await alert(d).textContent(), /it has to fit on a single disk\. 1 of 2 files is at the destination; the rest is still where it was\. Send it again to continue\. \(no member has room: no member has room\)$/);
      await press(d, 'Cancel');
      // Between two plain directories nothing is reworded.
      await press(d, 'Move Inventory.csv to another directory');
      await g(d).getByLabel('Destination directory').selectOption('second');
      await g(d).getByLabel('Path in that directory').fill('Missing folder/Inventory.csv');
      await g(d).getByRole('button', {name: 'Move', exact: true}).click();
      await alert(d).waitFor();
      assert.equal(await alert(d).textContent(), 'Not found on this service.');
      await press(d, 'Cancel');
      // A disk is offline: what it holds is listed, marked, and cannot be opened.
      await d.locator('#file-dir').selectOption(P_SCANS);
      await shown(d, 'Index.csv');
      assert.deepEqual(await d.locator('#dir-badges .badge').allTextContents(), ['Shared', '3 disks', 'Degraded']);
      assert.match(await d.locator('#file-entries [role=status]').textContent(), /^Shared directory\. One disk is offline: files on it are listed but cannot be opened or changed until it returns\./);
      const row = (name) => d.locator('#file-entries tbody tr').filter({hasText: name});
      assert.match(await row('Index.csv').textContent(), /Unavailable: its disk is offline/);
      assert.match(await row('Lost roll').textContent(), /Unavailable: its disk is offline/);
      assert.doesNotMatch(await row('Readme.txt').textContent(), /Unavailable/);
      assert.doesNotMatch(await row('Negatives').textContent(), /Unavailable/, 'A folder with a part on a disk that is there stays available');
      assert.equal(await d.getByRole('button', {name: 'Download Index.csv'}).count(), 0);
      assert.equal(await d.getByRole('button', {name: 'Download Readme.txt'}).count(), 1);
      assert.equal(await d.getByRole('button', {name: 'Rename Lost roll'}).count(), 0);
      await shot(d, 'files-shared-desktop');
      // The write gate: an earlier operation has not finished on every disk.
      await press(d, 'New folder');
      await g(d).getByLabel('Folder name').fill('Contact prints');
      await g(d).getByRole('button', {name: 'Create folder'}).click();
      await alert(d).filter({hasText: 'A disk this needs is offline, or an earlier operation on this shared directory is still being finished.'}).waitFor();
      assert.match(await alert(d).textContent(), /Nothing was changed\. Try again when the disk is back\. \(pool member unavailable: an earlier operation on this shared directory has not finished on every disk yet; it is retried automatically\)$/);
      await press(d, 'Cancel');

      // 3. The list of shared directories: one row each, in every state.
      await filesViews(d).getByRole('link', {name: 'Shared'}).click();
      await d.getByRole('table', {name: 'Shared directories'}).waitFor();
      assert.equal(await d.evaluate(() => document.activeElement.id), 'pools-title');
      assert.equal(await filesViews(d).getByRole('link', {name: 'Shared'}).getAttribute('aria-current'), 'page');
      assert.equal(await d.title(), 'Shared directories · OKDisk');
      assert.deepEqual(await rowsOf(d), [['Old shoots', 'Needs review'], ['Raw photos', 'OK'], ['Scans', 'Degraded'], ['Timelapse', 'OK'], ['Workshop', 'In Recycle bin']]);
      assert.match(await d.locator('#pool-content tbody tr').filter({hasText: 'Scans'}).textContent(), /3 disks · 1 operation stuck · 1 operation waiting for a disk/);
      await shot(d, 'pools-desktop');

      // 4. One shared directory: disks, capacity, pending operations, and what can be done with it.
      await d.getByRole('link', {name: 'Scans', exact: true}).click();
      await d.locator('.pool-member').first().waitFor();
      assert.deepEqual(await d.locator('.pool-head .badge').allTextContents(), ['Shared', 'Degraded']);
      assert.deepEqual(await d.locator('.pool-head .actions').locator('button, a').allTextContents(), ['Browse files', 'Rename', 'Add disk', 'Delete']);
      assert.match(await d.locator('.pool-notes').textContent(), /1 problem.*Disk 2: its store is not available/);
      assert.deepEqual(await d.locator('.pool-stat').evaluateAll((stats) => stats.map((stat) => [stat.querySelector('span').textContent, stat.querySelector('strong').textContent, stat.querySelector('small').textContent])), [
        ['Available', '4.1 TiB', 'Across 2 of 3 disks that can take files now'],
        ['Largest file that fits', '1 GiB', 'A file is stored whole on one disk'],
        ['In use', '534 MiB', '6 files'],
        ['Reserve', '1 GiB', 'Kept free on each disk'],
      ]);
      assert.deepEqual(await members(d), [['Disk 1', '/mnt/disk-a', 'Online'], ['Disk 2', '/mnt/disk-c', 'Offline'], ['Disk 3', '/mnt/disk-b', 'Online']]);
      assert.match(await d.locator('.pool-member').nth(0).textContent(), /180 MiB in 2 files.*1\.8 TiB free of 3\.6 TiB on this disk/);
      assert.match(await d.locator('.pool-member').nth(1).textContent(), /Disk offline: its free space cannot be read.*Still to do on this disk: folder delete\./);
      const pending = d.getByRole('list', {name: 'Pending operations'}).getByRole('listitem').filter({has: d.locator('.pool-op-head')});
      assert.equal(await pending.count(), 2);
      assert.match(await pending.nth(0).textContent(), /Rename folder: Prints → Prints 2026.*Stuck.*Disk 1: Applied.*Disk 3: failed 4 times, retried automatically: io_error: could not sync the commit record: Input\/output error/);
      assert.equal(await pending.nth(0).evaluate((node) => node.classList.contains('is-stuck')), true, 'A stuck operation is highlighted');
      assert.equal(await pending.nth(0).locator('.pool-op-steps .error').count(), 1);
      assert.match(await pending.nth(1).textContent(), /Delete folder: Drafts.*Waiting for a disk.*Disk 2: waiting for its disk to return/);
      assert.equal(await pending.nth(1).evaluate((node) => node.classList.contains('is-stuck')), false);
      await shot(d, 'pool-detail-desktop', true);
      await press(d, 'Check for problems');
      await d.locator('.pool-check [role=status]').filter({hasText: '1 problem found.'}).waitFor();
      assert.match(await d.locator('.pool-check [role=status]').textContent(), /Stuck operation: Scans\. folder_rename Prints: io_error/);
      // Rename: a name that is taken is refused in plain words, then a free one.
      await press(d, 'Rename');
      await g(d).getByLabel('Directory name').fill('Workshop');
      await g(d).getByRole('button', {name: 'Rename directory'}).click();
      await alert(d).filter({hasText: 'That name is already used by another directory. (name already in use: a directory named "Workshop" exists)'}).waitFor();
      await g(d).getByLabel('Directory name').fill('Film scans');
      await submit(d, 'Rename directory');
      await d.locator('.pool-title h3').filter({hasText: 'Film scans'}).waitFor();
      await flashed(d, 'Shared directory renamed. 1 disk could not take the change yet; it follows automatically.');
      await d.waitForFunction(() => document.activeElement.id === 'pools-title'); // The page was drawn again: focus is not lost.
      // Add a disk: only stores that hold no part of it, and not one on a filesystem it already uses.
      await press(d, 'Add disk');
      const picker = g(d).getByLabel('Store');
      await picker.waitFor(); // The stores are read first, then the dialog opens.
      assert.deepEqual(await picker.locator('option').evaluateAll((options) => options.map((o) => [o.textContent, o.disabled])), [
        ['Select store', false], ['/mnt/disk-d · 6.9 TiB free', false], ['/mnt/disk-a/scratch · Same filesystem as disk 1', true],
      ]);
      await picker.selectOption(SD);
      await submit(d, 'Add disk');
      await flashed(d, 'Disk 4 added.');
      await d.locator('.pool-member').nth(3).waitFor();
      assert.deepEqual((await members(d)).at(-1), ['Disk 4', '/mnt/disk-d', 'Online']);
      // Delete is scheduled: it goes to the bin, and the disk that is away follows later.
      await press(d, 'Delete');
      assert.match(await d.locator('#action-description').textContent(), /goes to the Recycle bin, where it can be restored or deleted permanently/);
      await submit(d, 'Delete directory');
      await d.locator('.pool-head .badge').filter({hasText: 'In Recycle bin'}).waitFor();
      assert.deepEqual(await d.locator('.pool-head .actions').locator('button, a').allTextContents(), ['Restore', 'Delete permanently']);
      assert.deepEqual((await members(d)).map((m) => m[2]), ['In Recycle bin', 'Offline · To be deleted', 'In Recycle bin', 'In Recycle bin']);
      await press(d, 'Restore');
      await submit(d, 'Restore shared directory');
      await flashed(d, 'Shared directory restored.'); // The disk that is away was never binned: its delete is cancelled.
      await d.locator('.pool-head .badge').filter({hasText: 'Degraded'}).waitFor();
      assert.deepEqual(posts(f, `/api/pools/${P_SCANS}`), [
        ['POST', `/api/pools/${P_SCANS}/rename`, {name: 'Workshop'}], ['POST', `/api/pools/${P_SCANS}/rename`, {name: 'Film scans'}],
        ['POST', `/api/pools/${P_SCANS}/members`, {store: SD}], ['POST', `/api/pools/${P_SCANS}/delete`, {}], ['POST', `/api/pools/${P_SCANS}/restore`, {}],
      ]);
      // A restore never takes a name in use: the suggested name is offered.
      await d.getByRole('navigation', {name: 'Shared directory location'}).getByRole('link', {name: 'Shared directories'}).click();
      await d.getByRole('link', {name: 'Workshop', exact: true}).click();
      await d.locator('.pool-head .badge').filter({hasText: 'In Recycle bin'}).waitFor();
      assert.equal(await d.locator('.pool-section-head h3').filter({hasText: 'Capacity'}).count(), 0, 'A deleted shared directory has no capacity');
      await press(d, 'Restore');
      await g(d).getByRole('button', {name: 'Restore shared directory'}).click();
      await alert(d).filter({hasText: 'The name “Workshop” is in use by another directory'}).waitFor();
      assert.match(await alert(d).textContent(), /“Workshop~44444444” is free\. \(a restore never takes a name that is in use: /);
      assert.equal(await g(d).getByLabel('Restore under this name').inputValue(), 'Workshop~44444444');
      await submit(d, 'Restore shared directory');
      await d.locator('.pool-title h3').filter({hasText: 'Workshop~44444444'}).waitFor();
      assert.deepEqual(posts(f, `/api/pools/${P_GONE}`), [['POST', `/api/pools/${P_GONE}/restore`, {}], ['POST', `/api/pools/${P_GONE}/restore`, {name: 'Workshop~44444444'}]]);
      // Permanent delete needs the tick besides the button.
      await press(d, 'Delete');
      await submit(d, 'Delete directory');
      await press(d, 'Delete permanently');
      assert.equal(await d.evaluate(() => document.activeElement.name), 'understood');
      await g(d).getByRole('button', {name: 'Delete permanently'}).click();
      assert.equal(await g(d).isVisible(), true, 'Without the tick nothing is sent');
      assert.equal(posts(f, `/api/pools/${P_GONE}/purge`).length, 0);
      await g(d).getByLabel('I understand that every file of “Workshop~44444444” is deleted for good.').check();
      await submit(d, 'Delete permanently');
      await flashed(d, 'Shared directory permanently deleted.');
      await d.getByRole('table', {name: 'Shared directories'}).waitFor();
      assert.equal(new URL(d.url()).hash, '#files/shared');
      assert.deepEqual(posts(f, `/api/pools/${P_GONE}/purge`), [['POST', `/api/pools/${P_GONE}/purge`, {confirm: true}]]);
      assert.deepEqual((await rowsOf(d)).map((r) => r[0]), ['Film scans', 'Old shoots', 'Raw photos', 'Timelapse']);

      // 5. Rebuilt from the catalog with parts that disagree: restore all of it or delete all of it.
      await d.getByRole('link', {name: 'Old shoots', exact: true}).click();
      await d.locator('.pool-head .badge').filter({hasText: 'Needs review'}).waitFor();
      assert.deepEqual(await d.locator('.pool-head .actions').locator('button, a').allTextContents(), ['Restore all', 'Delete all']);
      assert.match(await d.locator('.pool-notes').textContent(), /hidden from Files, the API and the network share until you restore all of it or delete all of it/);
      assert.deepEqual(await members(d), [['Disk 1', '/mnt/disk-a', 'Online'], ['Disk 2', 'Store not reported while in the Recycle bin', 'In Recycle bin']]);
      await shot(d, 'pool-review-desktop', true);
      await press(d, 'Delete all');
      assert.match(await d.locator('#action-description').textContent(), /Move the parts of “Old shoots” that are still live to the Recycle bin too/);
      await press(d, 'Cancel');
      await press(d, 'Restore all');
      await submit(d, 'Restore all');
      await d.locator('.pool-head .badge').filter({hasText: 'OK'}).waitFor();
      assert.deepEqual(posts(f, `/api/pools/${P_REVIEW}`), [['POST', `/api/pools/${P_REVIEW}/restore`, {}]]);
      await d.locator('.pool-head .actions').getByRole('link', {name: 'Browse files'}).click();
      await shown(d, '2019');
      assert.equal(await d.locator('#file-dir option:checked').textContent(), 'Old shoots · Shared · 2 disks');

      // 6. Insights: one entry per shared directory, the sum of its disks.
      await go(d, 'Insights');
      await shown(d, 'Directory sizes by assigned stores');
      const insightRows = await d.locator('.insight-row').evaluateAll((rows) => rows.map((r) => [r.querySelector('.insight-row-name').textContent.replace(/^#\d+ /, ''),
        r.querySelector('.insight-row-title .badge')?.textContent || '', r.querySelector('.insight-row-meta span').textContent]));
      assert.deepEqual(insightRows, [
        ['Film scans', 'Shared', '6 files · 4 disks · Degraded'], ['Raw photos', 'Shared', '6 files · 2 disks'],
        ['Old shoots', 'Shared', '1 file · 2 disks'], [example.name, '', '5 files · 2 replicas'], ['Timelapse', 'Shared', '1 file · 3 disks'],
      ]);
      assert.equal(await d.getByText('.okdisk-pool', {exact: false}).count(), 0, 'No member directory is named anywhere');
      await storeCard(d, 'disk-b').locator(`.store-bar-seg[data-seg-id="dir:${P_RAW}"]`).click();
      assert.match(await storeCard(d, 'disk-b').locator('.store-seg-detail').textContent(), /Raw photos.*2 files · Shared: the part on this disk.*Other disks:/);
      await shot(d, 'insights-shared-desktop', true);
      await d.locator('.insight-row').filter({hasText: 'Raw photos'}).click();
      await shown(d, 'Inside “Raw photos”');
      await d.getByRole('link', {name: 'Disks & capacity'}).click();
      await d.locator('.pool-title h3').filter({hasText: 'Raw photos'}).waitFor();
      assert.deepEqual(await d.locator('.pool-head .badge').allTextContents(), ['Shared', 'OK']);
      assert.match(await d.locator('.pool-notes').textContent(), /a disk that dies takes its files with it/);
      await d.locator('.pool-history summary').click();
      assert.match(await d.locator('.pool-history').textContent(), /Finished operations \(1\).*Delete folder: 2026-10 Porto.*Done/);
      await d.close();
      assert.equal(errors.length, 0, errors.map(String).join('\n'));

      // 7. The bin: the parts of one delete are one row, and so is a deleted shared directory.
      const [b, bf] = await session({width: 1440, height: 900}, false, fixture(sharedBin(), {shared: true}));
      await b.goto(`${origin}/#files/bin`);
      await shown(b, '2026-10 Porto');
      const binRows = () => b.locator('#bin-entries tbody tr').evaluateAll((rows) => rows.map((r) => [r.querySelector('.entry-label > :first-child').textContent, r.querySelector('small').textContent.replace(/Deleted [^·]+?(?= ·|$)/, 'Deleted …')]));
      assert.deepEqual(await binRows(), [
        ['2026-10 Porto', 'Raw photos · Shared · on 2 disks · 2 files, 59 MiB · Deleted …'],
        ['2026-11 Lisbon', 'Raw photos · Shared · on 2 disks · 3 files, 88 MiB · Deleted …'],
        ['Notes.txt', 'Raw photos · Shared · disk 2 · Deleted … · Generation 12'],
        ['Old file.txt', `${example.name} · Deleted … · Generation 5`],
        ['Workshop', 'Shared directory · 2 disks · 2 files, 4.2 MiB · Deleted …'],
      ]);
      await shot(b, 'bin-shared-desktop');
      // The place of the folder is taken: a restore never overwrites or merges.
      await press(b, 'Restore 2026-11 Lisbon');
      await g(b).getByRole('button', {name: 'Restore folder'}).click();
      await alert(b).filter({hasText: '“2026-11 Lisbon” was not restored: something already exists at that place in “Raw photos”.'}).waitFor();
      assert.match(await alert(b).textContent(), /A restore never overwrites or merges\. Move or delete what is there, then restore again\. \(path conflict: something exists at "2026-11 Lisbon" \(member 1\)\)$/);
      await press(b, 'Cancel');
      // Browse a grouped row: the union of what its disks hold.
      await b.getByRole('link', {name: '2026-10 Porto', exact: true}).click();
      await shown(b, 'IMG_0100.CR3');
      await shown(b, 'IMG_0101.CR3');
      assert.match(await b.locator('.bin-snapshot').textContent(), /^Raw photos · Shared · on 2 disks · Deleted /);
      assert(bf.calls.some((c) => c.method === 'GET' && c.path === `/admin/bin/${G_PORTO}/browse`));
      await press(b, 'Restore 2026-10 Porto');
      await submit(b, 'Restore folder');
      await flashed(b, 'Item restored.');
      await shown(b, 'Notes.txt');
      assert.equal(new URL(b.url()).hash, '#files/bin');
      assert.equal(await b.getByRole('link', {name: '2026-10 Porto', exact: true}).count(), 0);
      await press(b, 'Delete permanently: 2026-11 Lisbon');
      assert.match(await b.locator('#action-description').textContent(), /Permanently delete “2026-11 Lisbon” and its contents\? Raw photos · Shared · on 2 disks/);
      await submit(b, 'Delete permanently');
      await b.getByRole('link', {name: '2026-11 Lisbon', exact: true}).waitFor({state: 'detached'});
      // The deleted shared directory: browse it, then restore it under the suggested name.
      await b.getByRole('link', {name: 'Workshop', exact: true}).click();
      await shown(b, 'Cut list.csv');
      await b.getByRole('link', {name: 'Jigs', exact: true}).click();
      await shown(b, 'dovetail.step');
      assert.deepEqual(bf.calls.filter((c) => c.path === `/admin/bin/${P_GONE}/browse`).length, 2);
      await press(b, 'Restore Workshop');
      await g(b).getByRole('button', {name: 'Restore shared directory'}).click();
      await alert(b).filter({hasText: 'The name “Workshop” is in use by another directory'}).waitFor();
      await submit(b, 'Restore shared directory');
      await flashed(b, 'Shared directory restored.');
      await shown(b, 'Notes.txt');
      assert.deepEqual(posts(bf, '/admin/bin'), [
        ['POST', '/admin/bin/restore', {id: G_LISBON}], ['POST', '/admin/bin/restore', {id: G_PORTO}], ['POST', '/admin/bin/purge', {id: G_LISBON, confirm: true}],
        ['POST', '/admin/bin/restore', {id: P_GONE}], ['POST', '/admin/bin/restore', {id: P_GONE, name: 'Workshop~44444444'}],
      ]);
      assert.deepEqual((await binRows()).map((r) => r[0]), ['Notes.txt', 'Old file.txt']);
      await b.close();
      assert.equal(errors.length, 0, errors.map(String).join('\n'));

      // 8. Narrow screens: the same pages at 390 and 320 px.
      for (const [width, height, tag] of [[390, 844, 'mobile'], [320, 740, 'small']]) {
        const [m] = await session({width, height}, true, fixture(sharedBin(), {shared: true}));
        const snap = async (name, full = false) => { await fits(m); if (tag === 'mobile') await shot(m, `${name}-mobile`, full); else await noOverflow(m); };
        await m.goto(`${origin}/#files`);
        await shown(m, 'Contact sheet.pdf');
        await m.locator('#file-dir').selectOption(P_SCANS);
        await shown(m, 'Index.csv');
        await snap('files-shared');
        await press(m, 'New directory');
        await g(m).getByRole('radio', {name: /^Shared/}).check();
        await g(m).locator('.store-check').first().waitFor({state: 'visible'});
        await snap('create-shared');
        await press(m, 'Cancel');
        await m.goto(`${origin}/#files/shared`);
        await m.getByRole('table', {name: 'Shared directories'}).waitFor();
        await snap('pools');
        await m.getByRole('link', {name: 'Scans', exact: true}).click();
        await m.locator('.pool-member').first().waitFor();
        await snap('pool-detail', true);
        await press(m, 'Add disk');
        await g(m).getByLabel('Store').waitFor();
        await noOverflow(m);
        await press(m, 'Cancel');
        await m.goto(`${origin}/#files/shared/${P_REVIEW}`);
        await m.locator('.pool-head .badge').filter({hasText: 'Needs review'}).waitFor();
        await snap('pool-review', true);
        await m.goto(`${origin}/#files/bin`);
        await shown(m, '2026-10 Porto');
        await snap('bin-shared', true);
        await m.goto(`${origin}/#insights`);
        await shown(m, 'Store status & capacity');
        await noOverflow(m);
        await m.close();
        assert.equal(errors.length, 0, errors.map(String).join('\n'));
      }

      // 9. Taking a disk out of a shared directory: forget a lost disk, drain a healthy one (its
      // refusals, its progress, cancel), and the lists of lost files. Desktop, then narrow screens.
      const diskRow = (p, seq) => p.locator(`.pool-member[data-seq="${seq}"]`);
      const rowButtons = (p) => p.locator('.pool-member').evaluateAll((rows) => rows.map((r) => [...r.querySelectorAll('.pool-member-side button')].map((b) => b.getAttribute('aria-label'))));
      const drainGets = (f) => f.calls.filter((c) => c.method === 'GET' && /^\/api\/pools\/[0-9a-f]{32}\/drain$/.test(c.path)).length;
      const until = async (check, what) => {
        for (let i = 0; i < 100; i++) { if (check()) return; await new Promise((resolve) => setTimeout(resolve, 50)); }
        throw new Error(`Timed out waiting for ${what}`);
      };
      const noSpace = (extra) => ({error: 'no_space', message: 'not enough room to drain the disk: member 2 holds 64487424 bytes in 2 files',
        needed_bytes: 64487424, files: 2, largest_file_bytes: 32505856, reserve_bytes: GiB, ...extra});
      const [k, kf] = await session({width: 1440, height: 900}, false, fixture(sharedBin(), {shared: true}));
      await k.goto(`${origin}/#files/shared/${P_SCANS}`);
      await k.locator('.pool-member').first().waitFor();
      // Which disk allows what is the service's decision: offline but not missing is not forgotten.
      assert.deepEqual(await rowButtons(k), [['Drain disk 1'], [], ['Drain disk 3']]);
      assert.equal(await diskRow(k, 2).locator('.pool-member-note').first().textContent(), 'Offline: the catalog reports “not_mounted”.');
      kf.loseStore(SC, 'path_missing');
      await k.locator('#refresh-pools').click();
      await k.getByRole('button', {name: 'Forget disk 2'}).waitFor();
      assert.deepEqual(await rowButtons(k), [['Drain disk 1'], ['Forget disk 2'], ['Drain disk 3']]);
      assert.equal(await diskRow(k, 2).locator('.pool-member-note').first().textContent(),
        'Offline: its folder is not there: the disk is not mounted, or it is gone. If the disk will not come back, forget it: its files are given up, and a list of them is kept.');
      await shot(k, 'pool-lost-disk-desktop', true);
      // Forget: the confirmation names the disk and what is lost, and needs a tick.
      await k.getByRole('button', {name: 'Forget disk 2'}).click();
      assert.equal(await k.locator('#action-title').textContent(), 'Forget disk 2?');
      assert.match(await k.locator('#action-description').textContent(),
        /^Disk 2 of “Scans” \(\/mnt\/disk-c\) is missing: its folder is not there: .* The files on it are given up: OKDisk does not bring them back, even if the disk returns\. Do this only when the disk will not come back\.$/);
      assert.equal(await g(k).locator('.notice.error').first().textContent(), 'Lost for good: 3 files, 284 MiB, as last recorded for this disk.');
      assert.match(await g(k).textContent(), /saves a list of the lost files \(path, size and SHA-256 of each\)\. You can download it from this page afterwards\./);
      assert.equal(await k.evaluate(() => document.activeElement.name), 'understood');
      await g(k).getByRole('button', {name: 'Forget disk'}).click();
      assert.equal(await g(k).isVisible(), true, 'Without the tick nothing is sent');
      assert.equal(posts(kf, `/api/pools/${P_SCANS}/forget`).length, 0);
      await g(k).getByLabel('I understand that the files on disk 2 are lost for good.').check();
      kf.refuseOnce('forget', 409, {error: 'forget_refused', message: 'the core refused to forget the member: refused: another store holds a retired copy of the directory'});
      await g(k).getByRole('button', {name: 'Forget disk'}).click();
      await alert(k).filter({hasText: 'The catalog refused to forget this disk, so nothing was changed and no list was kept.'}).waitFor();
      assert.match(await alert(k).textContent(), /\(the core refused to forget the member: refused: another store holds a retired copy of the directory\)$/);
      await shot(k, 'pool-forget-dialog-desktop');
      await submit(k, 'Forget disk');
      await flashed(k, 'Disk 2 forgotten. The list of its files is ready to download.');
      const forgot = k.locator('.pool-forgot');
      await forgot.waitFor();
      assert.equal(await forgot.locator('strong').textContent(), 'Disk 2 was forgotten.');
      assert.deepEqual(await forgot.locator('p').allTextContents(), [
        '3 files (284 MiB) were on it and are lost. The list of them is saved: download it to see what to bring back from elsewhere.',
        'Its store stays registered: 2 other directories still live on it. Remove it on the Stores page when you are sure.',
      ]);
      await k.waitForFunction(() => document.activeElement?.textContent === 'Download list of lost files');
      assert.deepEqual(posts(kf, `/api/pools/${P_SCANS}/forget`).map((c) => c[2]), [{member: 2, confirm: true}, {member: 2, confirm: true}]);
      assert.deepEqual((await members(k)).map((m) => m[0]), ['Disk 1', 'Disk 3']);
      const lostList = k.getByRole('list', {name: 'Lists of lost files'});
      assert.match(await lostList.textContent(), /^Disk 23 files, 284 MiB · \/mnt\/disk-c · forgotten .+Download$/);
      const pendingOps = k.getByRole('list', {name: 'Pending operations'}).getByRole('listitem').filter({has: k.locator('.pool-op-head')});
      assert.equal(await pendingOps.count(), 1, 'The folder delete that waited for the forgotten disk is closed');
      await k.locator('.pool-history summary').click();
      assert.match(await k.locator('.pool-history').textContent(), /Forget lost disk 2.*Done.*Disk 2, list of lost files: Applied.*Disk 2, forget: Applied.*Delete folder: Drafts.*A former disk: Closed, the disk left the shared directory/);
      const lostDownload = k.waitForEvent('download');
      await forgot.getByRole('button', {name: 'Download list of lost files'}).focus();
      await k.keyboard.press('Enter');
      const lostFile = await lostDownload;
      assert.match(lostFile.suggestedFilename(), new RegExp(`^lost-${P_SCANS}-m2-[0-9a-f]{32}\\.jsonl$`));
      const lostLines = (await fs.readFile(await lostFile.path(), 'utf8')).trim().split('\n').map((line) => JSON.parse(line));
      assert.deepEqual(lostLines.map((line) => line.type), ['header', 'file', 'file', 'file', 'summary']);
      await k.waitForFunction(() => document.activeElement?.textContent === 'Download list of lost files' && !document.activeElement.hasAttribute('aria-disabled'));
      await shot(k, 'pool-forgotten-desktop', true);
      // The list of shared directories shows every list, also those of a shared directory that is gone.
      await k.getByRole('navigation', {name: 'Shared directory location'}).getByRole('link', {name: 'Shared directories'}).click();
      await k.getByRole('table', {name: 'Shared directories'}).waitFor();
      assert.match(await k.getByRole('list', {name: 'Lists of lost files'}).textContent(), /^Scans · Disk 23 files, 284 MiB/);
      assert.equal(await k.locator('.pool-forgot').count(), 0, 'The notice of a forget stays on the page of its shared directory');
      const listDownload = k.waitForEvent('download');
      await k.getByRole('button', {name: /^Download the list of lost files of Scans · disk 2, forgotten /}).click();
      assert.equal((await listDownload).suggestedFilename(), lostFile.suggestedFilename());
      await shot(k, 'pools-lost-desktop', true);

      // Drain: each refusal in plain words; the bin is only given up when the box is ticked.
      await k.getByRole('link', {name: 'Raw photos', exact: true}).click();
      await k.getByRole('button', {name: 'Drain disk 2'}).waitFor();
      assert.deepEqual(await rowButtons(k), [['Drain disk 1'], ['Drain disk 2']]);
      await k.getByRole('button', {name: 'Drain disk 2'}).click();
      assert.equal(await k.locator('#action-title').textContent(), 'Drain disk 2?');
      assert.match(await k.locator('#action-description').textContent(),
        /^Move every file of disk 2 \(\/mnt\/disk-b\) to the other disks of “Raw photos”, one at a time, then take the disk out of the shared directory\. .*The store stays registered\.$/);
      assert.equal(await g(k).locator('#action-fields p').textContent(), 'On this disk: 2 files, 61.5 MiB. They go to the other disk, which needs room for them besides the reserve.');
      const drainButton = g(k).getByRole('button', {name: 'Drain disk'});
      kf.refuseOnce('drain', 507, noSpace({available_bytes: 52428800, largest_room_bytes: 52428800, members_available: 1}));
      await drainButton.click();
      await alert(k).filter({hasText: 'The other disks do not have room for this one. It holds 61.5 MiB in 2 files; the other disks that can take files now (1) have 50 MiB in all, after the reserve of 1 GiB on each. Free some space or add a disk. Nothing was changed. (not enough room'}).waitFor();
      kf.refuseOnce('drain', 507, noSpace({available_bytes: 73400320, largest_room_bytes: 20971520, members_available: 4}));
      await drainButton.click();
      await alert(k).filter({hasText: 'The largest file of this disk (31 MiB) fits on no other disk: the most room on one is 20 MiB after the reserve of 1 GiB.'}).waitFor();
      kf.refuseOnce('drain', 409, {error: 'operation_in_progress', message: `another operation that takes a disk out of this shared directory has not finished (${'e'.repeat(32)})`, operation: 'e'.repeat(32), kind: 'member_forget'});
      await drainButton.click();
      await alert(k).filter({hasText: 'A disk of this shared directory is being forgotten. Only one runs at a time: wait for it to finish, then try again. Nothing was changed.'}).waitFor();
      kf.setBin(P_RAW, 2, 2);
      await drainButton.click();
      await alert(k).filter({hasText: 'The Recycle bin holds 2 items deleted from disk 2. They cannot be moved, and are deleted for good when the disk leaves.'}).waitFor();
      const discard = g(k).getByLabel('Drain anyway, and delete the 2 items in the Recycle bin of disk 2 for good');
      assert.equal(await discard.isChecked(), false, 'The bin is never given up silently');
      await fits(k);
      await shot(k, 'pool-drain-bin-desktop');
      await drainButton.click();
      await until(() => posts(kf, `/api/pools/${P_RAW}/drain`).length === 5, 'the drain without the tick');
      await alert(k).filter({hasText: 'The Recycle bin holds 2 items'}).waitFor();
      await discard.check();
      await submit(k, 'Drain disk');
      await flashed(k, 'Draining disk 2. Its progress is shown in its row. The items in its Recycle bin are deleted for good when it leaves.');
      assert.deepEqual(posts(kf, `/api/pools/${P_RAW}/drain`).map((c) => c[2]), [...Array(5).fill({member: 2, discard_bin: false}), {member: 2, discard_bin: true}]);
      // Progress, in the row of the disk, updated by polling.
      const progress = diskRow(k, 2).locator('.pool-drain');
      await progress.waitFor();
      await k.waitForFunction(() => document.activeElement?.classList.contains('pool-drain'));
      assert.deepEqual(await diskRow(k, 2).locator('.pool-member-side .badge').allTextContents(), ['Online', 'Draining']);
      assert.deepEqual(await rowButtons(k), [[], []], 'One disk operation at a time');
      assert.equal(await progress.locator('.pool-drain-head .badge').textContent(), 'Moving files');
      assert.equal(await progress.locator('.pool-drain-figures').textContent(), '0 of 2 files moved (0 B of 61.5 MiB) · 2 files, 61.5 MiB to go');
      assert.equal(await progress.getByRole('progressbar').getAttribute('aria-valuenow'), '0');
      const drainOp = k.getByRole('list', {name: 'Pending operations'}).getByRole('listitem').filter({hasText: 'Drain disk 2'});
      assert.match(await drainOp.textContent(), /Drain disk 2.*Pending.*Disk 2, move files: in progress.*Disk 2, remove the empty disk: not tried yet/);
      kf.stepDrain(P_RAW, {files_done: 1, bytes_done: 32505856, current: '2026-12 Studio/IMG_0201.CR3'});
      await progress.locator('.pool-drain-figures').filter({hasText: '1 of 2 files moved (31 MiB of 61.5 MiB) · 1 file, 30.5 MiB to go'}).waitFor();
      assert.equal(await progress.locator('.pool-drain-current').textContent(), 'Moving “2026-12 Studio/IMG_0201.CR3”');
      assert.equal(await progress.getByRole('progressbar').getAttribute('aria-valuenow'), '50');
      kf.stepDrain(P_RAW, {state: 'stuck', current: undefined, error_code: 'error', error: 'the copy of "2026-12 Studio/IMG_0201.CR3" did not verify'});
      await progress.locator('.badge').filter({hasText: 'Stuck'}).waitFor({timeout: 8000});
      assert.equal(await progress.locator('.pool-drain-error').first().textContent(), 'Stuck, retried automatically: the copy of "2026-12 Studio/IMG_0201.CR3" did not verify');
      assert.equal(await progress.locator('.pool-drain-current').isHidden(), true);
      assert.match(await drainOp.textContent(), /Drain disk 2.*Stuck.*Disk 2, move files: failed 3 times, retried automatically: the copy of/, 'A new state draws the journal entries again');
      await k.waitForFunction(() => document.activeElement?.classList.contains('pool-drain'), null, {timeout: 1000});
      await shot(k, 'pool-drain-desktop', true);
      // Cancel with the keyboard: the button keeps focus while the progress is updated.
      await progress.getByRole('button', {name: 'Cancel the drain of disk 2'}).focus();
      kf.stepDrain(P_RAW, {state: 'waiting', error_code: 'unavailable', error: 'the store of member 1 is not available'});
      await progress.locator('.badge').filter({hasText: 'Waiting for a disk'}).waitFor({timeout: 8000});
      assert.equal(await progress.locator('.pool-drain-error').first().textContent(), 'Waiting: the store of member 1 is not available. It goes on by itself when the disk is back.');
      assert.equal(await k.evaluate(() => document.activeElement.getAttribute('aria-label')), 'Cancel the drain of disk 2', 'An update keeps the focus');
      await k.keyboard.press('Enter');
      assert.equal(await k.locator('#action-title').textContent(), 'Cancel the drain of disk 2?');
      assert.match(await k.locator('#action-description').textContent(), /What was moved stays on the other disks; the rest stays on disk 2, which stays in “Raw photos” and takes new files again\.$/);
      kf.refuseOnce('cancel', 503, {error: 'replica_unavailable', message: 'the file in transfer cannot be settled now: the store of member 1 is not available'});
      await g(k).getByRole('button', {name: 'Cancel drain'}).click();
      await alert(k).filter({hasText: 'The file that is being moved cannot be settled now, because a disk it needs is offline, so the drain goes on.'}).waitFor();
      await submit(k, 'Cancel drain');
      await flashed(k, 'Drain cancelled. 1 of 2 files was moved; the rest stays on disk 2.');
      await k.locator('.pool-drain-ended').waitFor();
      assert.match(await k.locator('.pool-drain-ended').textContent(), /^The drain of disk 2 ended .+ after 1 of 2 files was moved\. The rest stays on disk 2, which takes new files again\.$/);
      assert.equal(await progress.count(), 0);
      assert.deepEqual(await rowButtons(k), [['Drain disk 1'], ['Drain disk 2']]);
      assert.deepEqual(posts(kf, `/api/pools/${P_RAW}/drain/cancel`).map((c) => c[2]), [{}, {}]);
      const afterCancel = drainGets(kf);
      await k.waitForTimeout(2500);
      assert.equal(drainGets(kf), afterCancel, 'The poll stops with the drain');

      // A second drain: leaving the page stops the poll, a cancel that comes too late is
      // explained, and the end takes the disk out of the list.
      kf.setBin(P_RAW, 2, 0);
      await k.getByRole('button', {name: 'Drain disk 2'}).click();
      await submit(k, 'Drain disk');
      await progress.waitFor();
      await k.getByRole('navigation', {name: 'Shared directory location'}).getByRole('link', {name: 'Shared directories'}).click();
      await k.getByRole('table', {name: 'Shared directories'}).waitFor();
      const away = drainGets(kf);
      await k.waitForTimeout(2500);
      assert.equal(drainGets(kf), away, 'No poll while the page is not shown');
      await k.goBack();
      await progress.waitFor();
      await progress.getByRole('button', {name: 'Cancel the drain of disk 2'}).click();
      kf.stepDrain(P_RAW, {state: 'removing', files_done: 2, bytes_done: 64487424});
      await g(k).getByRole('button', {name: 'Cancel drain'}).click();
      await alert(k).filter({hasText: 'Every file is moved already. The empty disk is being taken out of the shared directory, which can no longer be cancelled.'}).waitFor();
      await press(k, 'Cancel');
      await progress.locator('.badge').filter({hasText: 'Removing the disk'}).waitFor();
      assert.equal(await progress.getByRole('button', {name: 'Cancel the drain of disk 2'}).isHidden(), true);
      assert.equal(await progress.locator('.pool-drain-figures').textContent(), 'Every file is moved (2 files, 61.5 MiB). The empty disk is being taken out of the shared directory.');
      assert.equal(await progress.getByRole('progressbar').getAttribute('aria-valuenow'), '100');
      kf.stepDrain(P_RAW, {state: 'done'});
      await flashed(k, 'Disk 2 is drained and has left “Raw photos”.');
      await k.locator('.pool-drain-ended').filter({hasText: 'Disk 2 was drained'}).waitFor();
      assert.match(await k.locator('.pool-drain-ended').textContent(), /^Disk 2 was drained .+: 2 files \(61\.5 MiB\) moved to the other disks, and the disk left the shared directory\. Its store stays registered\.$/);
      assert.deepEqual((await members(k)).map((m) => m[0]), ['Disk 1']);
      assert.deepEqual(await rowButtons(k), [[]], 'The last disk cannot be drained');
      await k.close();
      assert.equal(errors.length, 0, errors.map(String).join('\n'));

      for (const [width, height, tag] of [[390, 844, 'mobile'], [320, 740, 'small']]) {
        const [m, mf] = await session({width, height}, true, fixture(sharedBin(), {shared: true}));
        const snap = async (name, full = false) => { await fits(m); if (tag === 'mobile') await shot(m, `${name}-mobile`, full); else await noOverflow(m); };
        mf.loseStore(SC, 'path_missing');
        await m.goto(`${origin}/#files/shared/${P_SCANS}`);
        await m.getByRole('button', {name: 'Forget disk 2'}).waitFor();
        await snap('pool-lost-disk', true);
        await m.getByRole('button', {name: 'Forget disk 2'}).click();
        await g(m).getByLabel('I understand that the files on disk 2 are lost for good.').check();
        await snap('pool-forget-dialog');
        await submit(m, 'Forget disk');
        await m.locator('.pool-forgot').waitFor();
        await m.getByRole('list', {name: 'Lists of lost files'}).waitFor();
        await snap('pool-forgotten', true);
        await m.goto(`${origin}/#files/shared/${P_RAW}`);
        await m.getByRole('button', {name: 'Drain disk 2'}).click();
        mf.refuseOnce('drain', 507, noSpace({available_bytes: 52428800, largest_room_bytes: 52428800, members_available: 1}));
        await g(m).getByRole('button', {name: 'Drain disk'}).click();
        await alert(m).filter({hasText: 'The other disks do not have room for this one.'}).waitFor();
        await fits(m);
        await noOverflow(m);
        mf.setBin(P_RAW, 2, 3);
        await g(m).getByRole('button', {name: 'Drain disk'}).click();
        await g(m).getByLabel('Drain anyway, and delete the 3 items in the Recycle bin of disk 2 for good').waitFor();
        await snap('pool-drain-bin');
        await g(m).getByLabel('Drain anyway, and delete the 3 items in the Recycle bin of disk 2 for good').check();
        await submit(m, 'Drain disk');
        await m.locator('.pool-drain').waitFor();
        mf.stepDrain(P_RAW, {files_done: 1, bytes_done: 32505856, current: '2026-12 Studio/A folder with a rather long name for a narrow screen/IMG_0201.CR3'});
        await m.locator('.pool-drain-current').filter({hasText: 'IMG_0201'}).waitFor();
        await snap('pool-drain', true);
        await m.close();
        assert.equal(errors.length, 0, errors.map(String).join('\n'));
      }
      console.log('Shared directories: Chromium create dialog, lists, detail, file browser, bin, forget and drain of a disk, and narrow screens passed.');
    }
    if (sharedOnly) { await sharedFlows(); console.log(`Screenshots: ${out}`); return; }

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
    const storeACard = storeCard(desktop, 'replica-a');
    const storeBCard = storeCard(desktop, 'replica-b');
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
    // One directory holds all the data, so its slice is a full ring: click the band, not the hole.
    await desktop.locator('.insight-slice').first().click({position: {x: 118, y: 12}});
    await shown(desktop, 'Inside “Studio archive”');
    // Listed twice: in the breakdown and under Biggest items.
    await desktop.locator('.insight-row-name', {hasText: 'Storage map.pdf'}).waitFor({state: 'visible'});
    await desktop.locator('.biggest-path', {hasText: 'Storage map.pdf'}).waitFor({state: 'visible'});
    await press(desktop, 'All directories');
    await shown(desktop, 'Directory sizes by assigned stores');
    await nav.getByRole('link', {name: 'Stores'}).focus();
    await desktop.keyboard.press('Enter');
    // Wait for the Stores table itself: the Insights panel names the same store.
    await desktop.locator('#stores-table').getByText('/mnt/replica-c', {exact: true}).waitFor({state: 'visible'});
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
    // The hidden Insights panel still holds the store's card until its next refresh.
    await desktop.locator('#stores-table').getByText('/mnt/replica-c', {exact: true}).waitFor({state: 'detached'});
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
    await submit(desktop, 'Restore folder'); // The fixture folds the file deleted earlier into this item.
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
    await sharedFlows();
    console.log(`Chromium ${browser.version()}: desktop 1440×900; touch mobile 390×844 and 320×740. Contract, keyboard, errors, and overflow passed. Screenshots: ${out}`);
  } finally {
    if (browser) await browser.close();
    server.close();
  }
}
main().catch((e) => { console.error(e); process.exitCode = 1; });
