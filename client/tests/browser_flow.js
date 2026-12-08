// Body of an async WebKit evaluation. Drive the DOM without using application internals.
const client = mode === 'client';
const q = s => document.querySelector(s);
const all = s => [...document.querySelectorAll(s)];
const ready = () => q('#file-entries').getAttribute('aria-busy') === 'false';
const breadcrumb = () => q('#breadcrumbs [aria-current]')?.textContent;
const rowAction = label => `#file-entries button[aria-label="${label}"]`;
const openFolder = name => all('#file-entries button.entry').find(node => node.textContent === name);
const isVisible = node => Boolean(node?.getClientRects().length);
const assert = (ok, message) => { if (!ok) throw new Error(message); };
async function wait(check, description) {
  const deadline = Date.now() + 4500;
  while (Date.now() < deadline) {
    if (check()) return;
    await new Promise(resolve => setTimeout(resolve, 20));
  }
  throw new Error(`Timed out: ${description}; ${q('#action-error:not([hidden])')?.textContent || q('#mount-status')?.textContent || q('#file-entries')?.textContent || ''}`);
}
function click(selector) {
  const node = q(selector);
  assert(isVisible(node) && !node.disabled, `Cannot click ${selector}`);
  node.click();
}
function select(selector, label) {
  const node = q(selector);
  const item = [...node.options].find(option => option.textContent === label);
  assert(item && isVisible(node) && !node.disabled, `Cannot select ${label}`);
  node.value = item.value;
  node.dispatchEvent(new Event('change', {bubbles: true}));
}
function field(name, value) { q(`#action-fields input[name="${name}"]`).value = value; }
async function submit(after, message) {
  click('#action-submit');
  await wait(() => !q('#action-dialog').open && ready() && after(), message);
}

const traffic = [];
const originalFetch = window.fetch.bind(window);
const mountRequests = [];
const config = client ? await (await originalFetch('/ui/config')).json() : null;
let mounts = [], lastMountID = 0, fixtureMounts = true;

// Fixture successful mount/eject presentation without attaching a volume. The form
// also goes to the real C endpoint later; every file request uses real fetch.
async function mountResponse(request) {
  const path = new URL(request.url).pathname;
  const json = (body, status = 200) => new Response(JSON.stringify(body), {
    status, headers: {'Content-Type': 'application/json'},
  });
  if (path === '/ui/mounts' && request.method === 'GET') return json({mounts});
  assert(request.method === 'POST', `unexpected mount method: ${request.method}`);
  assert(config.token && request.headers.get('X-OKDisk-UI-Token') === config.token, 'invalid mount UI token');
  assert(request.headers.get('Content-Type')?.startsWith('application/x-www-form-urlencoded'), 'mount body is not URL-encoded');
  const params = new URLSearchParams(await request.text());
  const fields = Object.fromEntries(params);
  mountRequests.push([path, fields]);
  if (path === '/ui/mounts') {
    assert([...params.keys()].sort().join(',') === 'dir,name,path', 'unexpected mount form fields');
    const id = ++lastMountID;
    mounts = [{id, host: config.host, port: config.port, dir: fields.dir, path: fields.path,
      volume_name: fields.name, mountpoint: '/[fixture]/' + fields.name, status: 'mounted', can_eject: true}];
    return json({id, status: 'starting'}, 202);
  }
  assert([...params.keys()].join(',') === 'id' && fields.id === String(mounts[0]?.id), 'unexpected eject form');
  mounts[0].status = 'stopped';
  return json({id: mounts[0].id, status: 'stopping'}, 202);
}
window.fetch = (resource, options) => {
  const url = new URL(resource, location.href);
  const method = options?.method || 'GET';
  const headers = new Headers(options?.headers);
  traffic.push([method, url.origin, url.pathname, headers.get('X-OKDisk-UI-Token') !== null,
    headers.get('X-OKDisk-Admin'), headers.get('Content-Type')]);
  if (client && fixtureMounts && url.origin === location.origin && ['/ui/mounts', '/ui/unmount'].includes(url.pathname)) {
    return mountResponse(new Request(resource, options));
  }
  return originalFetch(resource, options);
};

await wait(() => isVisible(q('#browser')) && ready() && openFolder('First folder'), 'seed listing');
assert([...q('#file-dir').options].map(o => o.textContent).join('|') === 'Samples|Spare', 'seed directory selector');
const snapshot = () => ({
  heading: q('#browser-title').textContent,
  directories: [...q('#file-dir').options].map(o => o.textContent),
  breadcrumbs: all('#breadcrumbs button, #breadcrumbs [aria-current]').map(node => node.textContent),
  columns: all('#file-entries th').map(node => node.textContent),
  rows: all('#file-entries tbody tr').map(row => [row.cells[0].textContent, row.cells[1].textContent,
    [...row.querySelectorAll('[aria-label]')].map(node => node.getAttribute('aria-label'))]),
  styles: ['#browser', '.directory-bar', '.file-toolbar', '#breadcrumbs', '#file-entries table', '#file-entries button'].map(s => {
    const style = getComputedStyle(q(s));
    return [style.display, style.color, style.backgroundColor, style.borderRadius, style.fontFamily, style.fontSize, style.padding];
  }),
});
const root = snapshot();
select('#file-dir', 'Spare');
await wait(() => ready() && breadcrumb() === 'Spare', 'directory switch');
select('#file-dir', 'Samples');
await wait(() => ready() && openFolder('First folder'), 'switch back');
openFolder('First folder').click();
await wait(() => ready() && q(rowAction('Download seed.bin')), 'nested listing');
const nested = snapshot();
click('#breadcrumbs button');
await wait(() => ready() && breadcrumb() === 'Samples', 'breadcrumb back');

click('#add-dir');
field('name', 'Scratch ' + mode);
await submit(() => breadcrumb() === `Scratch ${mode}`, 'managed directory create and select');
click('#rename-dir');
field('name', 'Renamed ' + mode);
await submit(() => breadcrumb() === `Renamed ${mode}`, 'managed directory rename');
click('#new-folder');
field('name', 'folder / bad');
click('#action-submit');
await wait(() => isVisible(q('#action-error')) && q('#action-error').textContent.includes('without slashes'), 'name validation');
field('name', 'My folder');
await submit(() => openFolder('My folder'), 'create nested folder');
click(rowAction('Rename My folder'));
field('name', 'café +%');
await submit(() => openFolder('café +%'), 'rename folder');
openFolder('café +%').click();
await wait(() => ready() && breadcrumb() === 'café +%', 'enter renamed folder');
click('#new-file');
field('name', 'Empty');
await submit(() => q(rowAction('Download Empty')), 'create empty file');

const filename = 'Binary #%.bin';
function upload(bytes) {
  click('#upload');
  const transfer = new DataTransfer();
  transfer.items.add(new File([bytes], filename, {type: 'application/octet-stream'}));
  q('#action-fields input[type=file]').files = transfer.files;
}
const data = Uint8Array.from({length: 131075}, (_, i) => i % 251);
upload(data);
await submit(() => q(rowAction(`Download ${filename}`)), 'binary upload');
upload(data.map(x => 255 - x));
click('#action-submit');
await wait(() => isVisible(q('#action-error')) && q('#action-error').textContent.includes('Confirm replacement'), 'overwrite confirmation');
q('#action-fields input[name=replace]').click();
await submit(() => q('#flash').textContent === 'Upload complete.' && q(rowAction(`Download ${filename}`)), 'binary overwrite');

// Verify the real returned Blob and download attribute without writing into the user's Downloads.
const blobURL = URL.createObjectURL;
const anchorClick = HTMLAnchorElement.prototype.click;
let downloaded, downloadName;
URL.createObjectURL = blob => { downloaded = blob.arrayBuffer(); return blobURL.call(URL, blob); };
HTMLAnchorElement.prototype.click = function () { downloadName = this.download; };
try {
  click(rowAction(`Download ${filename}`));
  await wait(() => downloaded && downloadName, 'verified download');
  const bytes = new Uint8Array(await downloaded);
  assert(downloadName === filename && bytes.length === data.length && bytes.every((b, i) => b === 255 - data[i]), 'download bytes/name');
} finally {
  URL.createObjectURL = blobURL;
  HTMLAnchorElement.prototype.click = anchorClick;
}

const mountedDir = client ? q('#file-dir').value : null;
if (client) {
  assert(!q('#bin') && !q('[data-panel=maintenance]') && !q('#mountpoint') && !q('input[name=dir]'), 'client exposes no admin panel or manual mount fields');
  click('#mount-location');
  await wait(() => isVisible(q('#mount-table')) && q('#mount-list strong')?.textContent === 'café +%' &&
    q('#mount-list .badge')?.textContent === 'Attached to macOS', 'one-click nested mount status');
  assert(q('#mount-list').textContent.includes('File access depends on the permissions'), 'attach status is not a file access claim');
  assert([...q('#mount-source').options].some(o => o.textContent === 'Renamed client / café +%'), 'browsed folder appears in Mounts picker');
  click('#mount-list button');
  await wait(() => q('#mount-list .badge')?.textContent === 'Ejected', 'eject status');
  select('#mount-source', 'Spare');
  click('#start-mount-submit');
  await wait(() => q('#mount-list strong')?.textContent === 'Spare', 'mount available directory');
  click('#mount-list button');
  await wait(() => q('#mount-list .badge')?.textContent === 'Ejected', 'second eject');
  // Submit the same form to the real C route, using an isolated installation
  // with no sibling mount helper. A form/legacy-path error is not good enough.
  fixtureMounts = false;
  click('#start-mount-submit');
  await wait(() => q('#mount-status').textContent.includes('Could not start sibling okdisk-mount') &&
    q('#mount-list .badge')?.textContent === 'Failed' &&
    /^OKDisk - Spare - [0-9a-f]{16}$/.test(q('#mount-list strong')?.textContent),
    'real named attach route and helper error');
  click('[data-tab=browse]');
} else {
  assert(!q('#mount-location'), 'admin got a client mount control');
}

click(rowAction(`Delete ${filename}`));
assert(q('#action-description').textContent.includes('Recycle bin') === !client, 'delete help is host-specific');
click('#action-cancel');
assert(q(rowAction(`Download ${filename}`)), 'cancel must keep file');
click(rowAction(`Delete ${filename}`));
await submit(() => !q(rowAction(`Download ${filename}`)), 'delete file');
if (!client) {
  click('[data-file-view=bin]');
  await wait(() => isVisible(q('#bin')) && q('#bin-entries button[aria-label]'), 'admin recycle bin');
  const restore = all('#bin-entries button[aria-label]').find(node => node.getAttribute('aria-label')?.endsWith(filename));
  assert(restore, 'admin bin includes deleted file');
  restore.click();
  click('#action-submit');
  await wait(() => !q('#action-dialog').open && !isVisible(restore), 'admin restore');
  click('[data-file-view=browse]');
  await wait(() => isVisible(q('#browser')) && ready() && q(rowAction(`Download ${filename}`)), 'restored file in original folder');
}
click('#breadcrumbs button');
await wait(() => ready() && openFolder('café +%'), 'go to parent');
click(rowAction('Delete café +%'));
await submit(() => !openFolder('café +%'), 'delete folder');
click('#delete-dir');
await submit(() => ![...q('#file-dir').options].some(o => o.textContent === `Renamed ${mode}`), 'delete managed directory');

assert(traffic.every(([, origin]) => origin === location.origin), 'cross-origin request');
const writes = traffic.filter(([method]) => method !== 'GET');
if (client) {
  assert(traffic.every(([, , path, , admin]) => /^(\/v1\/dirs(?:\/|$)|\/ui\/(?:config|mounts|unmount)$)/.test(path) && !admin), 'unrelated/admin request');
  assert(writes.every(([, , , token]) => token), 'missing local UI token');
  const fileWrites = writes.filter(([, , path]) => path.startsWith('/v1/dirs'));
  assert(fileWrites.length === 10, 'expected ten real file-browser mutations');
  const uploads = fileWrites.filter(([method]) => method === 'PUT');
  assert(uploads.length === 3 && uploads.every(event => event[5] === 'application/octet-stream'), 'raw uploads');
} else {
  assert(writes.length >= 10, 'admin file writes not exercised');
  assert(writes.every(([, , , token, admin]) => !token && admin === '1'), 'admin headers changed');
}
return JSON.stringify({root, nested, mountedDir, mountRequests});
