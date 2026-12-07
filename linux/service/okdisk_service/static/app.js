"use strict";
// The console is same-origin. Server-supplied text is never interpreted as markup.
const $ = (selector) => document.querySelector(selector);
const $$ = (selector) => [...document.querySelectorAll(selector)];
const svgNS = "http://www.w3.org/2000/svg";
const paths = {
  brand: "M3 9l9-5 9 5-9 5-9-5zm0 4 9 5 9-5m-18 4 9 5 9-5",
  activity: "M3 12h4l3-7 4 14 3-7h4", drive: "M4 8l2-4h12l2 4v10a2 2 0 0 1-2 2H6a2 2 0 0 1-2-2V8zm0 6h16m-12 3h.01m4 0h.01",
  folder: "M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2z",
  tool: "M21 6a5 5 0 0 1-6.2 6.2l-7.4 7.4a2.1 2.1 0 0 1-3-3l7.4-7.4A5 5 0 0 1 18 3l-3 3 3 3z",
  plug: "M9 3v5m6-5v5M7 8h10v3a5 5 0 0 1-10 0zm5 8v5", list: "M9 6h12M9 12h12M9 18h12M4 6h.01M4 12h.01M4 18h.01",
  refresh: "M20 11a8 8 0 1 0-2 6m2-13v7h-7", plus: "M12 5v14M5 12h14", chevron: "m9 5 7 7-7 7",
  trash: "M4 7h16m-14 0 1 13h10l1-13m-9 0V4h6v3m-5 3v6m4-6v6",
  code: "m8 6-6 6 6 6m8-12 6 6-6 6m-2-15-4 18", archive: "M4 4h16v5H4zm1 5h14v11H5zm5 4h4",
  swap: "M3 7h17m-4-4 4 4-4 4M21 17H4m4-4-4 4 4 4", edit: "m14 6 4 4M4 20l4-1 12-12-4-4L4 15z",
  file: "M6 3h8l4 4v14H6zm8 0v5h4M9 13h6m-6 4h5",
  "file-plus": "M6 3h8l4 4v14H6zm8 0v5h4m-9 7h6m-3-3v6",
  "folder-plus": "M3 7a2 2 0 0 1 2-2h4l2 2h8a2 2 0 0 1 2 2v9a2 2 0 0 1-2 2H5a2 2 0 0 1-2-2zm6 6h6m-3-3v6",
  upload: "M12 16V4m-5 5 5-5 5 5M4 15v5h16v-5", download: "M12 4v12m-5-5 5 5 5-5M4 15v5h16v-5",
};
function el(tag, text, cls) {
  const node = document.createElement(tag);
  if (text != null) node.textContent = String(text);
  if (cls) node.className = cls;
  return node;
}
function icon(name) {
  const svg = document.createElementNS(svgNS, "svg");
  for (const [key, value] of Object.entries({viewBox: "0 0 24 24", fill: "none", stroke: "currentColor",
    "stroke-width": "1.65", "stroke-linecap": "round", "stroke-linejoin": "round", "aria-hidden": "true", focusable: "false"})) {
    svg.setAttribute(key, value);
  }
  const path = document.createElementNS(svgNS, "path");
  path.setAttribute("d", paths[name]);
  svg.append(path);
  return svg;
}
function button(label, run, {cls, glyph, compact} = {}) {
  const node = el("button", compact ? null : label, cls);
  node.type = "button";
  if (glyph) node.prepend(icon(glyph));
  if (compact) { node.setAttribute("aria-label", label); node.title = label; }
  node.addEventListener("click", () => run(node));
  return node;
}
function link(label, href, glyph) {
  const node = el("a", label, "button");
  node.href = href;
  if (glyph) node.prepend(icon(glyph));
  return node;
}
function badge(label, tone = "") { return el("span", label, `badge ${tone}`); }
function titleCase(s) { return String(s).replace(/[_-]/g, " ").replace(/^./, (c) => c.toUpperCase()); }
function count(n, noun) { return `${n} ${noun}${n === 1 ? "" : "s"}`; }
function size(n) {
  if (!Number.isFinite(n) || n < 0) return "—";
  const units = ["B", "KiB", "MiB", "GiB", "TiB"];
  let i = 0;
  while (n >= 1024 && i < units.length - 1) { n /= 1024; i++; }
  return `${Number(n.toFixed(i ? 1 : 0))} ${units[i]}`;
}
function stamp(seconds) {
  return Number.isFinite(seconds) ? new Date(seconds * 1000).toLocaleString() : "—";
}
function render(target, node) { $(target).replaceChildren(node); }
function empty(glyph, title, description, action) {
  const wrap = el("div", null, "empty");
  const tile = el("span", null, "tile");
  tile.append(icon(glyph));
  wrap.append(tile, el("h3", title), el("p", description));
  if (action) wrap.append(action);
  return wrap;
}
function fail(target, title, error, retry) {
  render(target, empty("activity", title, error.message, button("Try again", retry, {glyph: "refresh"})));
}
function table(label, columns, rows) {
  const table = el("table", null, "table");
  table.setAttribute("aria-label", label);
  const head = table.createTHead().insertRow();
  for (const [name, cls] of columns) {
    const th = el("th", name, cls);
    th.scope = "col";
    head.append(th);
  }
  const body = table.createTBody();
  for (const row of rows) {
    const tr = body.insertRow();
    row.forEach((value, i) => {
      const td = tr.insertCell();
      if (columns[i][1]) td.className = columns[i][1];
      if (value instanceof Node) td.append(value);
      else td.textContent = value ?? "—";
    });
  }
  return table;
}

async function api(method, path, body, {raw = false, download = false} = {}) {
  const opts = {method, headers: {"X-OKDisk-Admin": "1"}, credentials: "omit", cache: "no-store"};
  if (body !== undefined) {
    opts.headers["Content-Type"] = raw ? "application/octet-stream" : "application/json";
    opts.body = raw ? body : JSON.stringify(body);
  }
  let res;
  try { res = await fetch(path, opts); }
  catch (_) { throw new Error("Could not reach the local service."); }
  if (res.ok && download) return res.blob();
  const data = await res.json().catch(() => null);
  if (!res.ok) {
    const error = new Error(data?.message || data?.error || `Request failed (${res.status}).`);
    error.status = res.status;
    error.code = data?.error;
    throw error;
  }
  return data;
}
let flashTimer;
function flash(text, isError = false) {
  const node = $("#flash");
  clearTimeout(flashTimer);
  node.classList.toggle("error", isError);
  node.hidden = false;
  node.textContent = text;
  flashTimer = setTimeout(() => { node.hidden = true; }, isError ? 11000 : 5200);
}
function formData(form) { return Object.fromEntries(new FormData(form)); }
function field(label, name, attrs = {}) {
  const wrap = el("label", label);
  const input = Object.assign(el("input"), {name, required: true}, attrs);
  wrap.append(input);
  return wrap;
}

// A single native modal provides focus trapping, Escape, validation, and safe cancellation.
const dialog = $("#action-dialog");
let activeAction, opener, actionPending = false;
function action({title, description, submit, fields = [], danger = false, run, done, progress = "Working…"}) {
  if (dialog.open) return;
  opener = document.activeElement;
  activeAction = {run, done, progress};
  $("#action-title").textContent = title;
  $("#action-description").textContent = description;
  $("#action-fields").replaceChildren(...fields);
  $("#action-error").hidden = true;
  $("#action-progress").hidden = true;
  $("#action-submit").className = danger ? "destructive" : "primary";
  $("#action-submit").textContent = submit;
  dialog.showModal();
  ($("#action-fields input") || $("#action-cancel")).focus();
}
$("#action-cancel").onclick = () => dialog.close();
dialog.addEventListener("cancel", (event) => { if (actionPending) event.preventDefault(); });
dialog.addEventListener("close", () => {
  if (opener?.isConnected && !opener.disabled) opener.focus();
  else if (document.activeElement === document.body) currentHeading()?.focus();
});
$("#action-form").addEventListener("submit", async (event) => {
  event.preventDefault();
  if (actionPending) return;
  const {run, done, progress} = activeAction;
  const error = $("#action-error");
  const pending = $("#action-progress");
  const data = formData(event.currentTarget);
  const controls = [...event.currentTarget.elements];
  error.hidden = true;
  pending.textContent = progress;
  pending.hidden = false;
  actionPending = true;
  controls.forEach((control) => { control.disabled = true; });
  let result;
  try { result = await run(data); }
  catch (err) { error.textContent = err.message; error.hidden = false; }
  finally {
    actionPending = false;
    controls.forEach((control) => { control.disabled = false; });
    pending.hidden = true;
  }
  if (error.hidden) {
    dialog.close();
    if (done) done(result);
  } else $("#action-submit").focus();
});

// Status is a snapshot, not a live heartbeat. Fetch other sections only when needed.
let statusRequest;
function metric(glyph, label, value, detail, tone) {
  const card = el("div", null, "card inset metric");
  const key = el("div", null, "metric-label");
  const tile = el("span", null, "tile");
  tile.append(icon(glyph));
  key.append(tile, el("span", label));
  card.append(key, el("strong", value, tone), el("small", detail));
  return card;
}
function address(host, port) { return `${host.includes(":") ? `[${host}]` : host}:${port}`; }
function renderStatus(status) {
  const svc = status.service || {};
  const core = status.core;
  const stores = core?.stores;
  const dirs = core?.dirs;
  const online = stores?.filter((store) => store.online).length;
  const offline = stores && stores.length - online;
  const issues = dirs?.filter((dir) => (dir.state && dir.state !== "ok") || dir.catalog_behind || dir.latest_unknown || dir.writable === false).length;
  const listener = svc.listener;
  const coreLabel = status.core_error || svc.cli_available === false ? "Unavailable" :
    core?.initialized === false ? "Not initialized" : core?.initialized === true ? "Ready" : "Unknown";
  const apiLabel = listener?.running ? "Listening" : listener?.error ? "Not running" : listener ? "Disabled" : "Unknown";
  const grid = el("div", null, "metric-grid");
  grid.append(
    metric("activity", "Catalog", coreLabel, dirs ? `${dirs.length} ${dirs.length === 1 ? "directory" : "directories"}` : "Catalog inventory unavailable", coreLabel === "Ready" ? "good" : "attention"),
    metric("drive", "Replica stores", stores ? `${online} of ${stores.length}` : "Unknown", !stores ? "Store inventory unavailable" : !stores.length ? "No stores registered" : offline ? `${online} online · ${offline} offline` : "All registered stores online", offline ? "attention" : ""),
    metric("plug", "User API", apiLabel, listener?.running ? address(listener.host, listener.port) : listener?.error || "Managed in API settings", listener?.running ? "good" : listener?.error ? "attention" : ""),
  );
  const section = el("div", null, "card");
  const head = el("div", null, "card-head");
  head.append(el("h2", "Attention"), el("p", "Items that may need an administrator’s help."));
  section.append(head);
  const flags = [];
  if (status.core_error) flags.push(`Catalog status unavailable: ${status.core_error.message || status.core_error.error || "unknown error"}.`);
  if (svc.cli_available === false) flags.push("The OKDisk command-line tool is unavailable.");
  if (offline) flags.push(`${count(offline, "store")} offline. See Stores for details.`);
  if (issues) flags.push(`${issues} ${issues === 1 ? "directory needs" : "directories need"} review. See Directory status below.`);
  if (listener?.error) flags.push(`Listener: ${listener.error}`);
  if (svc.running_job) flags.push(`Operation in progress: ${svc.running_job}. See Logs for details.`);
  if (flags.length) {
    const list = el("ul", null, "inset flags");
    for (const flag of flags) list.append(el("li", flag));
    section.append(list);
  } else if (stores?.length === 0) {
    section.append(empty("drive", "Start by registering a store", "Register a mounted disk or folder before creating your first directory.", link("Go to Stores", "#stores", "chevron")));
  } else if (dirs?.length === 0) {
    section.append(empty("folder", "No directories yet", "Create a directory to start storing files.", link("Go to Files", "#files", "chevron")));
  } else if (stores && dirs) {
    section.append(empty("activity", "Nothing needs attention", "No issues were reported in the latest status snapshot.", link("View operation logs", "#logs", "list")));
  } else section.append(empty("activity", "Health could not be determined", "Refresh status to check again."));
  $("#status-snapshot").replaceChildren(grid, section);
  if (dirs?.length) {
    const inventory = el("details", null, "card disclosure");
    const summary = el("summary", `Directory status (${dirs.length})`);
    summary.prepend(icon("folder"));
    inventory.append(summary, table("Directory status", [["Directory"], ["State", "state-col"], ["Stores online", "size-col"]], dirs.map((d) => [
      d.name || d.id, d.catalog_behind ? badge("Catalog behind", "attention") : badge(d.state ? titleCase(d.state) : "Unknown", d.state === "ok" && d.writable !== false && !d.latest_unknown ? "good" : "attention"), d.stores_online,
    ])));
    $("#status-snapshot").append(inventory);
  }
  const facts = $("#service-info");
  facts.replaceChildren();
  for (const [key, value] of [["CLI", svc.cli], ["State", svc.state], ["Service directory", svc.service_dir], ["Catalog ID", core?.catalog_id], ["Catalog kind", core?.kind], ["User API", apiLabel]]) {
    facts.append(el("dt", key), el("dd", value || "—"));
  }
  $("#status-raw").textContent = JSON.stringify(status, null, 2);
  $("#diagnostics").hidden = false;
  renderStores(stores, status.core_error);
  fillSelects(core || {});
  const maintenance = $("#maintenance-state");
  maintenance.textContent = svc.running_job ? "A maintenance operation is running. See Logs for its result." : "";
  maintenance.hidden = !svc.running_job;
}
function refreshStatus() {
  if (statusRequest) return statusRequest;
  $("#status-snapshot").setAttribute("aria-busy", "true");
  for (const sel of ["#refresh-status", "#refresh-stores"]) $(sel).disabled = true;
  statusRequest = api("GET", "/api/status").then(renderStatus).catch((error) => {
    fail("#status-snapshot", "Status unavailable", error, refreshStatus);
    fail("#stores-table", "Store inventory unavailable", error, refreshStatus);
    $("#diagnostics").hidden = true;
    fillSelects({});
    $("#maintenance-state").textContent = "Could not load directories or stores. Refresh from Status to try again.";
    $("#maintenance-state").hidden = false;
  }).finally(() => {
    $("#status-snapshot").setAttribute("aria-busy", "false");
    for (const sel of ["#refresh-status", "#refresh-stores"]) $(sel).disabled = false;
    statusRequest = null;
  });
  return statusRequest;
}
function entryLabel(glyph, label, detail) {
  const wrap = el("div", null, `entry ${glyph}`);
  const text = el("div", null, "entry-label");
  text.append(el("span", label));
  if (detail) text.append(el("small", detail));
  wrap.append(icon(glyph), text);
  return wrap;
}
function renderStores(stores, error) {
  if (!stores) return fail("#stores-table", "Store inventory unavailable", new Error(error?.message || "The service did not return a store list."), refreshStatus);
  if (!stores.length) return render("#stores-table", empty("drive", "No stores registered", "Use Register store to add a mounted disk or folder."));
  render("#stores-table", table("Registered stores", [["Store path"], ["Availability", "state-col"]], stores.map((s) => [
    entryLabel("drive", s.path || "Path unknown", [s.id, s.reason && titleCase(s.reason), s.shares_filesystem && "Shares a filesystem"].filter(Boolean).join(" · ")),
    s.online === true ? badge("Online", "good") : s.online === false ? badge("Offline", "attention") : badge("Unknown"),
  ])));
}
function selectOptions(select, options, placeholder, auto = false) {
  const old = select.value;
  select.replaceChildren(...(!auto || !options.length ? [Object.assign(el("option", placeholder), {value: ""})] : []),
    ...options.map(([value, name]) => Object.assign(el("option", name), {value})));
  if (options.some(([value]) => String(value) === old)) select.value = old;
}
function fillSelects(core) {
  const dirs = (core.dirs || []).map((d) => [d.id, `${d.name || d.id}${d.state && d.state !== "ok" ? ` · ${titleCase(d.state)}` : ""}`]);
  const stores = (core.stores || []).map((s) => [s.id, `${s.path || s.id}${s.online === false ? " · Offline" : ""}`]);
  $$(".dir-select").forEach((select) => selectOptions(select, dirs, dirs.length ? "Select directory" : "No directories available"));
  $$(".store-select").forEach((select) => selectOptions(select, stores, stores.length ? "Select store" : "No stores available"));
  $("#repair-form button").disabled = !dirs.length;
  $("#rebalance-form button").disabled = !dirs.length || stores.length < 2;
}
$("#refresh-status").onclick = refreshStatus;
$("#refresh-stores").onclick = refreshStatus;
$("#register-store").onclick = () => action({
  title: "Register store", description: "Enter the absolute path to a mounted disk or folder.", submit: "Register store",
  fields: [field("Store path", "path", {placeholder: "/mnt/replica-a"})],
  run: ({path}) => api("POST", "/api/stores", {path: path.trim()}),
  done: () => { flash("Store registered."); refreshStatus(); },
});

// File browser and Recycle bin. Encode path segments independently so nested paths stay nested.
const dirsURL = "/admin/files/v1/dirs";
const browser = {dirs: [], dir: null, path: "", entries: [], listVersion: 0, folderVersion: 0, binVersion: 0};
const dirURL = (id) => `${dirsURL}/${encodeURIComponent(id)}`;
const fileURL = (id, path) => `${dirURL(id)}/files/${path.split("/").map(encodeURIComponent).join("/")}`;
const joined = (parent, name) => parent ? `${parent}/${name}` : name;
const withoutSlashes = (path) => path.replace(/^\/+|\/+$/g, "");
function childName(value) {
  if (!value.trim() || value === "." || value === ".." || /[\\/\u0000-\u001f\u007f]/.test(value)) {
    throw new Error("Enter one name without slashes or control characters.");
  }
  return value;
}
function fileListState(busy, text) {
  $("#file-entries").setAttribute("aria-busy", String(busy));
  if (text) render("#file-entries", el("p", text, "inset muted"));
}
function setFileActions(disabled) {
  for (const sel of ["#new-folder", "#new-file", "#upload"]) $(sel).disabled = disabled;
}
async function refreshDirs(preferred) {
  const version = ++browser.listVersion;
  const folderVersion = ++browser.folderVersion;
  $("#file-controls").hidden = true;
  fileListState(true, "Loading directories…");
  try {
    const result = await api("GET", dirsURL);
    if (version !== browser.listVersion) return;
    browser.dirs = result.dirs;
    const next = browser.dirs.find((d) => String(d.id) === String(preferred ?? browser.dir?.id)) || browser.dirs[0];
    if (!next) {
      browser.dir = null;
      browser.path = "";
      render("#file-entries", empty("folder", "No directories yet", "Create a directory before adding folders or files."));
      return;
    }
    if (next.id !== browser.dir?.id) browser.path = "";
    browser.dir = next;
    const select = $("#file-dir");
    selectOptions(select, browser.dirs.map((d) => [d.id, d.name || d.id]), "Select directory", true);
    select.value = next.id;
    $("#file-controls").hidden = false;
    await browse(browser.path);
  } catch (error) {
    if (version === browser.listVersion) fail("#file-entries", "Directories unavailable", error, () => refreshDirs());
  } finally { if (folderVersion === browser.folderVersion) fileListState(false); }
}
function breadcrumbs() {
  const node = $("#breadcrumbs");
  const parts = browser.path ? browser.path.split("/") : [];
  const fragments = [browser.dir.name || browser.dir.id, ...parts];
  node.replaceChildren();
  fragments.forEach((label, i) => {
    if (i) node.append(icon("chevron"));
    if (i === fragments.length - 1) {
      const current = el("span", label);
      current.setAttribute("aria-current", "location");
      current.tabIndex = -1;
      node.append(current);
    } else node.append(button(label, () => browse(parts.slice(0, i).join("/"), true)));
  });
}
async function browse(path, moveFocus = false) {
  if (!browser.dir) return;
  const id = browser.dir.id;
  const version = ++browser.folderVersion;
  browser.path = withoutSlashes(path);
  browser.entries = [];
  const query = new URLSearchParams({path: browser.path});
  breadcrumbs();
  if (moveFocus) $("#breadcrumbs [aria-current]").focus();
  fileListState(true, "Loading folder…");
  setFileActions(true);
  try {
    const result = await api("GET", `${dirURL(id)}/browse?${query}`);
    if (version !== browser.folderVersion) return;
    browser.entries = result.entries;
    renderEntries(result.entries, id);
    setFileActions(false);
  } catch (error) {
    if (version === browser.folderVersion) fail("#file-entries", "Folder could not be loaded", error, () => browse(browser.path, true));
  } finally { if (version === browser.folderVersion) fileListState(false); }
}
function rowAction(label, glyph, run, danger = false) {
  return button(label, run, {glyph, compact: true, cls: `icon-button quiet${danger ? " danger-icon" : ""}`});
}
function renderEntries(entries, id) {
  if (!entries.length) return render("#file-entries", empty("folder", "This folder is empty", "Upload a file or create a new folder or empty file to get started."));
  const sorted = [...entries].sort((a, b) => Number(b.kind === "folder") - Number(a.kind === "folder") || a.name.localeCompare(b.name));
  render("#file-entries", table("Folder contents", [["Name"], ["Size", "size-col"], ["Actions", "row-actions"]], sorted.map((entry) => {
    const path = withoutSlashes(entry.path);
    const folder = entry.kind === "folder";
    const label = folder ? button(entry.name, () => browse(path, true), {glyph: "folder", cls: "text-button entry folder"}) : entryLabel("file", entry.name);
    const actions = el("div", null, "actions");
    if (folder) actions.append(rowAction(`Rename ${entry.name}`, "edit", () => renameFolder(id, entry, path)));
    else actions.append(rowAction(`Download ${entry.name}`, "download", (node) => downloadFile(id, path, entry.name, node)));
    actions.append(rowAction(`Delete ${entry.name}`, "trash", () => deleteEntry(id, entry, path), true));
    return [label, folder ? "—" : size(entry.size), actions];
  })));
}
$("#file-dir").onchange = (event) => {
  browser.dir = browser.dirs.find((d) => String(d.id) === event.target.value);
  browse("");
};
$("#refresh-files").onclick = () => browse(browser.path);
$("#add-dir").onclick = () => action({
  title: "New directory", description: "Create a top-level directory and choose how many copies it should keep.", submit: "Create directory",
  fields: [field("Directory name", "name", {placeholder: "Projects"}), field("Replicas", "replicas", {type: "number", min: 1, max: 64, step: 1, value: 2})],
  run: ({name, replicas}) => api("POST", dirsURL, {name: childName(name), replicas: Number(replicas)}),
  done: (result) => { flash("Directory created."); refreshDirs(result?.id ?? result?.dir?.id); },
});
$("#rename-dir").onclick = () => {
  const {id, name} = browser.dir;
  action({title: "Rename directory", description: `Change the name of “${name}”.`, submit: "Rename directory",
    fields: [field("Directory name", "name", {value: name})],
    run: (data) => api("PATCH", dirURL(id), {name: childName(data.name)}),
    done: () => { flash("Directory renamed."); refreshDirs(id); },
  });
};
$("#delete-dir").onclick = () => {
  const {id, name} = browser.dir;
  action({title: "Delete directory?", description: `This removes “${name}” and its contents from the file browser.`, submit: "Delete directory", danger: true,
    run: () => api("DELETE", dirURL(id)), done: () => { flash("Directory deleted."); refreshDirs(); },
  });
};
function createEntry(folder) {
  const id = browser.dir.id;
  const parent = browser.path;
  const noun = folder ? "folder" : "file";
  action({title: `New ${noun}`, description: folder ? "Create a folder in the current location." : "Create a zero-byte file in the current folder.", submit: `Create ${noun}`,
    fields: [field(folder ? "Folder name" : "File name", "name", {placeholder: folder ? "New folder" : "notes.txt"})],
    run: ({name}) => {
      const path = joined(parent, childName(name));
      if (browser.entries.some((entry) => entry.name === name)) throw new Error("An item with that name already exists here.");
      return folder ? api("POST", `${dirURL(id)}/folders`, {path}) : api("PUT", fileURL(id, path), new Blob(), {raw: true});
    },
    done: () => { flash(folder ? "Folder created." : "Empty file created."); browse(parent); },
  });
}
$("#new-folder").onclick = () => createEntry(true);
$("#new-file").onclick = () => createEntry(false);
$("#upload").onclick = () => {
  const id = browser.dir.id;
  const parent = browser.path;
  action({title: "Upload file", description: "Choose a file to upload to the current folder.", submit: "Upload file", progress: "Uploading file…",
    fields: [field("File to upload", "file", {type: "file"})],
    run: ({file, replace}) => {
      const name = childName(file.name);
      const existing = browser.entries.find((entry) => entry.name === name);
      if (existing?.kind === "folder") throw new Error("A folder already uses that name.");
      if (existing && !replace) {
        if (!$("#action-fields input[name=replace]")) {
          const confirmation = el("label", null, "check");
          confirmation.append(Object.assign(el("input"), {name: "replace", type: "checkbox"}), " Replace an existing file with the same name");
          $("#action-fields").append(confirmation);
        }
        throw new Error("A file already uses that name. Confirm replacement or choose another file.");
      }
      return api("PUT", fileURL(id, joined(parent, name)), file, {raw: true});
    },
    done: () => { flash("Upload complete."); browse(parent); },
  });
};
function renameFolder(id, entry, path) {
  const parent = browser.path;
  action({title: "Rename folder", description: `Change the name of “${entry.name}”.`, submit: "Rename folder",
    fields: [field("Folder name", "name", {value: entry.name})],
    run: ({name}) => name === entry.name ? null : api("PATCH", `${dirURL(id)}/folders`, {path, new_path: joined(parent, childName(name))}),
    done: () => { flash("Folder name saved."); browse(parent, true); },
  });
}
function deleteEntry(id, entry, path) {
  const parent = browser.path;
  const folder = entry.kind === "folder";
  action({title: folder ? "Delete folder?" : "Delete file?", description: `Remove “${entry.name}”${folder ? " and its contents" : ""}. Check the Recycle bin to restore deleted items.`, submit: folder ? "Delete folder" : "Delete file", danger: true,
    run: () => folder ? api("DELETE", `${dirURL(id)}/folders`, {path}) : api("DELETE", fileURL(id, path)),
    done: () => { flash(folder ? "Folder deleted." : "File deleted."); browse(parent, true); },
  });
}
async function downloadFile(id, path, name, control) {
  const previousLabel = control.getAttribute("aria-label");
  control.disabled = true;
  control.setAttribute("aria-label", `Downloading ${name}`);
  flash(`Preparing “${name}” for download…`);
  try {
    const blob = await api("GET", fileURL(id, path), undefined, {download: true});
    const href = URL.createObjectURL(blob);
    const anchor = Object.assign(el("a"), {href, download: name});
    document.body.append(anchor);
    anchor.click();
    anchor.remove();
    setTimeout(() => URL.revokeObjectURL(href), 30000);
    flash("Download ready.");
  } catch (error) { flash(error.message, true); }
  finally {
    control.disabled = false;
    control.setAttribute("aria-label", previousLabel);
  }
}
async function refreshBin() {
  const version = ++browser.binVersion;
  const container = $("#bin-entries");
  $("#refresh-bin").disabled = true;
  container.setAttribute("aria-busy", "true");
  render("#bin-entries", el("p", "Loading deleted items…", "inset muted"));
  try {
    const {items} = await api("GET", "/admin/bin");
    if (version !== browser.binVersion) return;
    if (!items.length) return render("#bin-entries", empty("trash", "Recycle bin is empty", "Deleted items will appear here when they can be restored."));
    render("#bin-entries", table("Deleted items", [["Original location"], ["Action", "row-actions"]], items.map((item) => {
      const dir = typeof item.dir === "object" ? item.dir?.name || item.dir?.id : browser.dirs.find((d) => d.id === item.dir)?.name || item.dir;
      const path = item.path || dir || String(item.id);
      const glyph = item.kind === "folder" || item.kind === "dir" || item.kind === "directory" ? "folder" : "file";
      const restore = button("Restore", () => action({title: "Restore item?", description: `Restore “${path}” to its original location.`, submit: "Restore item",
        run: () => api("POST", "/admin/bin/restore", {id: item.id}),
        done: () => { flash("Item restored."); refreshBin(); },
      }));
      restore.setAttribute("aria-label", `Restore ${path}`);
      return [entryLabel(glyph, path, path === dir ? "" : dir), restore];
    })));
  } catch (error) {
    if (version === browser.binVersion) fail("#bin-entries", "Recycle bin unavailable", error, refreshBin);
  } finally {
    if (version === browser.binVersion) {
      $("#refresh-bin").disabled = false;
      container.setAttribute("aria-busy", "false");
    }
  }
}
$("#refresh-bin").onclick = refreshBin;

// Existing maintenance, recovery, and operation endpoints.
const watched = new Set();
let jobsRequest, selectedJob;
function showJob(job, focus = false) {
  selectedJob = job.id;
  $("#job-detail").textContent = JSON.stringify(job, null, 2);
  $("#job-detail-card").hidden = false;
  if (focus) $("#job-detail").focus();
}
function refreshJobs() {
  if (jobsRequest) return jobsRequest;
  $("#refresh-jobs").disabled = true;
  jobsRequest = api("GET", "/api/jobs").then(({jobs}) => {
    if (!jobs.length) render("#jobs-table", empty("list", "No operations recorded", "Run a check or another maintenance task to see its result here.", link("Go to Maintenance", "#maintenance", "tool")));
    else render("#jobs-table", table("Operations", [["Operation"], ["State", "state-col"], ["Started", "date-col"]], jobs.map((job) => [
      button(titleCase(job.kind), () => showJob(job, true), {cls: "text-button", glyph: "list"}),
      badge(titleCase(job.state), job.state === "succeeded" ? "good" : job.state === "failed" ? "error" : "attention"), stamp(job.started_at),
    ])));
    const selected = jobs.find((job) => job.id === selectedJob);
    if (selected) showJob(selected);
    else $("#job-detail-card").hidden = true;
  }).catch((error) => fail("#jobs-table", "Operations unavailable", error, refreshJobs)).finally(() => {
    jobsRequest = null;
    $("#refresh-jobs").disabled = false;
  });
  return jobsRequest;
}
function watchJob(job, onDone) {
  if (watched.has(job.id)) return;
  watched.add(job.id);
  flash(`${titleCase(job.kind)} started. See Logs for details.`);
  refreshStatus();
  if (page() === "logs") refreshJobs();
  let failures = 0;
  const tick = async () => {
    let result;
    try { result = await api("GET", `/api/jobs/${encodeURIComponent(job.id)}`); }
    catch (error) {
      if (++failures < 4 && error.status !== 404) { setTimeout(tick, 2000); return; }
      watched.delete(job.id);
      flash(`Could not track ${job.kind}. Refresh Logs to check its result.`, true);
      return;
    }
    failures = 0;
    if (result.state === "running") { setTimeout(tick, 1000); return; }
    watched.delete(job.id);
    refreshStatus();
    if (page() === "logs") refreshJobs();
    if (result.state === "succeeded") flash(`${titleCase(job.kind)} finished.`);
    else flash(`${titleCase(job.kind)} failed: ${result.error?.message || result.error?.error || "see Logs"}.`, true);
    if (onDone) onDone(result);
  };
  setTimeout(tick, 500);
}
async function startJob(control, route, body = {}, done) {
  control.disabled = true;
  try { watchJob(await api("POST", route, body), done); }
  catch (error) { flash(error.message, true); }
  finally { control.disabled = false; }
}
function confirmJob(title, description, submit, route, body, done) {
  action({title, description, submit, danger: true, run: () => api("POST", route, body), done: (job) => watchJob(job, done)});
}
$("#refresh-jobs").onclick = refreshJobs;
$("#check-btn").onclick = (event) => startJob(event.currentTarget, "/api/check");
$("#repair-form").onsubmit = (event) => {
  event.preventDefault();
  startJob(event.submitter, "/api/repair", formData(event.currentTarget));
};
$("#rebalance-form").onsubmit = (event) => {
  event.preventDefault();
  const form = event.currentTarget;
  const data = formData(form);
  if (data.old_store === data.new_store) return flash("Choose two different stores.", true);
  const label = (name) => form.elements.namedItem(name).selectedOptions[0].textContent;
  confirmJob("Rebalance replicas?", `Move a replica of “${label("dir")}” from ${label("old_store")} to ${label("new_store")}.`, "Rebalance", "/api/rebalance", data);
};
let cleanupPlan;
$("#cleanup-plan-btn").onclick = (event) => startJob(event.currentTarget, "/api/cleanup/plan", {}, (job) => {
  if (job.state !== "succeeded" || !job.result?.plan_id) return;
  cleanupPlan = job.result.plan_id;
  const items = job.result.items || [];
  $("#cleanup-plan").hidden = false;
  $("#cleanup-plan-label").textContent = `${count(items.length, "item")} in plan ${cleanupPlan}`;
  $("#cleanup-plan-items").textContent = JSON.stringify(items, null, 2);
  $("#cleanup-confirm").checked = false;
  $("#cleanup-apply-btn").disabled = true;
});
$("#cleanup-confirm").onchange = (event) => { $("#cleanup-apply-btn").disabled = !event.target.checked; };
$("#cleanup-apply-btn").onclick = () => {
  if (!cleanupPlan || !$("#cleanup-confirm").checked) return;
  const planId = cleanupPlan;
  confirmJob("Apply cleanup?", "Apply the reviewed plan. Cleanup may permanently remove items.", "Apply cleanup", "/api/cleanup/apply", {plan_id: planId, confirm: true}, (job) => {
    if (job.state === "succeeded" && cleanupPlan === planId) { cleanupPlan = null; $("#cleanup-plan").hidden = true; }
  });
};
let candidatesRequest;
function refreshCandidates() {
  if (candidatesRequest) return candidatesRequest;
  render("#candidates-table", el("p", "Loading candidates…", "muted"));
  candidatesRequest = api("GET", "/api/recovery/candidates").then(({candidates}) => {
    selectOptions($("#candidate-select"), candidates.map((c) => [c.name, c.name]), candidates.length ? "Select candidate" : "No candidates available");
    const list = el("ul", null, "candidate-list");
    for (const c of candidates) list.append(el("li", `${c.name} · ${size(c.size)} · ${c.modified || "—"}`));
    render("#candidates-table", candidates.length ? list : el("p", "No recovery candidates yet.", "muted"));
  }).catch((error) => {
    selectOptions($("#candidate-select"), [], "No candidates available");
    render("#candidates-table", el("p", `Candidates unavailable: ${error.message}`, "error"));
  }).finally(() => { candidatesRequest = null; });
  return candidatesRequest;
}
$("#recovery").ontoggle = (event) => { if (event.target.open) refreshCandidates(); };
$("#rebuild-form").onsubmit = (event) => {
  event.preventDefault();
  const paths = formData(event.currentTarget).store_paths.split("\n").map((s) => s.trim()).filter(Boolean);
  startJob(event.submitter, "/api/recovery/rebuild", {store_paths: paths}, refreshCandidates);
};
$("#promote-form").onsubmit = (event) => {
  event.preventDefault();
  const form = event.currentTarget;
  const data = formData(form);
  confirmJob("Replace the live catalog?", `Promote “${data.candidate}”. The current catalog will be backed up.`, "Promote candidate", "/api/recovery/promote", data, (job) => {
    if (job.state === "succeeded") form.elements.namedItem("confirm").value = "";
    refreshCandidates();
  });
};
$("#discard-btn").onclick = () => {
  const candidate = $("#candidate-select").value;
  if (!candidate) return flash("Select a recovery candidate first.", true);
  action({title: "Discard candidate?", description: `Permanently delete “${candidate}”. This does not change the live catalog.`, submit: "Discard candidate", danger: true,
    run: () => api("POST", "/api/recovery/discard", {candidate}), done: () => { flash("Candidate discarded."); refreshCandidates(); },
  });
};

// Show only the address, port, and enable state. Leave unrelated listener limits intact.
const listenerForm = $("#listener-form");
const listenerFields = listenerForm.querySelector("fieldset");
let listenerConfig, listenerPending = false;
function renderListener(result) {
  listenerConfig = result.config;
  const {config, status} = result;
  listenerForm.elements.enabled.checked = config.enabled;
  listenerForm.elements.host.value = config.host;
  listenerForm.elements.port.value = config.port;
  $("#listener-status").textContent = status.running ? address(status.host, status.port) : status.error || "The listener is not running.";
  const badge = $("#listener-badge");
  badge.hidden = false;
  badge.textContent = status.running ? "Listening" : config.enabled ? "Not running" : "Disabled";
  badge.className = `badge ${status.running ? "good" : config.enabled ? "attention" : ""}`;
}
async function listenerTask(run) {
  if (listenerPending) return;
  listenerPending = true;
  $("#refresh-listener").disabled = true;
  listenerFields.disabled = true;
  try { await run(); }
  finally {
    listenerPending = false;
    $("#refresh-listener").disabled = false;
    listenerFields.disabled = !listenerConfig;
  }
}
function refreshListener() {
  return listenerTask(async () => {
    try { renderListener(await api("GET", "/api/listener")); }
    catch (error) {
      $("#listener-status").textContent = `Could not load listener settings: ${error.message}`;
      $("#listener-badge").hidden = true;
    }
  });
}
$("#refresh-listener").onclick = refreshListener;
listenerForm.onsubmit = (event) => {
  event.preventDefault();
  const data = formData(listenerForm);
  const {max_upload_bytes, allowed_hosts} = listenerConfig;
  listenerTask(async () => {
    try {
      renderListener(await api("PUT", "/api/listener", {enabled: data.enabled === "on", host: data.host.trim(), port: Number(data.port), max_upload_bytes, allowed_hosts}));
      flash("Listener settings saved.");
      refreshStatus();
    } catch (error) {
      flash(error.code === "tls_required" ? "This service does not accept plain HTTP on that address. Settings were not changed." : `Settings were not changed: ${error.message}`, true);
    }
  });
};

// Hash navigation keeps Back/Forward and deep links working without a router dependency.
const loaders = {status: refreshStatus, stores: refreshStatus, files: () => {}, maintenance: refreshStatus, api: refreshListener, logs: refreshJobs};
function page() {
  const part = location.hash.slice(1).split("/")[0];
  return Object.hasOwn(loaders, part) ? part : "status";
}
function currentHeading() { return $(`#${page()}-title`); }
function route(focus = false) {
  if (location.hash === "#main") { $("#main").focus(); return; }
  const current = page();
  const bin = location.hash === "#files/bin";
  $$('[data-panel]').forEach((view) => { view.hidden = view.dataset.panel !== current; });
  $$('[data-nav], [data-file-view]').forEach((nav) => {
    const active = nav.dataset.nav ? nav.dataset.nav === current : nav.dataset.fileView === (bin ? "bin" : "browse");
    if (active) nav.setAttribute("aria-current", "page");
    else nav.removeAttribute("aria-current");
  });
  $("#browser").hidden = bin;
  $("#bin").hidden = !bin;
  if (current === "files") {
    if (bin) refreshBin();
    else refreshDirs();
  } else loaders[current]();
  document.title = `${currentHeading().textContent} · OKDisk`;
  if (focus) {
    $("#flash").hidden = true;
    currentHeading().focus({preventScroll: true});
    window.scrollTo(0, 0);
  }
}
$$('[data-icon]').forEach((node) => node.append(icon(node.dataset.icon)));
$(".skip").onclick = (event) => { event.preventDefault(); $("#main").focus(); };
window.addEventListener("hashchange", () => route(true));
route();
