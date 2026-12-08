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
  throw new Error(`Timed out: ${description}; ${q('#action-error:not([hidden])')?.textContent || q('#file-entries')?.textContent || ''}`);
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
window.fetch = (resource, options) => {
  const url = new URL(resource, location.href);
  const method = options?.method || 'GET';
  const headers = new Headers(options?.headers);
  traffic.push([method, url.origin, url.pathname, headers.get('X-OKDisk-UI-Token') !== null,
    headers.get('X-OKDisk-Admin'), headers.get('Content-Type')]);
  return originalFetch(resource, options);
};

await wait(() => isVisible(q('#browser')) && ready() && openFolder('First folder'), 'seed listing');
assert([...q('#file-dir').options].map(o => o.textContent).join('|') === 'Samples|Spare', 'seed directory selector');
function assertNoMountControls() {
  assert(!q('#mounts, #mount-location, #start-mount, #mountpoint'), 'mount UI is present');
  const controls = all('button, a, [role=button], input[type=submit]');
  assert(!controls.some(node => [node.textContent, node.title, node.value, node.getAttribute('aria-label')]
    .some(label => /\b(?:mounts?|unmount|eject)\b/i.test(label || ''))), 'mount action is present');
}
assertNoMountControls();
if (client) {
  assert(all('[data-tab]').map(node => node.dataset.tab).join('|') === 'browse|settings', 'unexpected client tabs');
  assert(!q('#bin, [data-panel=maintenance], input[name=dir]'), 'client exposes admin or manual directory controls');
}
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
assertNoMountControls();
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
  // Delete it again before removing the parent. The bin must expose the file only through the parent.
  click(rowAction(`Delete ${filename}`));
  await submit(() => !q(rowAction(`Download ${filename}`)), 'delete file again');
  click('#new-folder');
  field('name', 'Nested & empty');
  await submit(() => openFolder('Nested & empty'), 'create empty child folder');
}
click('#breadcrumbs button');
await wait(() => ready() && openFolder('café +%'), 'go to parent');
click(rowAction('Delete café +%'));
await submit(() => !openFolder('café +%'), 'delete folder');
if (!client) {
  const folder = 'café +%';
  const binLink = name => all('#bin-entries a').find(node => node.textContent === name);
  const binReady = () => q('#bin-entries').getAttribute('aria-busy') === 'false';
  click('[data-file-view=bin]');
  await wait(() => isVisible(q('#bin')) && binReady() && binLink(folder), 'grouped folder in bin');
  assert(all('#bin-entries tbody tr').length === 1, 'previously deleted file must not be separate');
  binLink(folder).click();
  await wait(() => binReady() && binLink('Nested & empty'), 'open folder in bin');
  assert(q('#bin-entries table').textContent.includes(filename) && q('#bin-entries table').textContent.includes('Empty'),
    'folder preview includes both earlier-deleted and live files');
  binLink('Nested & empty').click();
  await wait(() => binReady() && q('#bin-entries').textContent.includes('Folder is empty'), 'open nested bin folder');
  history.back();
  await wait(() => binReady() && binLink('Nested & empty'), 'browser back to parent bin folder');
  click(`#bin-entries button[aria-label="Restore ${folder}"]`);
  click('#action-submit');
  await wait(() => !q('#action-dialog').open && binReady() && q('#bin-entries').textContent.includes('Recycle bin is empty'),
    'one restore clears the entire group');
  click('[data-file-view=browse]');
  await wait(() => isVisible(q('#browser')) && ready() && openFolder(folder), 'restored folder in Files');
  openFolder(folder).click();
  await wait(() => ready() && q(rowAction(`Download ${filename}`)) && q(rowAction('Download Empty')),
    'both files restored by one action');
}
click('#delete-dir');
await submit(() => ![...q('#file-dir').options].some(o => o.textContent === `Renamed ${mode}`), 'delete managed directory');

assert(traffic.every(([, origin]) => origin === location.origin), 'cross-origin request');
const writes = traffic.filter(([method]) => method !== 'GET');
if (client) {
  assert(traffic.every(([, , path, , admin]) => /^(\/v1\/dirs(?:\/|$)|\/ui\/config$)/.test(path) && !admin), 'unrelated/admin request');
  assert(writes.every(([, , , token]) => token), 'missing local UI token');
  const fileWrites = writes.filter(([, , path]) => path.startsWith('/v1/dirs'));
  assert(fileWrites.length === 10, 'expected ten real file-browser mutations');
  const uploads = fileWrites.filter(([method]) => method === 'PUT');
  assert(uploads.length === 3 && uploads.every(event => event[5] === 'application/octet-stream'), 'raw uploads');
} else {
  assert(writes.length >= 10, 'admin file writes not exercised');
  assert(writes.every(([, , , token, admin]) => !token && admin === '1'), 'admin headers changed');
}
return JSON.stringify({root, nested});
