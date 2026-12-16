"use strict";
// The console is same-origin. Server-supplied text is never interpreted as markup.
const {$, $$, el, icon, button, link, badge, titleCase, count, size, stamp, render, empty, fail, table,
  flash, formData, field, initActions, entryLabel, selectOptions, createFileBrowser} = OKDiskWeb;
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
    error.purged = data?.purged;
    error.txid = data?.txid;
    error.data = data;
    throw error;
  }
  return data;
}
const action = initActions(currentHeading);

// Status feeds Stores and Maintenance. Fetch each section only when needed.
let statusRequest, lastCore = null;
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
  lastCore = core || null;
  renderStores(stores, status.core_error);
  fillSelects(core || {});
  const maintenance = $("#maintenance-state");
  maintenance.textContent = "";
  maintenance.hidden = true;
  if (svc.pool_registry && svc.pool_registry.loaded === false) {
    maintenance.textContent = `Shared directories are unavailable: ${svc.pool_registry.error || "the pool registry could not be loaded"}. The file is never overwritten; repair or remove it, then restart the service.`;
    maintenance.hidden = false;
  }
  if (svc.running_job_info?.id) watchJob(svc.running_job_info, null, {silent: true});
  else if (svc.running_job) watchJob({id: svc.running_job, kind: "operation", state: "running", started_at: Date.now() / 1000}, null, {silent: true});
}
function refreshStatus() {
  if (statusRequest) return statusRequest;
  $("#refresh-stores").disabled = true;
  statusRequest = api("GET", "/api/status").then(renderStatus).catch((error) => {
    lastCore = null;
    fail("#stores-table", "Store inventory unavailable", error, refreshStatus);
    fillSelects({});
    $("#maintenance-state").textContent = "Could not load directories or stores. Refresh Stores or reload to try again.";
    $("#maintenance-state").hidden = false;
  }).finally(() => {
    $("#refresh-stores").disabled = false;
    statusRequest = null;
  });
  return statusRequest;
}
function renderStores(stores, error) {
  if (!stores) return fail("#stores-table", "Store inventory unavailable", new Error(error?.message || "The service did not return a store list."), refreshStatus);
  if (!stores.length) return render("#stores-table", empty("drive", "No stores registered", "Use Register store to add a mounted disk or folder."));
  render("#stores-table", table("Registered stores", [["Store path"], ["Availability", "state-col"], ["Action", "row-actions"]], stores.map((s) => {
    const label = s.path || s.id;
    const isMissing = s.online === false && (s.reason === "path_missing" || s.reason === "marker_missing");
    const remove = button("Remove", () => action({
      title: "Remove store?",
      description: isMissing
        ? `Remove “${label}” from this catalog? This store is missing from disk, so any Recycle Bin directories assigned to it will be permanently deleted.`
        : `Remove “${label}” from this catalog? Files on the disk will not be erased.`,
      submit: "Remove store", danger: true,
      run: () => api("POST", "/api/stores/remove", {id: s.id, confirm: true}),
      done: async () => {
        cleanupPlan = null;
        cleanupPlanHasItems = false;
        $("#cleanup-plan").hidden = true;
        syncMaintenanceControls();
        flash("Store removed.");
        // A status snapshot already in flight may predate the removal.
        await statusRequest;
        await refreshStatus();
        if (page() === "stores" && document.activeElement === document.body) currentHeading()?.focus();
      },
    }));
    remove.setAttribute("aria-label", `Remove store ${label}`);
    return [
      entryLabel("drive", s.path || "Path unknown", [s.id, s.reason && titleCase(s.reason), s.shares_filesystem && "Shares a filesystem"].filter(Boolean).join(" · ")),
      s.online === true ? badge("Online", "good") : s.online === false ? badge("Offline", "error") : badge("Unknown"),
      remove,
    ];
  })));
}
function storeLabelById(id) {
  const s = (lastCore?.stores || []).find((st) => st.id === id);
  return s?.path || (id ? id.slice(0, 8) : "—");
}
function dirLabelById(id) {
  const all = [...maintenanceDirs(lastCore), ...(lastCore?.dirs || []), ...(lastCore?.trashed_dirs || []), ...(lastCore?.purged_dirs || [])];
  const d = all.find((item) => item.id === id);
  return d?.name || (id ? id.slice(0, 8) : "—");
}
function formatStoreOption(s) {
  const parts = [s.path || s.id];
  if (s.online === false) parts.push("Offline");
  if (s.shares_filesystem) parts.push("Shared filesystem");
  return parts.join(" · ");
}
function updateRebalanceFsWarning() {
  const warn = $("#rebalance-fs-warn");
  const newId = $("#rebalance-form select[name=new_store]").value;
  const st = (lastCore?.stores || []).find((s) => s.id === newId);
  if (st?.shares_filesystem) {
    warn.textContent = "Note: destination store shares a filesystem with another store, reducing fault isolation.";
    warn.hidden = false;
  } else {
    warn.textContent = "";
    warn.hidden = true;
  }
}
// Maintenance works on core directories. A shared directory is not one: its members are, so they
// are offered instead ("name · disk N").
function maintenanceDirs(core) {
  const plain = (core?.dirs || []).filter((d) => d.mode !== "shared");
  const members = (core?.pool_members || []).filter((d) => d.where === "live")
    .map((d) => ({...d, name: `${d.pool_name || d.pool || d.id} · disk ${d.seq ?? "?"}`}));
  return [...plain, ...members];
}
function updateRebalanceStores() {
  const stores = lastCore?.stores || [];
  const dirId = $("#rebalance-form .dir-select").value;
  const dir = maintenanceDirs(lastCore).find((d) => d.id === dirId);
  const oldSel = $("#rebalance-form select[name=old_store]");
  const newSel = $("#rebalance-form select[name=new_store]");
  let fromOpts, toOpts;
  if (dir && Array.isArray(dir.stores) && dir.stores.length > 0) {
    const memberSet = new Set(dir.stores);
    fromOpts = dir.stores.map((sid) => {
      const s = stores.find((st) => st.id === sid);
      return [sid, s ? formatStoreOption(s) : sid];
    });
    toOpts = stores.filter((s) => !memberSet.has(s.id) && s.online !== false).map((s) => [s.id, formatStoreOption(s)]);
  } else {
    const allOpts = stores.map((s) => [s.id, formatStoreOption(s)]);
    fromOpts = allOpts;
    toOpts = allOpts;
  }
  selectOptions(oldSel, fromOpts, fromOpts.length ? "Select store" : "No member stores available");
  selectOptions(newSel, toOpts, toOpts.length ? "Select store" : "No eligible destination stores");
  updateRebalanceFsWarning();
  syncMaintenanceControls();
}
function renderFrozenRebalances(core) {
  const box = $("#rebalance-frozen");
  const frozen = maintenanceDirs(core).filter((d) => d.active_transition);
  if (!frozen.length) {
    box.replaceChildren();
    box.hidden = true;
    return;
  }
  const nodes = [el("strong", `${count(frozen.length, "interrupted rebalance")} in progress`)];
  for (const d of frozen) {
    const t = d.active_transition;
    const row = el("div", null, "maint-frozen-row");
    const desc = el("span", `“${d.name || d.id}” (${titleCase(t.phase)}): ${storeLabelById(t.old_store)} → ${storeLabelById(t.new_store)}`);
    const resume = button("Resume", () => {
      confirmJob("Resume rebalance?", `Resume moving a replica of “${d.name || d.id}” from ${storeLabelById(t.old_store)} to ${storeLabelById(t.new_store)}.`,
        "Resume rebalance", "/api/rebalance", {dir: d.id, old_store: t.old_store, new_store: t.new_store});
    }, {cls: "primary resume-rebalance-btn"});
    row.append(desc, resume);
    nodes.push(row);
  }
  box.replaceChildren(...nodes);
  box.hidden = false;
}
function fillSelects(core) {
  const registeredIds = new Set((core.stores || []).map((s) => s.id));
  const active = maintenanceDirs(core).map((d) => [d.id, `${d.name || d.id}${d.state && d.state !== "ok" ? ` · ${titleCase(d.state)}` : ""}`]);
  const repairablePurged = (core.purged_dirs || []).filter((d) => !Array.isArray(d.stores) || !d.stores.length || d.stores.some((sid) => registeredIds.has(sid)));
  const archived = [
    ...(core.trashed_dirs || []).map((d) => [d.id, `${d.name || d.id} · In Recycle Bin`]),
    ...repairablePurged.map((d) => [d.id, `${d.name || d.id} · Deleted history (${d.id.slice(0, 8)})`]),
  ];
  const repair = [...active, ...archived];
  selectOptions($("#repair-form .dir-select"), repair, repair.length ? "Select directory" : "No directories available");
  selectOptions($("#rebalance-form .dir-select"), active, active.length ? "Select directory" : "No active directories available");
  renderFrozenRebalances(core);
  updateRebalanceStores();
}
$("#refresh-stores").onclick = refreshStatus;
$("#register-store").onclick = () => action({
  title: "Register store", description: "Enter the absolute path to a mounted disk or folder.", submit: "Register store",
  fields: [field("Store path", "path", {placeholder: "/mnt/replica-a"})],
  run: ({path}) => api("POST", "/api/stores", {path: path.trim()}),
  done: () => { flash("Store registered."); refreshStatus(); },
});

// What the service answers when a shared directory cannot do something, in plain words. The
// service's own message follows in brackets, word for word.
const SHARED_ERRORS = {
  replica_unavailable: "A disk this needs is offline, or an earlier operation on this shared directory is still being finished. Nothing was changed. Try again when the disk is back.",
  no_space: "No disk of this shared directory has room for this file. A file is stored whole on one disk, so it has to fit on a single disk. Free some space or add a disk.",
  insufficient_stores: "A shared directory needs at least 2 online stores.",
  member_error: "A disk of this shared directory failed its check or is missing from the catalog, so nothing is decided on what it holds. Run “Check shared directories” on the Maintenance page.",
  capacity_unavailable: "No disk of this shared directory is available now.",
  pool_registry_unavailable: "The list of shared directories could not be loaded, so none is served. The file is never overwritten: repair or remove it, then restart the service.",
  pool_journal_unavailable: "The journal of shared directory operations could not be used, so no shared directory is served. The file is never overwritten: repair or remove it, then restart the service.",
};
function explainShared(error, extra = {}) {
  const lead = extra[error.code] || SHARED_ERRORS[error.code];
  if (lead && !error.explained) {
    error.message = `${lead} (${error.message})`;
    error.explained = true;
  }
  return error;
}
// A move or copy to another directory has two ends and can stop half way through a folder: the
// service says how far it got in "transfer", so the sentence never claims that nothing changed.
function explainTransfer(error) {
  const report = error.data?.transfer;
  const arrived = (report?.copied || 0) + (report?.already_present || 0);
  const progress = arrived
    ? `${arrived} of ${count(report.files, "file")} ${arrived === 1 ? "is" : "are"} at the destination; the rest is still where it was. Send it again to continue.`
    : "No file was moved or copied.";
  return explainShared(error, {
    replica_unavailable: `A disk this needs is offline, or an earlier operation on a shared directory is still being finished. ${progress}`,
    no_space: `The destination has no room for this. In a shared directory a file is stored whole on one disk, so it has to fit on a single disk. ${progress}`,
  });
}
const isSharedDir = (id) => fileBrowser.directories().some((d) => d.id === id && d.mode === "shared");
const fileBrowser = createFileBrowser({
  // Requests that touch no shared directory report errors exactly as before.
  api: async (method, suffix, body, options) => {
    try { return await api(method, `/admin/files/v1/dirs${suffix}`, body, options); }
    catch (error) {
      const [, first, route] = suffix.split(/[/?]/);
      const dir = decodeURIComponent(first || "");
      if (route === "transfer") throw isSharedDir(dir) || isSharedDir(body?.to_dir) ? explainTransfer(error) : error;
      throw isSharedDir(dir) ? explainShared(error) : error;
    }
  },
  action, recycleBin: true,
  newDirectory: (created) => newDirectoryDialog({created}),
  sharedHref: (dir) => poolHref(dir.id),
});

// New directory: replicated (several copies of every file) or shared (one copy, spread over disks).
function storeFreeText(s) {
  if (s.online === false) return s.reason ? `Offline · ${titleCase(s.reason)}` : "Offline";
  const parts = [Number.isFinite(s.available_bytes) ? `${size(s.available_bytes)} free` : "Free space unknown"];
  if (s.writable === false) parts.push("Read-only");
  if (s.shares_filesystem) parts.push("Shares a filesystem");
  return parts.join(" · ");
}
function createError(error) {
  explainShared(error, {exists: "That name is already used by another directory."});
  if (error.data?.rolled_back === true) error.message += " Nothing was created.";
  const left = error.data?.leftover_members?.length;
  if (left) error.message += ` ${count(left, "member directory")} could not be removed again. They stay hidden; “Check shared directories” on the Maintenance page lists them.`;
  return error;
}
function newDirectoryDialog({created, shared = false} = {}) {
  let stores = null, storesRequest = null;
  const modes = el("fieldset", null, "choice");
  modes.append(el("legend", "Mode"));
  for (const [value, title, text] of [
    ["replicated", "Replicated", "Several copies of every file, each on its own store. A disk can die without losing anything."],
    ["shared", "Shared", "One copy of each file, spread over several disks to use their combined space."],
  ]) {
    const row = el("label", null, "choice-row");
    const words = el("span");
    words.append(el("strong", title), el("small", text));
    row.append(Object.assign(el("input"), {type: "radio", name: "mode", value, checked: (value === "shared") === shared}), words);
    modes.append(row);
  }
  const replicas = field("Replicas", "replicas", {type: "number", min: 1, max: 64, step: 1, value: 2});
  const sharedBox = el("div", null, "stack shared-create");
  const risk = el("p", null, "notice attention");
  risk.append(el("strong", "One copy only. "), "A shared directory keeps a single copy of each file, on one disk. If a disk dies, the files on it are lost for good; the files on the other disks stay. Use it for data you can afford to lose or still have elsewhere.");
  const checks = el("fieldset", null, "store-checks");
  checks.append(el("legend", "Disks (stores) to spread the files over"));
  const list = el("div", null, "store-check-list");
  const summary = el("p", null, "store-check-summary muted");
  summary.setAttribute("role", "status");
  const warn = el("p", null, "attention store-check-warn");
  warn.hidden = true;
  checks.append(list);
  sharedBox.append(risk, checks, summary, warn);

  const chosen = () => [...list.querySelectorAll("input[name=store]:checked")].map((input) => stores.find((st) => st.id === input.value)).filter(Boolean);
  function summarize() {
    const picked = chosen();
    const usable = stores.filter((st) => st.online !== false).length;
    const free = picked.reduce((sum, st) => sum + (Number.isFinite(st.available_bytes) ? st.available_bytes : 0), 0);
    summary.textContent = `${picked.length} of ${count(usable, "online store")} chosen · ${size(free)} free in all. At least 2.`;
    const notes = [];
    const sharing = picked.filter((st) => st.shares_filesystem);
    if (sharing.length) notes.push(`${sharing.map((st) => `“${st.path || st.id}”`).join(" and ")} ${sharing.length === 1 ? "shares its filesystem with another store" : "share a filesystem with another store"}: stores on one filesystem are one physical disk and fail together.`);
    const devices = new Set(picked.map((st) => Number.isFinite(st.fs_dev) ? `dev:${st.fs_dev}` : st.id));
    if (picked.length >= 2 && devices.size < 2) notes.push("The chosen stores are all on one filesystem: they add space but losing that one disk loses every file.");
    warn.textContent = notes.join(" ");
    warn.hidden = !notes.length;
  }
  function loadStores() {
    if (storesRequest) return storesRequest;
    list.replaceChildren(el("p", "Loading stores…", "muted store-check-note"));
    storesRequest = api("GET", "/api/insights").then((res) => {
      if (res.core_error) throw new Error(res.core_error.message || res.core_error.error || "The store list is unavailable.");
      stores = res.core?.stores || [];
      if (!stores.length) {
        list.replaceChildren(el("p", "No stores are registered. Register at least 2 stores first.", "muted store-check-note"));
        return;
      }
      list.replaceChildren(...stores.map((st) => {
        const row = el("label", null, `store-check${st.online === false ? " is-disabled" : ""}`);
        const words = el("span", null, "store-check-text");
        words.append(el("span", st.path || st.id), el("small", storeFreeText(st), st.shares_filesystem && st.online !== false ? "attention" : ""));
        const box = Object.assign(el("input"), {type: "checkbox", name: "store", value: st.id, checked: st.online !== false, disabled: st.online === false});
        box.onchange = summarize;
        row.append(box, words);
        return row;
      }));
      summarize();
    }).catch((error) => {
      stores = null;
      storesRequest = null;
      list.replaceChildren(el("p", `The stores could not be loaded: ${error.message}`, "error store-check-note"));
    });
    return storesRequest;
  }
  function showMode() {
    const isShared = modes.querySelector("input[value=shared]").checked;
    replicas.hidden = isShared;
    replicas.querySelector("input").disabled = isShared;
    sharedBox.hidden = !isShared;
    if (isShared) loadStores();
  }
  modes.onchange = showMode;
  showMode();
  action({
    title: "New directory", description: "Create a top-level directory and choose how many copies it should keep.", submit: "Create directory",
    fields: [field("Directory name", "name", {placeholder: "Projects"}), modes, replicas, sharedBox],
    run: async (data) => {
      const name = fileBrowser.childName(data.name);
      if (data.mode !== "shared") return api("POST", "/admin/files/v1/dirs", {name, replicas: Number(data.replicas)});
      if (!stores) throw new Error("The list of stores is not loaded yet. Wait a moment and try again.");
      const ids = chosen().map((st) => st.id);
      if (ids.length < 2) throw new Error("Choose at least 2 stores. A shared directory spreads its files over several disks.");
      try { return await api("POST", "/api/dirs", {name, mode: "shared", stores: ids}); }
      catch (error) { throw createError(error); }
    },
    done: (result) => {
      // The service names stores by id in its warnings; say the one that matters here in words.
      const warnings = (result?.warnings || []).filter((w) => w.code !== "no_redundancy");
      const extra = [...new Set(warnings.map((w) => w.code === "stores_share_filesystem"
        ? "One of its stores shares a filesystem with another store: stores on one filesystem are one physical disk and fail together."
        : w.message).filter(Boolean))];
      if (result?.mode === "shared") flash(`Shared directory created on ${count(result.members, "disk")}. It keeps one copy of each file.${extra.length ? ` ${extra.join(" ")}` : ""}`);
      else flash("Directory created.");
      created?.(result);
    },
  });
}

// Recycle bin is admin-only. A hash identifies the trash item and the relative folder within it.
const binHome = "#files/bin";
const isBinRoute = () => location.hash === binHome || location.hash.startsWith(`${binHome}/`);
const binHref = (id, path = "") => `${binHome}/${encodeURIComponent(id)}${path ? `/${encodeURIComponent(path)}` : ""}`;
let binVersion = 0;
function binEntry(glyph, label, detail, href) {
  const node = entryLabel(glyph, label, detail);
  if (href) {
    const anchor = el("a", label);
    anchor.href = href;
    node.querySelector(".entry-label span").replaceWith(anchor);
  }
  return node;
}
// A shared directory is in the bin as one row, and so are the parts of a folder that one delete
// removed from several of its disks: restoring or deleting the row acts on all of it.
const isPoolBinRow = (item) => item.mode === "shared" && item.kind === "dir";
function binRestore(item, label) {
  const folder = item.kind !== "file";
  const pool = isPoolBinRow(item);
  const restored = () => {
    if (!isBinRoute()) return;
    if (location.hash.startsWith(`${binHref(item.id)}/`) || location.hash === binHref(item.id)) {
      history.replaceState(null, "", binHome);
      route();
      currentHeading().focus({preventScroll: true});
    } else refreshBin();
  };
  const restore = button(pool ? "Restore" : folder ? "Restore folder" : "Restore", () => pool
    ? restorePoolDialog({id: item.dir, name: label}, {
      send: (body) => api("POST", "/admin/bin/restore", {id: item.id, ...body}),
      done: (result) => { flash(poolRestoredText(result)); restored(); },
    })
    : action({
      title: folder ? "Restore folder?" : "Restore item?",
      description: `Restore “${label}”${folder ? " and its contents" : ""} to its original location.`,
      submit: folder ? "Restore folder" : "Restore item",
      run: () => api("POST", "/admin/bin/restore", {id: item.id}).catch((error) => {
        throw item.mode !== "shared" ? error : explainShared(error, {
          conflict: `“${label}” was not restored: something already exists at that place in “${item.dir_name || item.dir}”. A restore never overwrites or merges. Move or delete what is there, then restore again.`,
          replica_unavailable: "Nothing was restored: a disk that holds part of this item is offline, or an earlier operation on this shared directory is still being finished. Try again when the disk is back.",
        });
      }),
      done: () => { flash("Item restored."); restored(); },
    }));
  restore.setAttribute("aria-label", `Restore ${label}`);
  return restore;
}
function binSnapshot(item) {
  const dir = item.dir_name || item.dir;
  const deleted = item.deleted_at && `Deleted ${stamp(item.deleted_at)}`;
  const version = item.deleted_generation ? `Generation ${item.deleted_generation}` : `Bin ID ${item.id.slice(0, 8)}`;
  if (item.mode !== "shared") return [dir, deleted, version].filter(Boolean).join(" · ");
  if (Number.isFinite(item.member)) return [dir, `Shared · disk ${item.member}`, deleted, version].filter(Boolean).join(" · ");
  const disks = Array.isArray(item.members) ? item.members.length : item.members;
  const pending = item.pending_members > 0 && `${count(item.pending_members, "disk")} offline: ${item.pending_members === 1 ? "its part follows when it returns" : "their parts follow when they return"}`;
  // The totals leave out a disk that has not taken the delete yet, so they are not shown then.
  const held = !pending && Number.isFinite(item.files) && `${count(item.files, "file")}, ${size(item.size)}`;
  return (isPoolBinRow(item)
    ? ["Shared directory", disks && count(disks, "disk"), held, deleted, pending]
    : [dir, "Shared", disks && `on ${count(disks, "disk")}`, held, deleted, pending]).filter(Boolean).join(" · ");
}

function binActions(item, label) {
  const buttons = el("div", null, "actions");
  const purged = () => {
    if (!isBinRoute()) return;
    if (location.hash === binHref(item.id) || location.hash.startsWith(`${binHref(item.id)}/`)) {
      history.replaceState(null, "", binHome);
      route();
      currentHeading()?.focus({preventScroll: true});
    } else refreshBin();
  };
  const remove = button("Delete permanently", () => isPoolBinRow(item) ? purgePoolDialog({id: item.dir, name: label}, {
    send: () => deleteFromBin("purge", {id: item.id}),
    done: (result) => { flash(poolPurgedText(result)); purged(); },
  }) : action({
    title: "Delete permanently?",
    description: `Permanently delete “${label}”${item.kind === "dir" ? " and all its contents, including items deleted separately from it" : item.kind === "folder" ? " and its contents" : ""}? ${binSnapshot(item)}. This cannot be undone.`,
    submit: "Delete permanently", danger: true,
    run: () => deleteFromBin("purge", {id: item.id}),
    done: () => { flash("Item permanently deleted."); purged(); },
  }), {cls: "destructive"});
  remove.setAttribute("aria-label", `Delete permanently: ${label}`);
  buttons.append(binRestore(item, label), remove);
  return buttons;
}

async function deleteFromBin(op, fields = {}) {
  try {
    return await api("POST", `/admin/bin/${op}`, {confirm: true, ...fields});
  } catch (error) {
    if (isBinRoute()) refreshBin();
    if (op === "empty") {
      error.message = Number.isInteger(error.purged)
        ? `${count(error.purged, "item")} confirmed permanently deleted. ${error.message}`
        : `Could not confirm that the bin was emptied. Some items might already be deleted. ${error.message}`;
    }
    if (error.txid) error.message += ` Transaction: ${error.txid}.`;
    throw error;
  } finally {
    cleanupPlan = null;
    cleanupPlanHasItems = false;
    $("#cleanup-plan").hidden = true;
    syncMaintenanceControls();
  }
}

$("#empty-bin").onclick = () => action({
  title: "Empty Recycle Bin?",
  description: "Permanently delete everything in the Recycle Bin, including deleted folders and their contents? This cannot be undone.",
  submit: "Empty Recycle Bin", danger: true,
  progress: "Emptying Recycle Bin…",
  run: () => deleteFromBin("empty"),
  done: ({purged}) => {
    flash(purged ? `${count(purged, "item")} permanently deleted.` : "Recycle Bin is already empty.");
    if (isBinRoute()) {
      refreshBin();
      currentHeading()?.focus({preventScroll: true});
    }
  },
});

async function refreshBin() {
  const version = ++binVersion;
  const container = $("#bin-entries");
  const [, , id, encoded, ...extra] = location.hash.slice(1).split("/");
  $("#refresh-bin").disabled = true;
  const emptyBin = $("#empty-bin");
  emptyBin.disabled = true;
  emptyBin.hidden = Boolean(id);
  container.setAttribute("aria-busy", "true");
  const binCrumb = (name, href) => Object.assign(el("a", name), {href});
  $("#bin-breadcrumbs").replaceChildren(...(id ? [binCrumb("Recycle bin", binHome)] : []));
  render("#bin-entries", el("p", "Loading deleted items…", "inset muted"));
  try {
    if (id) {
      if (extra.length || !/^[0-9a-f]{32}$/.test(id)) throw new Error("Invalid recycle bin location.");
      const path = encoded ? decodeURIComponent(encoded) : "";
      const item = await api("GET", `/admin/bin/${id}/browse?${new URLSearchParams({path})}`);
      if (version !== binVersion) return;
      const label = item.original_path || item.dir_name;
      const parts = item.path ? item.path.split("/") : [];
      const nav = [binCrumb("Recycle bin", binHome)];
      const crumbs = [label, ...parts];
      crumbs.forEach((name, i) => {
        const current = i === crumbs.length - 1;
        const crumb = current ? el("span", name) : binCrumb(name, binHref(id, parts.slice(0, i).join("/")));
        if (current) crumb.setAttribute("aria-current", "location");
        nav.push(icon("chevron"), crumb);
      });
      $("#bin-breadcrumbs").replaceChildren(...nav);
      const rows = item.entries.map((entry) => [
        binEntry(entry.kind, entry.name, null, entry.kind === "folder" ? binHref(id, entry.path) : null),
        entry.kind === "file" ? size(entry.size) : "—",
      ]);
      const intro = el("div", null, "inset split bin-preview");
      const summary = el("div", null, "bin-preview-meta");
      summary.append(el("p", item.kind === "dir" ? "This preview shows what will return to Files. Items deleted separately from this directory will return to the Recycle bin." :
        "Restore the deleted folder to recover the files and subfolders shown here.", "muted"),
      el("p", binSnapshot(item), "bin-snapshot"));
      if (item.incomplete) summary.append(el("p", "This preview may be incomplete: a disk has not reached the Recycle bin yet, or could not be read.", "attention"));
      intro.append(summary, binActions(item, label));
      container.replaceChildren(intro, rows.length ? table("Deleted folder contents", [["Name"], ["Size", "size-col"]], rows) :
        empty("folder", "Folder is empty", "There are no items in this folder."));
    } else {
      const {items} = await api("GET", "/admin/bin");
      if (version !== binVersion) return;
      emptyBin.disabled = !items.length;
      if (!items.length) return render("#bin-entries", empty("trash", "Recycle bin is empty", "Deleted items will appear here when they can be restored."));
      render("#bin-entries", table("Deleted items", [["Original location"], ["Actions", "row-actions"]], items.map((item) => {
        const dir = item.dir_name || item.dir;
        const label = item.path || dir || String(item.id);
        const folder = item.kind === "folder" || item.kind === "dir" || item.kind === "directory";
        const detail = item.pool_member_unregistered ? `${binSnapshot(item)} · Left over from a shared directory that is not in the registry` : binSnapshot(item);
        return [binEntry(folder ? "folder" : "file", label, detail, folder ? binHref(item.id) : null), binActions(item, label)];
      })));
    }
  } catch (error) {
    if (version === binVersion) fail("#bin-entries", "Recycle bin unavailable", error, refreshBin);
  } finally {
    if (version === binVersion) {
      $("#refresh-bin").disabled = false;
      container.setAttribute("aria-busy", "false");
    }
  }
}
$("#refresh-bin").onclick = refreshBin;

// Shared directories (pools): the list of all of them in any state, and the page of one, with its
// disks, capacity, pending operations and the operations the service allows in its state.
const poolsHome = "#files/shared";
const isPoolRoute = () => location.hash === poolsHome || location.hash.startsWith(`${poolsHome}/`);
const poolHref = (id) => `${poolsHome}/${encodeURIComponent(id)}`;
let poolVersion = 0;
function forgetCleanupPlan() {
  cleanupPlan = null;
  cleanupPlanHasItems = false;
  $("#cleanup-plan").hidden = true;
  syncMaintenanceControls();
}
function poolStateBadge(p) {
  if (p.state === "live") return p.health === "degraded" ? badge("Degraded", "attention") : p.health === "ok" ? badge("OK", "good") : badge("State unknown");
  if (p.state === "deleted") return badge("In Recycle bin");
  if (p.state === "purging") return badge("Being deleted", "attention");
  if (p.state === "needs_review") return badge("Needs review", "error");
  return badge(titleCase(p.state || "unknown"));
}
function poolPendingText(p) {
  const parts = [];
  if (p.stuck_operations) parts.push(`${count(p.stuck_operations, "operation")} stuck`);
  if (p.waiting_operations) parts.push(`${count(p.waiting_operations, "operation")} waiting for a disk`);
  const other = (p.pending_operations || 0) - (p.stuck_operations || 0) - (p.waiting_operations || 0);
  if (other > 0) parts.push(`${count(other, "operation")} pending`);
  return parts.join(" · ");
}
const pendingDisks = (result) => result?.pending_members > 0 ? ` ${count(result.pending_members, "disk")} could not take the change yet; it follows automatically.` : "";
// What is still owed to a disk that is away (and whether the shared directory is read-only
// meanwhile) is on its page; the message only says that something is.
const poolRestoredText = (result) => `Shared directory restored.${pendingDisks(result)}`;
function poolPurgedText(result) {
  return result?.removed || result?.state === "purged" ? "Shared directory permanently deleted."
    : `Permanent delete started.${pendingDisks(result)}`;
}
// Restore of a deleted shared directory, or of all of one under review. A restore never takes a
// name that is in use: the service then suggests another one, which is offered here.
function restorePoolDialog(p, {send, done, reviewing = false}) {
  action({
    title: reviewing ? "Restore all of it?" : "Restore shared directory?",
    description: reviewing
      ? `Bring every part of “${p.name}” back from the Recycle bin, so that it is one live shared directory again.`
      : `Restore “${p.name}” with everything in it. It is served again at once. The part on a disk that is offline follows when that disk returns; until then it is read-only.`,
    submit: reviewing ? "Restore all" : "Restore shared directory",
    run: async (data) => {
      try { return await send(data.name ? {name: fileBrowser.childName(data.name)} : {}); }
      catch (error) {
        const suggested = error.data?.suggested_name;
        if (error.status !== 409 || !suggested) throw explainShared(error);
        if (!$("#action-fields input[name=name]")) $("#action-fields").append(field("Restore under this name", "name", {value: suggested}));
        error.message = `The name “${data.name || p.name}” is in use by another directory, and a restore never takes a name that is in use. Restore it under another name: “${suggested}” is free. (${error.message})`;
        throw error;
      }
    },
    done,
  });
}
// Permanent delete needs an explicit tick besides the button.
function purgePoolDialog(p, {send, done}) {
  const confirm = el("label", null, "check");
  confirm.append(Object.assign(el("input"), {type: "checkbox", name: "understood", required: true}), ` I understand that every file of “${p.name}” is deleted for good.`);
  action({
    title: "Delete permanently?",
    description: `Permanently delete the shared directory “${p.name}” and everything in it, on every disk. This cannot be undone. Disk space returns after the next cleanup.`,
    submit: "Delete permanently", danger: true, fields: [confirm],
    run: async () => {
      try { return await send(); }
      catch (error) { throw explainShared(error); }
      finally { forgetCleanupPlan(); }
    },
    done,
  });
}
const POOL_OP_LABELS = {
  folder_delete: "Delete folder", folder_rmdir: "Remove empty folder", folder_rename: "Rename folder",
  move_overwrite: "Move over a file on another disk", pool_delete: "Delete shared directory",
  pool_restore: "Restore shared directory", pool_purge: "Delete permanently", pool_rename: "Rename shared directory",
  member_forget: "Forget lost disk", member_drain: "Drain disk",
};
// The steps of a forget and of a drain all run on one disk, so their rows also say which step.
const DISK_STEP_LABELS = {lost_export: "list of lost files", dir_forget: "forget", store_unregister: "remove the store from the catalog",
  drain_move: "move files", drain_remove: "remove the empty disk"};
const POOL_STEP_RESULTS = {member_gone: "Closed, the disk left the shared directory"};
const POOL_OP_STATES = {done: ["Done", "good"], pending: ["Pending", ""], waiting: ["Waiting for a disk", "attention"], stuck: ["Stuck", "error"]};
const POOL_STEP_WAITS = {unavailable: "waiting for its disk to return", pool_state: "waiting: this part is in the Recycle bin"};
function poolOpTitle(op) {
  const args = op.args || {};
  const target = [args.path, args.new_path].filter(Boolean).join(" → ") || args.name || "";
  const what = POOL_OP_LABELS[op.kind] || titleCase(op.kind || "operation");
  if ((op.kind === "member_forget" || op.kind === "member_drain") && args.seq) return `${what} ${args.seq}`;
  return target ? `${what}: ${target}` : what;
}
function poolOpItem(op) {
  const stuck = op.state === "stuck";
  const item = el("li", null, `pool-op${stuck ? " is-stuck" : ""}`);
  const head = el("div", null, "pool-op-head");
  const [label, tone] = POOL_OP_STATES[op.state] || [titleCase(op.state || "unknown"), ""];
  const meta = el("span", null, "pool-op-meta");
  meta.append(el("span", op.finished ? `Finished ${stamp(op.finished)}` : `Started ${stamp(op.created)}`), badge(label, tone));
  head.append(el("strong", poolOpTitle(op)), meta);
  const steps = el("ul", null, "pool-op-steps");
  for (const m of op.members || []) {
    const done = m.state === "done";
    const failed = !done && stuck && !POOL_STEP_WAITS[m.waiting_for];
    const step = DISK_STEP_LABELS[m.action];
    const why = done ? (m.result ? POOL_STEP_RESULTS[m.result] || titleCase(m.result) : "Done")
      : failed ? `failed${m.attempts > 1 ? ` ${m.attempts} times` : ""}, retried automatically: ${m.error || titleCase(m.waiting_for || "unknown error")}`
      : POOL_STEP_WAITS[m.waiting_for] || (m.action === "drain_move" ? "in progress" : "not tried yet");
    // A disk that has left the shared directory has no number in the step any more; the entry
    // of its own forget or drain still has it.
    const seq = m.seq ?? (step ? op.args?.seq : undefined);
    const who = seq != null ? `Disk ${seq}` : m.result === "member_gone" ? "A former disk" : "Disk ?";
    steps.append(el("li", `${who}${step ? `, ${step}` : ""}: ${why}`, failed ? "error" : ""));
  }
  item.append(head, steps);
  return item;
}
function poolMemberState(m) {
  switch (m.health) {
    case "ok": return m.store_writable === false ? ["Read-only", "attention"] : ["Online", "good"];
    case "unavailable": return ["Offline", "error"];
    case "degraded": return [titleCase(m.state || "degraded"), "attention"];
    case "pending_delete": return [m.store_online === false ? "Offline · To be deleted" : "To be deleted", "attention"];
    case "in_bin": return ["In Recycle bin", ""];
    case "pending_restore": return ["Waiting to be restored", "attention"];
    case "missing": return [m.where === "purged" ? "Deleted permanently" : "Missing", "error"];
    default: return [titleCase(m.health || "unknown"), ""];
  }
}
const POOL_STEP_LABELS = {dir_delete: "delete", trash_restore: "restore", trash_purge: "permanent delete", dir_rename: "rename",
  folder_delete: "folder delete", rmdir: "folder removal", folder_rename: "folder rename", file_delete: "file delete", file_move: "file move",
  lost_export: "list of lost files", dir_forget: "forget", store_unregister: "store removal", drain_move: "drain", drain_remove: "drain"};
// Why a store is offline, as the catalog reports it (layout[].store_reason).
const STORE_REASONS = {
  path_missing: "its folder is not there: the disk is not mounted, or it is gone",
  marker_missing: "its folder holds no store marker: another or an empty disk is mounted there, or the disk is gone",
  marker_invalid: "its store marker is damaged",
  store_id_mismatch: "the disk mounted at its path belongs to another store",
  path_unreadable: "its folder cannot be read (permissions or an I/O error)",
};
const storeReasonText = (reason) => STORE_REASONS[reason] || `the catalog reports “${reason}”`;
function poolMemberPlace(m) {
  return m.store_path || (m.store ? `Store ${String(m.store).slice(0, 8)}` : m.where === "live" ? "Store unknown" : "Store not reported while in the Recycle bin");
}
const DRAIN_OVER = new Set(["done", "cancelled"]);
const drainRunning = (drain) => Boolean(drain) && !DRAIN_OVER.has(drain.state);
// The buttons of one disk's row. Which operations a disk allows is the service's decision
// (layout[].actions): a disk whose store is missing can be forgotten, a healthy one drained.
function poolMemberActions(p, m) {
  const can = new Set(m.actions || []);
  const buttons = [];
  if (can.has("drain")) {
    const drain = button("Drain disk", () => drainDiskDialog(p, m));
    drain.setAttribute("aria-label", `Drain disk ${m.seq}`);
    buttons.push(drain);
  }
  if (can.has("forget")) {
    const forget = button("Forget disk", () => forgetDiskDialog(p, m), {cls: "destructive"});
    forget.setAttribute("aria-label", `Forget disk ${m.seq}`);
    buttons.push(forget);
  }
  return buttons;
}
// Why a disk is in trouble, and what can be done about it, below its row.
function poolMemberWhy(m) {
  const forget = (m.actions || []).includes("forget");
  if (m.where === "absent" || m.where === "purged") {
    return forget ? "The catalog no longer knows this disk’s part of the shared directory, so nothing on it is served. Forget the disk to take it out of the shared directory." : "";
  }
  if (m.where !== "live" || m.store_online !== false) return "";
  const why = m.store_reason ? `Offline: ${storeReasonText(m.store_reason)}.` : "Offline.";
  return forget ? `${why} If the disk will not come back, forget it: its files are given up, and a list of them is kept.` : why;
}
function poolMemberRow(p, m) {
  const row = el("li", null, "pool-member");
  row.dataset.seq = m.seq;
  const where = poolMemberPlace(m);
  const usage = el("div", null, "pool-member-usage");
  if (Number.isFinite(m.size_bytes)) usage.append(el("span", `${size(m.size_bytes)} in ${count(m.file_count || 0, "file")}`));
  if (m.store_online && m.store_total_bytes > 0) {
    const total = m.store_total_bytes, free = Math.max(0, Math.min(total, m.store_available_bytes || 0));
    const own = Math.max(0, Math.min(total - free, m.size_bytes || 0));
    const track = el("div", null, "insight-bar-track");
    track.setAttribute("role", "img");
    track.setAttribute("aria-label", `${fmtPct(total - free, total)} of this disk is in use`);
    for (const [bytes, color] of [[own, dirColor(p.id)], [total - free - own, OTHER_DISK_COLOR]]) {
      if (bytes <= 0) continue;
      const seg = el("span", null, "insight-bar-seg");
      seg.style.width = `${(bytes / total) * 100}%`;
      seg.style.backgroundColor = color;
      track.append(seg);
    }
    usage.append(track, el("small", `${size(free)} free of ${size(total)} on this disk`));
  } else if (m.where === "live" && m.store_online === false) usage.append(el("small", "Disk offline: its free space cannot be read"));
  if (!usage.children.length) usage.append(el("small", "—"));
  const side = el("div", null, "pool-member-side");
  side.append(badge(...poolMemberState(m)));
  if (m.draining) side.append(badge("Draining", "attention"));
  side.append(...poolMemberActions(p, m));
  row.append(entryLabel("drive", `Disk ${m.seq}`, where), usage, side);
  if (m.draining) row.classList.add("is-draining");
  const why = poolMemberWhy(m);
  if (why) row.append(el("p", why, "pool-member-note"));
  // The steps of a drain are its progress, which is shown on its own (drainBlock).
  const owed = (m.pending_steps || []).filter((step) => !(m.draining && step.startsWith("drain_"))).map((step) => POOL_STEP_LABELS[step] || titleCase(step));
  if (owed.length) row.append(el("p", `Still to do on this disk: ${[...new Set(owed)].join(", ")}.`, "pool-member-note"));
  return row;
}

// Taking a disk out of a shared directory: forget a lost one, drain a healthy one. Both are
// admin only; the service runs one at a time per shared directory.
function explainDisk(error, extra = {}) {
  const busy = error.data?.kind === "member_forget" ? "A disk of this shared directory is being forgotten."
    : error.data?.kind === "member_drain" ? "A disk of this shared directory is being drained." : "Another disk of this shared directory is being drained or forgotten.";
  const lead = {
    not_found: "This disk is no longer part of the shared directory. Refresh the page to see its disks now.",
    operation_in_progress: `${busy} Only one runs at a time: wait for it to finish, then try again. Nothing was changed.`,
    ...extra,
  };
  if (!lead[error.code] && !SHARED_ERRORS[error.code] && error.status >= 500) {
    lead[error.code] = error.status === 503 ? "The service cannot do this now. Try again in a moment." : "The service failed to do this. Refresh the page to see where it stands.";
  }
  return explainShared(error, lead);
}
function forgetDiskDialog(p, m) {
  const where = poolMemberPlace(m);
  const missing = m.store_reason ? `: ${storeReasonText(m.store_reason)}` : m.where === "absent" || m.where === "purged" ? ": the catalog no longer knows its part" : "";
  const known = Number.isFinite(m.size_bytes) && Number.isFinite(m.file_count);
  const lost = el("p", known
    ? `Lost for good: ${count(m.file_count, "file")}, ${size(m.size_bytes)}, as last recorded for this disk.`
    : "Lost for good: every file on this disk. How many is not known now; the list of lost files will say.", "notice error");
  const list = el("p", "Before anything changes, the service saves a list of the lost files (path, size and SHA-256 of each). You can download it from this page afterwards. The store is removed from the catalog when nothing else is on it.", "muted");
  const confirm = el("label", null, "check");
  confirm.append(Object.assign(el("input"), {type: "checkbox", name: "understood", required: true}), ` I understand that the files on disk ${m.seq} are lost for good.`);
  action({
    title: `Forget disk ${m.seq}?`,
    description: `Disk ${m.seq} of “${p.name}” (${where}) is missing${missing}. Forgetting it takes it out of the shared directory for good. The files on it are given up: OKDisk does not bring them back, even if the disk returns. Do this only when the disk will not come back.`,
    submit: "Forget disk", danger: true, fields: [lost, list, confirm],
    run: () => api("POST", `/api/pools/${p.id}/forget`, {member: m.seq, confirm: true}).catch((error) => {
      throw explainDisk(error, {
        store_reachable: `Disk ${m.seq} is online again, so it is not forgotten. To take it out of the shared directory, drain it instead.`,
        store_not_missing: `Disk ${m.seq} is offline but not missing${error.data?.reason ? `: ${storeReasonText(error.data.reason)}` : ""}. A damaged or swapped disk is not forgotten; check what is mounted at ${error.data?.store_path || where}.`,
        member_in_bin: `This part of “${p.name}” is in the Recycle bin, so it cannot be forgotten. Delete the shared directory permanently instead: the part on a missing disk is purged with it.`,
        forget_refused: "The catalog refused to forget this disk, so nothing was changed and no list was kept. This happens when another store still holds a copy of its directory.",
      });
    }),
    done: (result) => {
      lastForget = {pool: p.id, seq: m.seq, removed: Boolean(result?.removed), result: result || {}};
      flash(`Disk ${m.seq} forgotten. The list of its files is ready to download.`);
      // A shared directory that was being deleted permanently may be gone with its last disk.
      if (result?.removed) history.replaceState(null, "", poolsHome);
      refreshPools().then(() => ($("#pool-content .pool-forgot button") || currentHeading())?.focus({preventScroll: true}));
    },
  });
}
// What a forget answered, kept on the page (not only in a flash): the list to download, and
// what became of the store.
let lastForget = null;
function forgetResultNotice(f) {
  const {result} = f;
  const lost = result.lost_files;
  const box = el("div", null, "notice attention pool-forgot");
  const lines = [];
  if (!lost) lines.push("No list of lost files was reported.");
  else if (lost.index_available === false) lines.push("The catalog had no index of this disk left, so the list of lost files names no file.");
  else lines.push(`${count(lost.files ?? 0, "file")} (${size(lost.bytes)}) ${lost.files === 1 ? "was" : "were"} on it and ${lost.files === 1 ? "is" : "are"} lost. The list of them is saved: download it to see what to bring back from elsewhere.`);
  if (result.store?.pending) lines.push("Its store could not be removed from the catalog yet; the service tries again.");
  else if (result.store?.kept) lines.push(`Its store stays registered: ${result.store.kept}. Remove it on the Stores page when you are sure.`);
  else if (result.store?.unregistered) lines.push("Its store was removed from the catalog.");
  if (result.removed) lines.push(`“${result.name || "The shared directory"}” was being deleted permanently and is gone now.`);
  else if ((result.warnings || []).some((w) => w.code === "members_below_minimum")) lines.push(`${count(result.members ?? 0, "disk")} left: add a disk to spread it over several again.`);
  box.append(el("strong", `Disk ${f.seq} was forgotten.`), ...lines.map((line) => el("p", line)));
  if (lost?.name) {
    const download = button("Download list of lost files", (node) => downloadLostFiles(lost, node), {glyph: "download"});
    box.append(download);
  }
  return box;
}
async function downloadLostFiles(entry, control) {
  // Busy without disabled: a disabled button would drop the keyboard focus.
  if (control.getAttribute("aria-disabled") === "true") return;
  control.setAttribute("aria-disabled", "true");
  try {
    const blob = await api("GET", `/api/pools/lost-files/${encodeURIComponent(entry.name)}`, undefined, {download: true});
    const href = URL.createObjectURL(blob);
    const anchor = Object.assign(el("a"), {href, download: entry.name});
    document.body.append(anchor);
    anchor.click();
    anchor.remove();
    setTimeout(() => URL.revokeObjectURL(href), 30000);
  } catch (error) { flash(`The list of lost files could not be downloaded: ${error.message}`, true); }
  finally { control.removeAttribute("aria-disabled"); }
}
// The lists of lost files: one per forgotten disk, newest first.
function lostFilesList(entries, {showPool = false} = {}) {
  const list = el("ul", null, "pool-lost");
  list.setAttribute("aria-label", "Lists of lost files");
  for (const f of entries) {
    const item = el("li", null, "pool-lost-item");
    const owner = showPool ? `${f.pool_name || f.pool} · ` : "";
    const detail = [f.index_available === false ? "names no file: the catalog had no index of the disk left" : `${count(f.files ?? 0, "file")}, ${size(f.bytes)}`,
      f.complete === false && "incomplete", f.store_path, `forgotten ${stamp(f.created)}`].filter(Boolean).join(" · ");
    const download = button("Download", (node) => downloadLostFiles(f, node), {glyph: "download"});
    download.setAttribute("aria-label", `Download the list of lost files of ${owner}disk ${f.member}, forgotten ${stamp(f.created)}`);
    item.append(entryLabel("file", `${owner}Disk ${f.member}`, detail), download);
    list.append(item);
  }
  return list;
}
const LOST_FILES_HINT = "Saved before a disk was forgotten: the path, size and SHA-256 of every file that was on it (JSON Lines). The service keeps them until they are removed from its service directory.";

function drainDiskDialog(p, m) {
  const where = poolMemberPlace(m);
  const others = (p.layout || []).filter((o) => o.seq !== m.seq && o.where === "live").length;
  const known = Number.isFinite(m.size_bytes);
  const facts = el("p", `${known ? `On this disk: ${count(m.file_count || 0, "file")}, ${size(m.size_bytes)}. ` : ""}They go to ${others === 1 ? "the other disk, which needs" : `the other ${others} disks, which need`} room for them besides the reserve.`, "muted");
  action({
    title: `Drain disk ${m.seq}?`,
    description: `Move every file of disk ${m.seq} (${where}) to the other disks of “${p.name}”, one at a time, then take the disk out of the shared directory. Files stay readable and writable meanwhile; nothing new is put on this disk. Each file is deleted from it only after its copy was read back and verified. The store stays registered.`,
    submit: "Drain disk", fields: [facts],
    run: (data) => api("POST", `/api/pools/${p.id}/drain`, {member: m.seq, discard_bin: data.discard_bin === "on"}).catch((error) => {
      const d = error.data || {};
      if (error.code === "bin_not_empty" && !$("#action-fields input[name=discard_bin]")) {
        const discard = el("label", null, "check");
        discard.append(Object.assign(el("input"), {type: "checkbox", name: "discard_bin"}), ` Drain anyway, and delete the ${count(d.bin_items ?? 0, "item")} in the Recycle bin of disk ${m.seq} for good`);
        $("#action-fields").append(discard);
      }
      const spread = d.needed_bytes > d.available_bytes;
      throw explainDisk(error, {
        bin_not_empty: `The Recycle bin holds ${count(d.bin_items ?? 0, "item")} deleted from disk ${m.seq}. They cannot be moved, and are deleted for good when the disk leaves. Restore what you need from the Recycle bin first (it is then moved with the rest), or tick “Drain anyway” to give them up.`,
        no_space: spread
          ? `The other disks do not have room for this one. It holds ${size(d.needed_bytes)} in ${count(d.files ?? 0, "file")}; the other disks that can take files now (${d.members_available ?? 0}) have ${size(d.available_bytes)} in all, after the reserve of ${size(d.reserve_bytes)} on each. Free some space or add a disk. Nothing was changed.`
          : `The largest file of this disk (${size(d.largest_file_bytes)}) fits on no other disk: the most room on one is ${size(d.largest_room_bytes)} after the reserve of ${size(d.reserve_bytes)}. A file is stored whole on one disk. Free some space or add a disk. Nothing was changed.`,
        last_member: "There is no other disk to move the files to. Add a disk first, or delete the shared directory. Nothing was changed.",
        replica_unavailable: `A disk this needs is offline or read-only, or an earlier operation on this shared directory is still being finished. Nothing was changed. Try again when the disk is back; a disk that is gone for good is forgotten, not drained.`,
      });
    }),
    done: (result) => {
      const discarded = (result?.warnings || []).some((w) => w.code === "bin_discarded");
      flash(`Draining disk ${m.seq}. Its progress is shown in its row.${discarded ? " The items in its Recycle bin are deleted for good when it leaves." : ""}`);
      refreshPools().then(() => ($("#pool-content .pool-drain") || currentHeading())?.focus({preventScroll: true}));
    },
  });
}
function cancelDrainDialog(p, drain) {
  action({
    title: `Cancel the drain of disk ${drain.member}?`,
    description: `The file that is being moved is finished or put back first, so that every file is on exactly one disk. What was moved stays on the other disks; the rest stays on disk ${drain.member}, which stays in “${p.name}” and takes new files again.`,
    submit: "Cancel drain",
    run: () => api("POST", `/api/pools/${p.id}/drain/cancel`, {}).catch((error) => {
      // The drain is over, or past cancelling: the page shows what it is doing now.
      if (error.code === "not_draining" || error.code === "drain_finishing") refreshPools();
      throw explainDisk(error, {
        not_draining: "No disk of this shared directory is being drained any more: the drain has ended.",
        drain_finishing: "Every file is moved already. The empty disk is being taken out of the shared directory, which can no longer be cancelled.",
        replica_unavailable: "The file that is being moved cannot be settled now, because a disk it needs is offline, so the drain goes on. Try again when that disk is back; if it is gone for good, forget it, which settles the move.",
      });
    }),
    done: (result) => {
      const d = result?.drain;
      flash(d ? `Drain cancelled. ${d.files_done} of ${count(d.files_total, "file")} ${d.files_done === 1 ? "was" : "were"} moved; the rest stays on disk ${d.member}.` : "Drain cancelled.");
      reloadPools();
    },
  });
}
// The progress of a drain, in the row of its disk. It is drawn once and then updated in place
// by the poll, so that keyboard focus on its Cancel button survives the updates.
const DRAIN_STATES = {moving: ["Moving files", ""], waiting: ["Waiting for a disk", "attention"], stuck: ["Stuck", "error"],
  removing: ["Removing the disk", ""], done: ["Done", "good"], cancelled: ["Cancelled", ""]};
let drainTimer = null, drainView = null;
function drainBlock(p, drain) {
  const block = el("div", null, "pool-drain");
  block.tabIndex = -1;
  block.setAttribute("role", "group");
  block.setAttribute("aria-label", `Drain of disk ${drain.member}`);
  const head = el("div", null, "pool-drain-head");
  const title = el("strong");
  const state = el("span", null, "pool-drain-state");
  const cancel = button("Cancel drain", () => cancelDrainDialog(p, view.drain));
  cancel.setAttribute("aria-label", `Cancel the drain of disk ${drain.member}`);
  head.append(title, state, cancel);
  const track = el("div", null, "maint-progress-track");
  const fill = el("div", null, "maint-progress-fill");
  track.setAttribute("role", "progressbar");
  track.setAttribute("aria-label", `Drain of disk ${drain.member}`);
  track.setAttribute("aria-valuemin", "0");
  track.setAttribute("aria-valuemax", "100");
  track.append(fill);
  const figures = el("p", null, "pool-drain-figures");
  const current = el("p", null, "pool-drain-current");
  const problem = el("p", null, "pool-drain-error");
  const readError = el("p", null, "pool-drain-error error");
  readError.hidden = true;
  block.append(head, track, figures, current, problem, readError);
  const view = {
    block, drain,
    update(d) {
      view.drain = d;
      readError.hidden = true;
      const [label, tone] = DRAIN_STATES[d.state] || [titleCase(d.state || "unknown"), ""];
      title.textContent = `Drain of disk ${d.member}`;
      state.replaceChildren(badge(label, tone), el("small", [`started ${stamp(d.started)}`, d.updated && `last change ${stamp(d.updated)}`].filter(Boolean).join(" · ")));
      const pct = d.state === "removing" || d.state === "done" ? 100
        : d.bytes_total > 0 ? (d.bytes_done / d.bytes_total) * 100 : d.files_total > 0 ? (d.files_done / d.files_total) * 100 : 0;
      const shown = Math.max(0, Math.min(100, Math.round(pct)));
      fill.style.width = `${shown}%`;
      fill.className = `maint-progress-fill${tone === "error" ? " error" : d.state === "done" ? " good" : ""}`;
      track.setAttribute("aria-valuenow", String(shown));
      track.setAttribute("aria-valuetext", `${shown}% moved`);
      const moved = `${d.files_done} of ${count(d.files_total, "file")} moved (${size(d.bytes_done)} of ${size(d.bytes_total)})`;
      const extra = [d.folders_created > 0 && `${count(d.folders_created, "folder")} created on other disks`].filter(Boolean);
      figures.textContent = d.state === "removing"
        ? `Every file is moved (${count(d.files_done, "file")}, ${size(d.bytes_done)}). The empty disk is being taken out of the shared directory.`
        : [moved, `${count(d.files_remaining, "file")}, ${size(d.bytes_remaining)} to go`, ...extra].join(" · ");
      current.hidden = !d.current;
      current.textContent = d.current ? `Moving “${d.current}”` : "";
      problem.hidden = !d.error;
      problem.className = `pool-drain-error ${d.state === "stuck" ? "error" : "attention"}`;
      problem.textContent = !d.error ? ""
        : d.state === "waiting" ? `Waiting: ${d.error}. It goes on by itself when the disk is back.`
        : `Stuck, retried automatically: ${d.error}`;
      const focused = cancel === document.activeElement;
      cancel.hidden = !d.can_cancel;
      if (focused && cancel.hidden) block.focus({preventScroll: true});
    },
    failed(error) {
      readError.textContent = `The progress could not be read: ${error.message} Trying again.`;
      readError.hidden = false;
    },
  };
  view.update(drain);
  return view;
}
// Polls the drain while the page of its shared directory is shown, and stops when the drain is
// over or the page is left (poolVersion changes on every redraw and on leaving the view).
function watchDrain(p, view) {
  clearTimeout(drainTimer);
  drainView = view;
  if (!view || !drainRunning(view.drain)) return;
  const version = poolVersion;
  const next = (failed) => { drainTimer = setTimeout(tick, failed || view.drain.state === "waiting" || view.drain.state === "stuck" ? 5000 : 2000); };
  async function tick() {
    if (version !== poolVersion) return;
    let res;
    try { res = await api("GET", `/api/pools/${p.id}/drain`); }
    catch (error) {
      if (version !== poolVersion) return;
      if (error.status === 404) { reloadPools(); return; }
      view.failed(explainShared(error));
      next(true);
      return;
    }
    if (version !== poolVersion) return;
    const d = res.drain;
    if (!d || d.operation !== view.drain.operation || DRAIN_OVER.has(d.state)) {
      if (d?.operation === view.drain.operation) {
        flash(d.state === "done" ? `Disk ${d.member} is drained and has left “${p.name}”.` : `The drain of disk ${d.member} has ended.`);
      }
      reloadPools();
      return;
    }
    if (d.state !== view.drain.state) {
      // A new state also changes the journal entry and the problems below: draw the page again,
      // and keep the keyboard focus on the drain if it was there.
      const onCancel = document.activeElement === view.block.querySelector(".pool-drain-head button");
      const inside = view.block.contains(document.activeElement);
      await refreshPools();
      if (inside && drainView) {
        const cancel = drainView.block.querySelector(".pool-drain-head button:not([hidden])");
        (onCancel && cancel || drainView.block).focus({preventScroll: true});
      }
      return;
    }
    view.update(d);
    next(false);
  }
  next(false);
}
// A drain that is over stays in the journal for a while: one line says how it ended.
function drainEndedText(p, d) {
  const stillHere = (p.layout || []).some((m) => m.seq === d.member);
  if (d.state === "done") return `Disk ${d.member} was drained ${stamp(d.finished)}: ${count(d.files_done, "file")} (${size(d.bytes_done)}) moved to the other disks, and the disk left the shared directory. Its store stays registered.`;
  return `The drain of disk ${d.member} ended ${stamp(d.finished)} after ${d.files_done} of ${count(d.files_total, "file")} ${d.files_done === 1 ? "was" : "were"} moved.${stillHere ? ` The rest stays on disk ${d.member}, which takes new files again.` : ""}`;
}
function poolSection(title, hint, ...body) {
  const section = el("section", null, "pool-section");
  const head = el("div", null, "pool-section-head");
  head.append(el("h3", title));
  if (hint) head.append(el("p", hint));
  section.append(head, ...body);
  return section;
}
function poolStat(label, value, detail, tone = "") {
  const node = el("div", null, "pool-stat");
  node.append(el("span", label, "pool-stat-label"), el("strong", value, tone), el("small", detail));
  return node;
}
function renamePool(p) {
  action({title: "Rename shared directory", description: `Change the name of “${p.name}”. Its files and its access rules stay as they are.`, submit: "Rename directory",
    fields: [field("Directory name", "name", {value: p.name})],
    run: ({name}) => api("POST", `/api/pools/${p.id}/rename`, {name: fileBrowser.childName(name)}).catch((error) => {
      throw explainShared(error, {exists: "That name is already used by another directory."});
    }),
    done: (result) => { flash(`Shared directory renamed.${pendingDisks(result)}`); reloadPools(); },
  });
}
function deletePool(p, reviewing) {
  action({
    title: reviewing ? "Delete all of it?" : "Delete shared directory?",
    description: reviewing
      ? `Move the parts of “${p.name}” that are still live to the Recycle bin too. It can then be restored or deleted permanently like any deleted shared directory.`
      : `“${p.name}” disappears from Files, the API and the network share at once and goes to the Recycle bin, where it can be restored or deleted permanently. The part on a disk that is offline is cleared when that disk returns.`,
    submit: reviewing ? "Delete all" : "Delete directory", danger: true,
    run: () => api("POST", `/api/pools/${p.id}/delete`, {}).catch((error) => { throw explainShared(error); }),
    done: (result) => { flash(`Shared directory moved to the Recycle bin.${pendingDisks(result)}`); reloadPools(); },
  });
}
async function addPoolDisk(p, control) {
  control.disabled = true;
  let stores;
  try {
    const res = await api("GET", "/api/insights");
    if (res.core_error) throw new Error(res.core_error.message || res.core_error.error || "The store list is unavailable.");
    stores = res.core?.stores || [];
  } catch (error) { flash(`The stores could not be loaded: ${error.message}`, true); return; }
  finally { control.disabled = false; }
  const used = new Map((p.layout || []).filter((m) => m.store).map((m) => [m.store, m.seq]));
  const usedDevices = new Map(stores.filter((st) => used.has(st.id) && Number.isFinite(st.fs_dev)).map((st) => [st.fs_dev, used.get(st.id)]));
  const free = stores.filter((st) => !used.has(st.id));
  if (!free.length) return flash("Every registered store already holds a part of this shared directory. Register another store first.", true);
  const select = el("select");
  select.name = "store";
  select.required = true;
  select.append(Object.assign(el("option", "Select store"), {value: ""}));
  for (const st of free) {
    const sameDisk = usedDevices.get(st.fs_dev);
    const option = Object.assign(el("option", `${st.path || st.id} · ${sameDisk ? `${storeFreeText({...st, shares_filesystem: false})} · Same filesystem as disk ${sameDisk}` : storeFreeText(st)}`), {value: st.id});
    option.disabled = st.online === false;
    select.append(option);
  }
  const wrap = el("label", "Store");
  wrap.append(select);
  action({
    title: "Add a disk", description: `Add one more store to “${p.name}”. No files are moved: new files go to the disk with the most room, which is usually the new one.`, submit: "Add disk",
    fields: [wrap],
    run: ({store}) => api("POST", `/api/pools/${p.id}/members`, {store}).catch((error) => { throw explainShared(error); }),
    done: (result) => {
      const shared = (result?.warnings || []).some((w) => w.code === "stores_share_filesystem")
        ? " It shares a filesystem with another store: stores on one filesystem are one physical disk and fail together." : "";
      flash(`${result?.member?.seq ? `Disk ${result.member.seq} added.` : "Disk added."}${shared}`);
      reloadPools();
    },
  });
}
function poolActionButtons(p) {
  const can = new Set(p.actions || []);
  const reviewing = p.state === "needs_review";
  const buttons = [];
  if (p.state === "live") {
    const open = link("Browse files", "#files", "folder");
    open.addEventListener("click", () => fileBrowser.prefer(p.id));
    buttons.push(open);
  }
  if (can.has("rename")) buttons.push(button("Rename", () => renamePool(p), {glyph: "edit"}));
  if (can.has("add_member")) buttons.push(button("Add disk", (node) => addPoolDisk(p, node), {glyph: "plus"}));
  if (can.has("restore")) buttons.push(button(reviewing ? "Restore all" : "Restore", () => restorePoolDialog(p, {
    reviewing, send: (body) => api("POST", `/api/pools/${p.id}/restore`, body),
    done: (result) => { flash(poolRestoredText(result)); reloadPools(); },
  }), {cls: reviewing ? "primary" : ""}));
  if (can.has("delete")) buttons.push(button(reviewing ? "Delete all" : "Delete", () => deletePool(p, reviewing), {cls: "destructive", glyph: reviewing ? undefined : "trash"}));
  if (can.has("purge")) buttons.push(button("Delete permanently", () => purgePoolDialog(p, {
    send: () => api("POST", `/api/pools/${p.id}/purge`, {confirm: true}),
    done: (result) => {
      flash(poolPurgedText(result));
      if (result?.removed && isPoolRoute()) { history.replaceState(null, "", poolsHome); route(); currentHeading()?.focus({preventScroll: true}); }
      else reloadPools();
    },
  }), {cls: "destructive"}));
  return buttons;
}
function renderPool(p) {
  const nodes = [];
  const head = el("div", null, "inset split pool-head");
  const title = el("div", null, "pool-title");
  const badges = el("div", null, "pool-badges");
  badges.append(badge("Shared"), poolStateBadge(p));
  const reserve = p.settings?.reserve_bytes;
  title.append(el("h3", p.name), badges, el("p", [count(p.members, "disk"), "one copy of each file", Number.isFinite(p.created) && `created ${stamp(p.created)}`,
    p.deleted_at && `deleted ${stamp(p.deleted_at)}`, p.served_name && p.served_name !== p.name && `served as “${p.served_name}”`].filter(Boolean).join(" · "), "pool-meta"));
  const actions = el("div", null, "actions");
  actions.append(...poolActionButtons(p));
  head.append(title, actions);
  nodes.push(head);

  // What needs attention, before anything else.
  const notes = el("div", null, "pool-notes");
  if (lastForget?.pool === p.id) notes.append(forgetResultNotice(lastForget));
  if (p.state === "needs_review") notes.append(el("p", "This shared directory was rebuilt from the catalog and its parts disagree: some are live and some are in the Recycle bin (or fewer than two are left). It is hidden from Files, the API and the network share until you restore all of it or delete all of it.", "notice error"));
  if (p.state === "purging") notes.append(el("p", "This shared directory is being deleted permanently. It disappears from this list when the last disk has taken the delete.", "notice attention"));
  if (p.state === "deleted") notes.append(el("p", "This shared directory is in the Recycle bin. Nothing serves it. Restore it or delete it permanently.", "notice"));
  if (p.state === "live" && p.served_name === null) notes.append(el("p", "Another directory uses this name and the fallback name, so this shared directory is not served. Rename one of them.", "notice error"));
  // Under review the notice above already says what the service's own sentence says.
  const problems = (p.problems || []).filter((line) => !(p.state === "needs_review" && line.startsWith("rebuilt from the catalog")));
  if (problems.length) {
    const box = el("div", null, `notice ${p.state === "live" ? "attention" : ""}`);
    const list = el("ul");
    for (const line of problems) list.append(el("li", line.replace(/^member (\d+)/, "Disk $1")));
    box.append(el("strong", count(problems.length, "problem")), list);
    notes.append(box);
  }
  if (p.state === "live" && !notes.children.length) notes.append(el("p", "One copy of each file, on one disk: a disk that dies takes its files with it, and a damaged file is detected but cannot be repaired.", "muted pool-risk"));
  if (notes.children.length) nodes.push(notes);

  const layout = p.layout || [];
  if (p.state === "live") {
    const c = p.capacity;
    const used = layout.reduce((sum, m) => sum + (m.size_bytes || 0), 0);
    const files = layout.reduce((sum, m) => sum + (m.file_count || 0), 0);
    const stats = el("div", null, "pool-stats");
    if (c) {
      stats.append(
        poolStat("Available", size(c.available_bytes), `Across ${c.members_available} of ${count(c.members, "disk")} that can take files now`, c.members_available < c.members ? "attention" : ""),
        poolStat("Largest file that fits", size(c.largest_file_bytes), "A file is stored whole on one disk"),
        poolStat("In use", size(used), count(files, "file")),
        poolStat("Reserve", size(c.reserve_bytes ?? reserve), "Kept free on each disk"),
      );
    } else {
      stats.append(poolStat("Available", "—", "Capacity cannot be read now: no disk of this shared directory is available", "attention"),
        poolStat("In use", size(used), count(files, "file")));
    }
    nodes.push(poolSection("Capacity", "Free space is counted per disk; the reserve is not capacity.", stats));
  }

  const members = el("ul", null, "pool-members");
  members.setAttribute("aria-label", "Disks");
  const disks = [];
  if (drainRunning(p.drain)) {
    // The progress of a drain goes into the row of its disk.
    drainView = drainBlock(p, p.drain);
    for (const m of layout) {
      const row = poolMemberRow(p, m);
      if (m.seq === p.drain.member) { row.classList.add("is-draining"); row.append(drainView.block); }
      members.append(row);
    }
    if (!layout.some((m) => m.seq === p.drain.member)) disks.push(drainView.block);
  } else {
    for (const m of layout) members.append(poolMemberRow(p, m));
    if (p.drain) disks.push(el("p", drainEndedText(p, p.drain), "inset muted pool-drain-ended"));
  }
  disks.push(layout.length ? members : el("p", "No disk is recorded for this shared directory.", "inset muted"));
  nodes.push(poolSection("Disks", "Each disk holds its own part of the files. No file is on two disks.", ...disks));
  const lost = p.lost_files || [];
  if (lost.length) nodes.push(poolSection("Lists of lost files", LOST_FILES_HINT, lostFilesList(lost)));

  const ops = p.operations || [];
  const open = ops.filter((op) => op.state !== "done");
  const finished = ops.filter((op) => op.state === "done");
  const opNodes = [];
  if (open.length) {
    const list = el("ul", null, "pool-ops");
    list.setAttribute("aria-label", "Pending operations");
    for (const op of open) list.append(poolOpItem(op));
    opNodes.push(list);
  } else opNodes.push(el("p", "No operation is pending.", "inset muted"));
  if (finished.length) {
    const more = el("details", null, "disclosure pool-history");
    const list = el("ul", null, "pool-ops");
    for (const op of finished) list.append(poolOpItem(op));
    more.append(el("summary", `Finished operations (${finished.length})`), list);
    opNodes.push(more);
  }
  nodes.push(poolSection("Pending operations", "Changes that span disks. A waiting one finishes when its disk returns; a stuck one is retried and needs a look.", ...opNodes));

  if (p.state === "live") {
    const out = el("div", null, "stack pool-check-result");
    out.setAttribute("role", "status");
    out.hidden = true;
    const run = button("Check for problems", async (node) => {
      node.disabled = true;
      out.hidden = false;
      out.replaceChildren(el("p", "Checking shared directories…", "muted"));
      try {
        const rep = await api("GET", "/api/pools/check");
        const findings = (rep.findings || []).filter((f) => f.pool === p.id);
        const lines = [el("p", findings.length ? `${count(findings.length, "problem")} found.` : "No problems found.", findings.length ? "notice error" : "muted")];
        if (rep.truncated) lines.push(el("p", "The check stopped at its folder limit; the directories were not compared completely.", "notice"));
        if (findings.length) {
          const list = el("ul");
          for (const f of findings) list.append(el("li", poolFindingText(f)));
          lines.push(list);
        }
        out.replaceChildren(...lines);
      } catch (error) { out.replaceChildren(el("p", explainShared(error).message, "notice error")); }
      finally { node.disabled = false; }
    });
    const check = el("div", null, "inset pool-check");
    check.append(run, out);
    nodes.push(poolSection("Check", "Looks for files on two disks, clashes between disks and stuck operations. Changes nothing.", check));
  }
  return nodes;
}
async function refreshPools() {
  const version = ++poolVersion;
  const container = $("#pool-content");
  const [, , id, ...extra] = location.hash.slice(1).split("/");
  const crumb = (name, href) => Object.assign(el("a", name), {href});
  clearTimeout(drainTimer);
  drainView = null;
  if (lastForget && (id ? id !== lastForget.pool : !lastForget.removed)) lastForget = null;
  $("#refresh-pools").disabled = true;
  $("#add-pool").hidden = Boolean(id);
  container.setAttribute("aria-busy", "true");
  $("#pool-breadcrumbs").replaceChildren(...(id ? [crumb("Shared directories", poolsHome)] : []));
  if (!container.children.length || container.dataset.pool !== (id || "")) render("#pool-content", el("p", "Loading shared directories…", "inset muted"));
  container.dataset.pool = id || "";
  try {
    if (id) {
      if (extra.length || !/^[0-9a-f]{32}$/.test(id)) throw new Error("Invalid shared directory location.");
      const p = await api("GET", `/api/pools/${id}`);
      if (version !== poolVersion) return;
      const current = el("span", p.name);
      current.setAttribute("aria-current", "location");
      $("#pool-breadcrumbs").replaceChildren(crumb("Shared directories", poolsHome), icon("chevron"), current);
      container.replaceChildren(...renderPool(p));
      watchDrain(p, drainView);
    } else {
      // The lists of lost files outlive their shared directory: all of them are listed here.
      const [res, lost] = await Promise.all([api("GET", "/api/pools"), api("GET", "/api/pools/lost-files").catch((error) => ({error}))]);
      if (version !== poolVersion) return;
      const pools = res.pools || [];
      const nodes = [];
      for (const [what, state] of [["list of shared directories", res.registry], ["journal of shared directory operations", res.journal]]) {
        if (state && state.loaded === false) nodes.push(el("p", `The ${what} could not be loaded, so no shared directory is served: ${state.error || "unknown error"}. The file is never overwritten; repair or remove it, then restart the service.`, "inset notice error"));
      }
      if (res.core_error) nodes.push(el("p", `The catalog could not be read, so the state of the disks is unknown: ${res.core_error.message || res.core_error.error}`, "inset notice error"));
      if (res.registry?.rebuilt) nodes.push(el("p", `This list was rebuilt from the catalog on ${stamp(res.registry.rebuilt.at)}${res.registry.rebuilt.needs_review ? `; ${count(res.registry.rebuilt.needs_review, "shared directory")} need a decision` : ""}.`, "inset muted"));
      if (!pools.length) nodes.push(empty("drive", "No shared directories", "A shared directory spreads its files over several disks to use their combined space, with one copy of each file.",
        button("New shared directory", () => $("#add-pool").click(), {glyph: "plus"})));
      else nodes.push(table("Shared directories", [["Name"], ["State", "state-col"]], pools.map((p) => {
        const state = el("div", null, "pool-badges");
        state.append(poolStateBadge(p));
        const detail = [count(p.members, "disk"), p.members_missing > 0 && `${p.members_missing} missing`, poolPendingText(p)].filter(Boolean).join(" · ");
        return [binEntry("folder", p.name, detail, poolHref(p.id)), state];
      })));
      if (lastForget?.removed) {
        const notes = el("div", null, "pool-notes");
        notes.append(forgetResultNotice(lastForget));
        nodes.unshift(notes);
      }
      if (lost.error) nodes.push(el("p", `The lists of lost files could not be read: ${lost.error.message}`, "inset notice error"));
      else if (lost.files?.length) nodes.push(poolSection("Lists of lost files", LOST_FILES_HINT, lostFilesList(lost.files, {showPool: true})));
      container.replaceChildren(...nodes);
    }
  } catch (error) {
    if (version === poolVersion) fail("#pool-content", id ? "Shared directory unavailable" : "Shared directories unavailable", explainShared(error), refreshPools);
  } finally {
    if (version === poolVersion) {
      $("#refresh-pools").disabled = false;
      container.setAttribute("aria-busy", "false");
    }
  }
}
// After an operation the page is drawn again and the button that opened the dialog is gone:
// keyboard focus goes to the heading instead of being lost.
function reloadPools() {
  return refreshPools().then(() => {
    if (isPoolRoute() && document.activeElement === document.body) currentHeading()?.focus({preventScroll: true});
  });
}
$("#refresh-pools").onclick = refreshPools;
$("#add-pool").onclick = () => newDirectoryDialog({shared: true, created: (result) => {
  if (result?.mode === "shared" && result.id) location.hash = poolHref(result.id);
  else refreshPools();
}});

// Maintenance, recovery, live progress, and operation logs.
const watched = new Set();
const expandedJobs = new Set();
let jobsRequest, selectedJob, activeJob = null, displayedJob = null, elapsedTimer = null;
let cleanupPlan = null, cleanupPlanHasItems = false;
let candidateCount = 0;

const JOB_LABELS = {
  check: "Consistency check",
  repair: "Repair replicas",
  rebalance: "Rebalance replicas",
  "cleanup-plan": "Cleanup plan",
  "cleanup-apply": "Apply cleanup",
  rebuild: "Rebuild candidate",
  promote: "Promote candidate",
};
function jobKindLabel(kind) { return JOB_LABELS[kind] || titleCase(kind || "operation"); }
function formatElapsed(startedAt, finishedAt) {
  if (!Number.isFinite(startedAt)) return "";
  const end = Number.isFinite(finishedAt) ? finishedAt : Date.now() / 1000;
  const secs = Math.max(0, Math.floor(end - startedAt));
  const h = Math.floor(secs / 3600);
  const m = Math.floor((secs % 3600) / 60);
  const s = secs % 60;
  if (h > 0) return `${h}:${String(m).padStart(2, "0")}:${String(s).padStart(2, "0")}`;
  return `${m}:${String(s).padStart(2, "0")}`;
}
function jobTargetText(job) {
  const p = job?.params || {};
  if (p.dir && p.old_store && p.new_store) return `${dirLabelById(p.dir)} · ${storeLabelById(p.old_store)} → ${storeLabelById(p.new_store)}`;
  if (p.dir) return dirLabelById(p.dir);
  if (p.candidate) return p.candidate;
  if (p.plan_id) return `Plan ${String(p.plan_id).slice(0, 8)}`;
  if (Array.isArray(p.store_paths) && p.store_paths.length) return count(p.store_paths.length, "store");
  return "";
}
function jobHasIssues(job) {
  if (!job || job.state !== "succeeded") return false;
  const r = job.result;
  if (!r || typeof r !== "object") return false;
  if (job.kind === "check" && r.healthy === false) return true;
  if (job.kind === "repair" && r.complete === false) return true;
  if (job.kind === "rebuild" && r.complete === false) return true;
  if (job.kind === "cleanup-apply" && Number(r.skipped || 0) > 0) return true;
  if (job.kind === "rebalance" && r.old_store_fenced === false) return true;
  if (Array.isArray(r.warnings) && r.warnings.length > 0) return true;
  return false;
}
function jobBadgeState(job) {
  if (job.state === "running") {
    const pct = Number.isFinite(job.progress?.percent) ? ` · ${job.progress.percent}%` : "";
    return [`Running${pct}`, "attention"];
  }
  if (job.state === "cancelled") return ["Cancelled", "attention"];
  if (job.state === "failed") return ["Failed", "error"];
  if (job.state === "succeeded") return jobHasIssues(job) ? ["Completed with issues", "attention"] : ["Succeeded", "good"];
  return [titleCase(job.state || "unknown"), ""];
}
function summarizeJob(job) {
  const lines = [];
  if (job.state === "failed") {
    lines.push(job.error?.message || job.error?.error || "Operation failed. Inspect Logs for details.");
    return lines;
  }
  if (job.state === "cancelled") {
    lines.push("Operation was stopped before completion.");
    return lines;
  }
  if (job.state !== "succeeded" || !job.result || typeof job.result !== "object") return lines;
  const r = job.result;
  if (job.kind === "check") {
    if (r.healthy === true) {
      lines.push(`All ${count((r.stores || []).length, "store")} and ${count((r.dirs || []).length, "directory")} verified healthy.`);
    } else if (r.healthy === false) {
      const offline = (r.stores || []).filter((s) => s.online === false).length;
      const badDirs = (r.dirs || []).filter((d) => d.healthy === false).length;
      const unk = (r.unknown_dirs || []).length;
      if (offline) lines.push(`${count(offline, "store")} offline.`);
      if (badDirs) lines.push(`${count(badDirs, "directory")} reported consistency issues.`);
      if (unk) lines.push(`${count(unk, "unknown directory")} found on stores.`);
      if (r.integrity && r.integrity !== "ok") lines.push(`Database integrity: ${r.integrity}.`);
      if (!lines.length) lines.push("Consistency check reported issues. Inspect Logs for details.");
    }
  } else if (job.kind === "repair") {
    const parts = [];
    if (Number.isFinite(r.copied_records)) parts.push(`${count(r.copied_records, "commit record")} copied`);
    if (Number.isFinite(r.copied_objects)) parts.push(`${count(r.copied_objects, "object")} copied`);
    if (Number.isFinite(r.retired_fenced) && r.retired_fenced > 0) parts.push(`${count(r.retired_fenced, "retired store")} fenced`);
    if (parts.length) lines.push(parts.join(" · "));
    if (r.complete === false) lines.push("Repair was incomplete: one or more members remain unavailable or damaged.");
  } else if (job.kind === "rebalance") {
    if (Array.isArray(r.members)) lines.push(`Active replica stores: ${r.members.map(storeLabelById).join(", ")}`);
    if (r.old_store_fenced === false) lines.push("Retired store was not fenced. Run repair when it comes back online.");
  } else if (job.kind === "cleanup-plan") {
    const items = r.items || [];
    const totalBytes = items.reduce((sum, it) => sum + (Number.isFinite(it.size) ? it.size : 0), 0);
    lines.push(items.length ? `Found ${count(items.length, "item")} (${size(totalBytes)}) ready for review below.` : "No reclaimable items found.");
  } else if (job.kind === "cleanup-apply") {
    const parts = [];
    if (Number.isFinite(r.moved_to_trash)) parts.push(`${count(r.moved_to_trash, "item")} moved to trash`);
    if (Number.isFinite(r.purged)) parts.push(`${count(r.purged, "trash batch")} purged`);
    if (Number.isFinite(r.skipped) && r.skipped > 0) parts.push(`${count(r.skipped, "item")} skipped`);
    if (parts.length) lines.push(parts.join(" · "));
  } else if (job.kind === "rebuild") {
    const dirs = r.dirs || [];
    lines.push(`Candidate rebuilt with ${count(dirs.length, "directory")}${r.complete === false ? " (incomplete — review before promoting)" : " (complete)"}.`);
  } else if (job.kind === "promote") {
    if (r.catalog_id) lines.push(`Live catalog replaced (catalog ${String(r.catalog_id).slice(0, 8)}).`);
    if (r.backup) lines.push(`Previous catalog backed up to ${r.backup}.`);
  }
  if (Array.isArray(r.warnings)) {
    for (const w of r.warnings.slice(0, 4)) {
      const msg = typeof w === "string" ? w : w?.message || w?.code;
      if (msg) lines.push(`Warning: ${msg}`);
    }
    if (r.warnings.length > 4) lines.push(`…and ${count(r.warnings.length - 4, "more warning")} in Logs.`);
  }
  return lines;
}
function updateElapsedDisplay() {
  if (!displayedJob) return;
  const elapsed = formatElapsed(displayedJob.started_at, displayedJob.finished_at);
  const target = jobTargetText(displayedJob);
  $("#maint-job-meta").textContent = [target, elapsed && (displayedJob.state === "running" ? `Elapsed ${elapsed}` : `Duration ${elapsed}`)].filter(Boolean).join(" · ");
}
function ensureElapsedTimer(running) {
  if (running && !elapsedTimer) elapsedTimer = setInterval(updateElapsedDisplay, 1000);
  else if (!running && elapsedTimer) { clearInterval(elapsedTimer); elapsedTimer = null; }
}
function renderMaintenanceJob(job) {
  displayedJob = job;
  const card = $("#maintenance-job");
  if (!job) {
    card.hidden = true;
    ensureElapsedTimer(false);
    return;
  }
  card.hidden = false;
  const running = job.state === "running";
  const issues = jobHasIssues(job);
  card.classList.toggle("is-running", running);
  card.classList.toggle("is-good", job.state === "succeeded" && !issues);
  card.classList.toggle("is-warning", (job.state === "succeeded" && issues) || job.state === "cancelled");
  card.classList.toggle("is-error", job.state === "failed");

  $("#maint-job-title").textContent = jobKindLabel(job.kind);
  updateElapsedDisplay();
  ensureElapsedTimer(running);

  const [bLabel, bTone] = jobBadgeState(job);
  const badgeNode = $("#maint-job-badge");
  badgeNode.textContent = bLabel;
  badgeNode.className = `badge ${bTone}`;

  const cancelBtn = $("#maint-job-cancel");
  cancelBtn.hidden = !running;
  cancelBtn.disabled = !running || job.progress?.phase === "Cancelling";
  $("#maint-job-logs").hidden = false;
  $("#maint-job-dismiss").hidden = running;

  const prog = job.progress || {};
  const fill = $("#maint-progress-fill");
  const bar = $("#maint-progressbar");
  let pct = Number.isFinite(prog.percent) ? Math.max(0, Math.min(100, Math.round(prog.percent))) : null;
  if (job.state === "succeeded") pct = 100;

  fill.classList.remove("good", "error", "indeterminate");
  if (running && pct === null) {
    fill.classList.add("indeterminate");
    fill.style.width = "";
    bar.removeAttribute("aria-valuenow");
  } else {
    const shownPct = pct ?? (job.state === "failed" || job.state === "cancelled" ? 100 : 0);
    fill.style.width = `${shownPct}%`;
    bar.setAttribute("aria-valuenow", String(shownPct));
    if (job.state === "succeeded" && !issues) fill.classList.add("good");
    else if (job.state === "failed") fill.classList.add("error");
  }

  const phaseText = prog.phase || (running ? "Running" : job.state === "succeeded" ? (issues ? "Completed with issues" : "Completed") : titleCase(job.state));
  $("#maint-job-phase").textContent = phaseText;
  const counter = prog.total > 0 ? `${prog.current || 0}/${prog.total}` : "";
  const pctLabel = pct !== null ? `${pct}%` : running ? "Working…" : "";
  $("#maint-job-pct").textContent = [counter, pctLabel].filter(Boolean).join(" · ");
  const detailNode = $("#maint-job-detail");
  detailNode.textContent = prog.detail || "";
  detailNode.hidden = !prog.detail;

  const summaryWrap = $("#maint-job-summary");
  const summaryLines = running ? [] : summarizeJob(job);
  if (summaryLines.length) {
    const ul = el("ul");
    for (const line of summaryLines) ul.append(el("li", line));
    summaryWrap.replaceChildren(ul);
    summaryWrap.hidden = false;
  } else {
    summaryWrap.replaceChildren();
    summaryWrap.hidden = true;
  }
}
function syncMaintenanceControls() {
  const busy = Boolean(activeJob && activeJob.state === "running");
  const repairOpts = $("#repair-form .dir-select").options.length;
  const activeDirs = (lastCore?.dirs || []).length;
  const stores = (lastCore?.stores || []).length;
  const rebalOldOpts = $("#rebalance-form select[name=old_store]").options.length;
  const rebalNewOpts = $("#rebalance-form select[name=new_store]").options.length;
  $("#check-btn").disabled = busy;
  $("#repair-form button[type=submit]").disabled = busy || repairOpts <= 1;
  $("#rebalance-form button[type=submit]").disabled = busy || !activeDirs || stores < 2 || rebalOldOpts <= 1 || rebalNewOpts <= 1;
  $("#cleanup-plan-btn").disabled = busy;
  $("#cleanup-apply-btn").disabled = busy || !cleanupPlan || !cleanupPlanHasItems || !$("#cleanup-confirm").checked;
  $("#rebuild-form button[type=submit]").disabled = busy;
  $("#fill-stores-btn").disabled = busy || !stores;
  $("#promote-form button[type=submit]").disabled = busy || !candidateCount;
  $("#discard-btn").disabled = busy || !candidateCount;
  $$(".resume-rebalance-btn").forEach((btn) => { btn.disabled = busy; });
}
$("#maint-job-cancel").onclick = async () => {
  if (!activeJob || activeJob.state !== "running") return;
  const btn = $("#maint-job-cancel");
  btn.disabled = true;
  try {
    const updated = await api("POST", `/api/jobs/${encodeURIComponent(activeJob.id)}/cancel`, {});
    activeJob = updated;
    renderMaintenanceJob(updated);
    flash("Cancellation requested…");
  } catch (error) {
    flash(error.message, true);
    syncMaintenanceControls();
    if (activeJob?.state === "running") btn.disabled = false;
  }
};
$("#maint-job-logs").onclick = () => {
  if (displayedJob?.id) {
    selectedJob = displayedJob.id;
    expandedJobs.add(displayedJob.id);
  }
  location.hash = "#logs";
};
$("#maint-job-dismiss").onclick = () => {
  if (activeJob && activeJob.state === "running") return;
  renderMaintenanceJob(null);
};

function renderJobItem(job) {
  const expanded = expandedJobs.has(job.id);
  const [label, tone] = jobBadgeState(job);
  const item = el("div", null, "job-item");
  const bodyId = `job-body-${job.id}`;

  const row = el("button", null, "job-row");
  row.type = "button";
  row.dataset.jobId = job.id;
  row.setAttribute("aria-expanded", String(expanded));
  row.setAttribute("aria-controls", bodyId);

  const main = el("span", null, "job-row-main");
  const titleWrap = el("span", null, "job-row-title-wrap");
  titleWrap.append(el("span", jobKindLabel(job.kind), "job-row-title"));
  const target = jobTargetText(job);
  const dur = formatElapsed(job.started_at, job.finished_at);
  const subParts = [target, dur && (job.state === "running" ? `Elapsed ${dur}` : `Duration ${dur}`)].filter(Boolean);
  if (subParts.length) titleWrap.append(el("span", subParts.join(" · "), "job-row-sub"));
  main.append(icon("list"), titleWrap);

  const meta = el("span", null, "job-row-meta");
  const toggleGlyph = el("span", expanded ? "−" : "+", "job-row-toggle");
  toggleGlyph.setAttribute("aria-hidden", "true");
  meta.append(badge(label, tone), el("span", stamp(job.started_at), "job-row-time"), toggleGlyph);
  row.append(main, meta);

  const body = el("div", null, "job-body");
  body.id = bodyId;
  body.hidden = !expanded;

  const summaryLines = job.state === "running" ? [] : summarizeJob(job);
  if (summaryLines.length) {
    const ul = el("ul", null, "job-summary");
    for (const line of summaryLines) ul.append(el("li", line));
    body.append(ul);
  }
  const pre = el("pre", JSON.stringify(job, null, 2), "job-detail-pre");
  pre.tabIndex = 0;
  body.append(pre);

  row.onclick = () => {
    const next = !expandedJobs.has(job.id);
    if (next) expandedJobs.add(job.id);
    else expandedJobs.delete(job.id);
    row.setAttribute("aria-expanded", String(next));
    toggleGlyph.textContent = next ? "−" : "+";
    body.hidden = !next;
  };

  item.append(row, body);
  return item;
}
function refreshJobs() {
  if (jobsRequest) return jobsRequest;
  $("#refresh-jobs").disabled = true;
  jobsRequest = api("GET", "/api/jobs").then(({jobs, running_job}) => {
    if (running_job?.id) watchJob(running_job, null, {silent: true});
    if (selectedJob && jobs.some((job) => job.id === selectedJob)) expandedJobs.add(selectedJob);
    if (!jobs.length) {
      render("#jobs-table", empty("list", "No operations recorded", "Run a check or another maintenance task to see its result here.", link("Go to Maintenance", "#maintenance", "tool")));
    } else {
      const list = el("div", null, "job-list");
      for (const job of jobs) list.append(renderJobItem(job));
      render("#jobs-table", list);
      if (selectedJob) {
        const targetRow = $(`#jobs-table .job-row[data-job-id="${CSS.escape(selectedJob)}"]`);
        if (targetRow) targetRow.scrollIntoView({block: "nearest"});
        selectedJob = null;
      }
    }
  }).catch((error) => fail("#jobs-table", "Operations unavailable", error, refreshJobs)).finally(() => {
    jobsRequest = null;
    $("#refresh-jobs").disabled = false;
  });
  return jobsRequest;
}
function watchJob(job, onDone, {silent = false} = {}) {
  if (watched.has(job.id)) return;
  watched.add(job.id);
  if (job.state === "running") {
    activeJob = job;
    renderMaintenanceJob(job);
    syncMaintenanceControls();
  }
  if (!silent) flash(`${titleCase(job.kind)} started. Tracking progress below.`);
  if (page() === "logs") refreshJobs();
  let failures = 0;
  const tick = async () => {
    let result;
    try { result = await api("GET", `/api/jobs/${encodeURIComponent(job.id)}`); }
    catch (error) {
      if (++failures < 4 && error.status !== 404) { setTimeout(tick, 1500); return; }
      watched.delete(job.id);
      if (activeJob?.id === job.id) activeJob = null;
      syncMaintenanceControls();
      flash(`Could not track ${job.kind}. Refresh Logs to check its result.`, true);
      return;
    }
    failures = 0;
    if (result.state === "running") {
      activeJob = result;
      renderMaintenanceJob(result);
      syncMaintenanceControls();
      setTimeout(tick, 350);
      return;
    }
    watched.delete(job.id);
    if (activeJob?.id === job.id) activeJob = null;
    renderMaintenanceJob(result);
    syncMaintenanceControls();
    refreshStatus();
    if (page() === "insights") refreshInsights();
    if (page() === "logs") refreshJobs();
    if (result.state === "succeeded") {
      if (jobHasIssues(result)) flash(`${titleCase(result.kind)} finished with issues. Review details or Logs.`, true);
      else flash(`${titleCase(result.kind)} finished.`);
    } else if (result.state === "cancelled") {
      flash(`${titleCase(result.kind)} cancelled.`);
    } else {
      flash(`${titleCase(result.kind)} failed: ${result.error?.message || result.error?.error || "see Logs"}.`, true);
    }
    if (onDone) onDone(result);
  };
  setTimeout(tick, 250);
}
async function startJob(control, route, body = {}, done) {
  if (control) control.disabled = true;
  try { watchJob(await api("POST", route, body), done); }
  catch (error) {
    flash(error.message, true);
    syncMaintenanceControls();
  }
}
function confirmJob(title, description, submit, route, body, done) {
  action({title, description, submit, danger: true, run: () => api("POST", route, body), done: (job) => watchJob(job, done)});
}
$("#refresh-jobs").onclick = () => { refreshPoolOps(); refreshJobs(); };

// Shared directories: the read-only check (Maintenance) and the journal of operations that span
// disks (Logs). Both only read.
function poolFindingText(f) {
  const where = [f.pool_name || f.pool, f.path].filter(Boolean).join(" / ");
  const disks = (f.members || []).length ? ` (disk ${f.members.join(", ")})` : "";
  return `${titleCase(f.kind)}${where ? `: ${where}` : ""}${disks}. ${f.detail || ""}`;
}
$("#pool-check-btn").onclick = async (event) => {
  const btn = event.currentTarget;
  const out = $("#pool-check-result");
  btn.disabled = true;
  out.hidden = false;
  out.replaceChildren(el("p", "Checking shared directories…", "muted"));
  try {
    const rep = await api("GET", "/api/pools/check");
    const findings = rep.findings || [];
    const nodes = [el("p", findings.length
      ? `${count(findings.length, "problem")} found.`
      : `No problems found in ${count(rep.pools, "shared directory")} (${count(rep.folders, "folder")} compared).`, findings.length ? "notice error" : "muted")];
    if (rep.truncated) nodes.push(el("p", "The check stopped at its folder limit; the directories were not compared completely.", "notice"));
    if (rep.waiting_ops) nodes.push(el("p", `${count(rep.waiting_ops, "operation")} waiting for a disk that is away. See Logs.`, "muted"));
    if (findings.length) {
      const list = el("ul");
      for (const f of findings) list.append(el("li", poolFindingText(f)));
      nodes.push(list);
    }
    out.replaceChildren(...nodes);
  } catch (error) {
    out.replaceChildren(el("p", error.message, "notice error"));
  } finally {
    btn.disabled = false;
  }
};
function refreshPoolOps() {
  return api("GET", "/api/pools/ops").then(({ops}) => {
    $("#pool-ops-card").hidden = !ops?.length;
    if (!ops?.length) return;
    const tones = {done: "good", waiting: "attention", stuck: "error"};
    render("#pool-ops-table", table("Shared directory operations", [["Started"], ["Directory"], ["Operation"], ["State"], ["Disks"]], ops.map((op) => {
      const args = op.args || {};
      const what = `${titleCase(op.kind)}: ${args.path || ""}${args.new_path ? ` → ${args.new_path}` : ""}`;
      const disks = (op.members || []).map((m) => {
        const why = m.state === "done" ? (m.result ? titleCase(m.result) : "Done") : (m.error || m.waiting_for || "Pending");
        return `disk ${m.seq ?? "?"}: ${why}`;
      }).join("; ");
      return [stamp(op.created), op.pool_name || op.pool, what, badge(titleCase(op.state), tones[op.state] || ""), disks];
    })));
  }).catch(() => { $("#pool-ops-card").hidden = true; });
}
$("#check-btn").onclick = (event) => startJob(event.currentTarget, "/api/check");
$("#repair-form").onsubmit = (event) => {
  event.preventDefault();
  startJob(event.submitter, "/api/repair", formData(event.currentTarget));
};
$("#rebalance-form .dir-select").onchange = updateRebalanceStores;
$("#rebalance-form select[name=new_store]").onchange = updateRebalanceFsWarning;
$("#rebalance-form").onsubmit = (event) => {
  event.preventDefault();
  const form = event.currentTarget;
  const data = formData(form);
  if (data.old_store === data.new_store) return flash("Choose two different stores.", true);
  const label = (name) => form.elements.namedItem(name).selectedOptions[0].textContent;
  confirmJob("Rebalance replicas?", `Move a replica of “${label("dir")}” from ${label("old_store")} to ${label("new_store")}.`, "Rebalance", "/api/rebalance", data);
};
const CLEANUP_KIND_LABELS = {
  object: "Unreferenced objects",
  tmp: "Temporary files",
  prepare: "Old prepare records",
  freeze: "Stale freeze files",
  trash: "Previous cleanup trash",
};
function renderCleanupPlan(result) {
  cleanupPlan = result.plan_id;
  const items = result.items || [];
  const notes = result.notes || [];
  cleanupPlanHasItems = items.length > 0;
  $("#cleanup-plan").hidden = false;

  const totalBytes = items.reduce((sum, it) => sum + (Number.isFinite(it.size) ? it.size : 0), 0);
  $("#cleanup-plan-label").textContent = items.length
    ? `${count(items.length, "item")} (${size(totalBytes)}) in plan ${cleanupPlan}`
    : `No reclaimable items found in plan ${cleanupPlan}.`;

  const summaryNode = $("#cleanup-plan-summary");
  if (items.length) {
    const groups = new Map();
    for (const it of items) {
      const k = it.kind || "other";
      const cur = groups.get(k) || {count: 0, bytes: 0};
      cur.count += 1;
      if (Number.isFinite(it.size)) cur.bytes += it.size;
      groups.set(k, cur);
    }
    const rows = [];
    for (const [k, info] of groups) {
      const row = el("div", null, "plan-summary-row");
      row.append(el("span", CLEANUP_KIND_LABELS[k] || titleCase(k)), el("strong", `${count(info.count, "item")} · ${size(info.bytes)}`));
      rows.push(row);
    }
    summaryNode.replaceChildren(...rows);
    summaryNode.hidden = false;
  } else {
    summaryNode.replaceChildren();
    summaryNode.hidden = true;
  }

  const notesNode = $("#cleanup-plan-notes");
  if (notes.length) {
    const ul = el("ul");
    for (const n of notes.slice(0, 8)) {
      const label = [n.path, n.note].filter(Boolean).join(": ");
      ul.append(el("li", label || JSON.stringify(n)));
    }
    if (notes.length > 8) ul.append(el("li", `…and ${count(notes.length - 8, "more note")} in Logs.`));
    notesNode.replaceChildren(el("strong", `Notes (${notes.length})`), ul);
    notesNode.hidden = false;
  } else {
    notesNode.replaceChildren();
    notesNode.hidden = true;
  }

  $("#cleanup-plan-details").hidden = !items.length;
  $("#cleanup-plan-items").textContent = JSON.stringify(items, null, 2);
  $("#cleanup-confirm").checked = false;
  $("#cleanup-confirm-wrap").hidden = !items.length;
  $("#cleanup-apply-btn").hidden = !items.length;
  syncMaintenanceControls();
}
$("#cleanup-plan-btn").onclick = (event) => startJob(event.currentTarget, "/api/cleanup/plan", {}, (job) => {
  if (job.state !== "succeeded" || !job.result?.plan_id) return;
  renderCleanupPlan(job.result);
});
$("#cleanup-confirm").onchange = () => { syncMaintenanceControls(); };
$("#cleanup-apply-btn").onclick = () => {
  if (!cleanupPlan || !cleanupPlanHasItems || !$("#cleanup-confirm").checked) return;
  const planId = cleanupPlan;
  confirmJob("Apply cleanup?", "Apply the reviewed plan. Cleanup may permanently remove items.", "Apply cleanup", "/api/cleanup/apply", {plan_id: planId, confirm: true}, (job) => {
    const code = job.error?.error;
    if ((job.state === "succeeded" || code === "plan_stale" || code === "plan_invalid") && cleanupPlan === planId) {
      cleanupPlan = null;
      cleanupPlanHasItems = false;
      $("#cleanup-plan").hidden = true;
      syncMaintenanceControls();
    }
  });
};
let candidatesRequest;
function renderCandidateItem(c) {
  const li = el("li", null, "candidate-item");
  const head = el("div", null, "candidate-item-head");
  head.append(el("code", c.name));
  if (c.readable === false) head.append(badge("Unreadable", "error"));
  else if (c.complete === true) head.append(badge("Complete", "good"));
  else if (c.complete === false) head.append(badge("Incomplete", "attention"));
  li.append(head);

  const metaParts = [size(c.size), c.modified || "—"];
  if (c.catalog_id) metaParts.push(`Catalog ${String(c.catalog_id).slice(0, 8)}`);
  if (Number.isFinite(c.store_count)) metaParts.push(count(c.store_count, "store"));
  if (Number.isFinite(c.dir_count)) {
    let dirText = count(c.dir_count, "directory");
    if (c.dir_states && typeof c.dir_states === "object") {
      const states = Object.entries(c.dir_states).map(([k, v]) => `${v} ${titleCase(k).toLowerCase()}`);
      if (states.length) dirText += ` (${states.join(", ")})`;
    }
    metaParts.push(dirText);
  }
  li.append(el("div", metaParts.join(" · "), "candidate-item-meta"));
  return li;
}
function refreshCandidates() {
  if (candidatesRequest) return candidatesRequest;
  render("#candidates-table", el("p", "Loading candidates…", "muted"));
  candidatesRequest = api("GET", "/api/recovery/candidates").then(({candidates}) => {
    candidateCount = candidates.length;
    selectOptions($("#candidate-select"), candidates.map((c) => [c.name, c.name]), candidates.length ? "Select candidate" : "No candidates available");
    const list = el("ul", null, "candidate-list");
    for (const c of candidates) list.append(renderCandidateItem(c));
    render("#candidates-table", candidates.length ? list : el("p", "No recovery candidates yet.", "muted"));
    syncMaintenanceControls();
  }).catch((error) => {
    candidateCount = 0;
    selectOptions($("#candidate-select"), [], "No candidates available");
    render("#candidates-table", el("p", `Candidates unavailable: ${error.message}`, "error"));
    syncMaintenanceControls();
  }).finally(() => { candidatesRequest = null; });
  return candidatesRequest;
}
$("#recovery").ontoggle = (event) => { if (event.target.open) refreshCandidates(); };
$("#fill-stores-btn").onclick = () => {
  const paths = (lastCore?.stores || []).map((s) => s.path).filter(Boolean);
  if (!paths.length) return flash("No registered stores with paths are available.", true);
  $("#rebuild-form textarea[name=store_paths]").value = paths.join("\n");
};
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

// User API listener: address, port, enable state, and per-file upload limit (1 B .. 1 TiB).
// Leave unrelated listener fields (such as allowed_hosts) intact.
const UPLOAD_LIMIT_MAX_BYTES = 1099511627776; // 1 TiB (2^40)
const UPLOAD_LIMIT_MAX_LENGTH = 64;
const UPLOAD_LIMIT_UNITS = [
  ["TiB", 1099511627776],
  ["GiB", 1073741824],
  ["MiB", 1048576],
  ["KiB", 1024],
  ["B", 1],
];
const UPLOAD_LIMIT_FACTORS = Object.assign(Object.create(null), Object.fromEntries(UPLOAD_LIMIT_UNITS));
function formatUploadLimit(bytes) {
  if (!Number.isSafeInteger(bytes) || bytes < 1) return {value: "", unit: "GiB"};
  for (const [unit, factor] of UPLOAD_LIMIT_UNITS) {
    if (bytes % factor === 0) return {value: String(bytes / factor), unit};
  }
  return {value: String(bytes), unit: "B"};
}
function parseUploadLimit(rawValue, unit) {
  if (!Object.prototype.hasOwnProperty.call(UPLOAD_LIMIT_FACTORS, unit)) {
    return {error: "Choose a valid upload limit unit (Bytes, KiB, MiB, GiB, or TiB)."};
  }
  const factor = UPLOAD_LIMIT_FACTORS[unit];
  const trimmed = String(rawValue ?? "").trim();
  if (!trimmed) return {error: "Enter an upload limit between 1 B and 1 TiB."};
  if (trimmed.length > UPLOAD_LIMIT_MAX_LENGTH) {
    return {error: `Upload limit must be at most ${UPLOAD_LIMIT_MAX_LENGTH} characters.`};
  }
  if (/^-(?:\d+(?:\.\d*)?|\.\d+)$/.test(trimmed)) return {error: "Upload limit must be at least 1 byte."};
  if (!/^\+?(?:\d+(?:\.\d*)?|\.\d+)$/.test(trimmed)) return {error: "Upload limit must be a positive number."};
  const clean = trimmed.startsWith("+") ? trimmed.slice(1) : trimmed;
  const dot = clean.indexOf(".");
  const intPart = dot === -1 ? clean : clean.slice(0, dot);
  const fracPart = dot === -1 ? "" : clean.slice(dot + 1);
  const scale = 10n ** BigInt(fracPart.length);
  const numerator = BigInt((intPart || "0") + fracPart) * BigInt(factor);
  if (numerator === 0n) return {error: "Upload limit must be at least 1 byte."};
  if (numerator % scale !== 0n) {
    return {error: unit === "B"
      ? "Upload limit in bytes must be a whole number."
      : `Upload limit in ${unit} must equal a whole number of bytes (use Bytes for exact byte values).`};
  }
  const bytes = numerator / scale;
  if (bytes < 1n) return {error: "Upload limit must be at least 1 byte."};
  if (bytes > BigInt(UPLOAD_LIMIT_MAX_BYTES)) {
    return {error: "Upload limit cannot exceed 1 TiB (1,099,511,627,776 bytes)."};
  }
  return {bytes: Number(bytes)};
}
const listenerForm = $("#listener-form");
const listenerFields = listenerForm.querySelector("fieldset");
const listenerUploadValue = $("#listener-upload-value");
const listenerUploadUnit = $("#listener-upload-unit");
const listenerUploadError = $("#listener-upload-error");
let listenerConfig, listenerUploadRendered = null, listenerPending = false;
function setListenerUploadError(message) {
  if (message) {
    listenerUploadError.textContent = message;
    listenerUploadError.hidden = false;
    listenerUploadValue.setAttribute("aria-invalid", "true");
    listenerUploadValue.setAttribute("aria-describedby", "listener-upload-error listener-upload-hint");
  } else {
    listenerUploadError.textContent = "";
    listenerUploadError.hidden = true;
    listenerUploadValue.removeAttribute("aria-invalid");
    listenerUploadValue.setAttribute("aria-describedby", "listener-upload-hint");
  }
}
listenerUploadValue.addEventListener("input", () => setListenerUploadError(""));
listenerUploadUnit.addEventListener("change", () => setListenerUploadError(""));
function renderListener(result) {
  listenerConfig = result.config;
  const {config, status} = result;
  listenerForm.elements.enabled.checked = config.enabled;
  listenerForm.elements.host.value = config.host;
  listenerForm.elements.port.value = config.port;
  const formatted = formatUploadLimit(config.max_upload_bytes);
  listenerUploadValue.value = formatted.value;
  listenerUploadUnit.value = formatted.unit;
  listenerUploadRendered = formatted;
  setListenerUploadError("");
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
  if (!listenerConfig) return;
  const data = formData(listenerForm);
  const {allowed_hosts} = listenerConfig;
  const rawUpload = String(data.upload_value ?? "").trim();
  const unit = data.upload_unit;
  let max_upload_bytes;
  if (listenerUploadRendered && rawUpload === listenerUploadRendered.value && unit === listenerUploadRendered.unit) {
    max_upload_bytes = listenerConfig.max_upload_bytes;
  } else {
    const parsed = parseUploadLimit(rawUpload, unit);
    if (parsed.error) {
      setListenerUploadError(parsed.error);
      listenerUploadValue.focus();
      return;
    }
    max_upload_bytes = parsed.bytes;
  }
  setListenerUploadError("");
  listenerTask(async () => {
    try {
      renderListener(await api("PUT", "/api/listener", {enabled: data.enabled === "on", host: data.host.trim(), port: Number(data.port), max_upload_bytes, allowed_hosts}));
      flash("Listener settings saved.");
    } catch (error) {
      flash(`Settings were not changed: ${error.message}`, true);
    }
  });
};

// Network share (WebDAV): listener settings, IP/CIDR Access Control (ACL), and live access simulator.
const shareForm = $("#share-form");
const shareFields = shareForm.querySelector("fieldset");
let shareConfig, sharePending = false, shareDirs = [];
let aclDraft = [], aclDirty = false, aclTestIP = "";

const ACL_ACCESS_META = {
  none: {label: "No access", short: "No access", tone: "error"},
  ro: {label: "Read-only", short: "Read-only", tone: "attention"},
  rw: {label: "Read & write", short: "Read & write", tone: "good"},
};

function parseIPv4BigInt(str) {
  const parts = str.split(".");
  if (parts.length !== 4) return null;
  let val = 0n;
  for (const part of parts) {
    if (!/^\d{1,3}$/.test(part) || (part.length > 1 && part[0] === "0")) return null;
    const n = Number(part);
    if (n < 0 || n > 255) return null;
    val = (val << 8n) | BigInt(n);
  }
  return val;
}

function parseIPv6BigInt(str) {
  if (!str || str.includes("%")) return null;
  let s = str;
  // Handle embedded IPv4 tail (e.g. ::ffff:192.168.1.1)
  const lastColon = s.lastIndexOf(":");
  if (lastColon >= 0 && s.slice(lastColon + 1).includes(".")) {
    const v4 = parseIPv4BigInt(s.slice(lastColon + 1));
    if (v4 === null) return null;
    const hi = Number((v4 >> 16n) & 0xffffn).toString(16);
    const lo = Number(v4 & 0xffffn).toString(16);
    s = `${s.slice(0, lastColon)}:${hi}:${lo}`;
  }
  const halves = s.split("::");
  if (halves.length > 2) return null;
  const left = halves[0] ? halves[0].split(":") : [];
  const right = halves.length === 2 && halves[1] ? halves[1].split(":") : [];
  const total = left.length + right.length;
  if (halves.length === 1 ? total !== 8 : total >= 8) return null;
  const groups = [...left, ...Array(8 - total).fill("0"), ...right];
  let val = 0n;
  for (const g of groups) {
    if (!/^[0-9a-fA-F]{1,4}$/.test(g)) return null;
    val = (val << 16n) | BigInt(parseInt(g, 16));
  }
  return val;
}

function parseIPAddr(raw) {
  const s = String(raw || "").trim();
  if (!s) return null;
  if (!s.includes(":")) {
    const v4 = parseIPv4BigInt(s);
    return v4 === null ? null : {family: 4, bits: 32, value: v4, mapped: false};
  }
  const v6 = parseIPv6BigInt(s);
  if (v6 === null) return null;
  // Unmap IPv4-mapped IPv6 (::ffff:0:0/96) just like Go's netip.Addr.Unmap()
  if ((v6 >> 32n) === 0xffffn) {
    return {family: 4, bits: 32, value: v6 & 0xffffffffn, mapped: true};
  }
  return {family: 6, bits: 128, value: v6, mapped: false};
}

function parseACLClientSpec(raw) {
  const s = String(raw || "").trim();
  if (!s) return {ok: false, error: "Enter an IP address or CIDR subnet"};
  if (s === "*") return {ok: true, any: true};
  const slash = s.indexOf("/");
  if (slash >= 0) {
    const hostPart = s.slice(0, slash);
    const lenPart = s.slice(slash + 1);
    if (!/^\d{1,3}$/.test(lenPart) || (lenPart.length > 1 && lenPart[0] === "0")) {
      return {ok: false, error: "Invalid CIDR prefix length"};
    }
    const parsed = parseIPAddr(hostPart);
    if (!parsed) return {ok: false, error: "Invalid IP address in CIDR"};
    if (parsed.mapped) return {ok: false, error: "Use IPv4 CIDR notation instead of IPv4-mapped IPv6"};
    const prefixLen = Number(lenPart);
    if (prefixLen < 0 || prefixLen > parsed.bits) {
      return {ok: false, error: `CIDR prefix must be 0–${parsed.bits}`};
    }
    const shift = BigInt(parsed.bits - prefixLen);
    const mask = prefixLen === 0 ? 0n : (((1n << BigInt(parsed.bits)) - 1n) >> shift) << shift;
    return {ok: true, any: false, family: parsed.family, network: parsed.value & mask, mask, prefixLen};
  }
  const parsed = parseIPAddr(s);
  if (!parsed) return {ok: false, error: "Invalid IPv4 or IPv6 address"};
  const mask = (1n << BigInt(parsed.bits)) - 1n;
  return {ok: true, any: false, family: parsed.family, network: parsed.value, mask, prefixLen: parsed.bits};
}

function aclClientMatches(spec, ipParsed) {
  if (!spec?.ok || !ipParsed) return false;
  if (spec.any) return true;
  if (spec.family !== ipParsed.family) return false;
  return (ipParsed.value & spec.mask) === spec.network;
}

function aclRuleClientValue(rule) {
  return String(rule.client || "").trim();
}

function normalizeDraftRules(draft) {
  return draft.map((r) => {
    const out = {client: aclRuleClientValue(r), dir: r.dir || "*", access: r.access || "none"};
    const note = String(r.note || "").trim();
    if (note) out.note = note;
    return out;
  });
}

function aclRulesEqual(a, b) {
  if (a.length !== b.length) return false;
  for (let i = 0; i < a.length; i++) {
    if (a[i].client !== b[i].client || a[i].dir !== b[i].dir || a[i].access !== b[i].access || (a[i].note || "") !== (b[i].note || "")) {
      return false;
    }
  }
  return true;
}

function syncDraftFromSaved() {
  const saved = Array.isArray(shareConfig?.acl) ? shareConfig.acl : [];
  aclDraft = saved.map((r) => ({
    client: String(r.client || ""),
    dir: r.dir || "*",
    access: r.access || "none",
    note: r.note || "",
  }));
  aclDirty = false;
}

function getKnownShareDirs() {
  const list = shareDirs.length ? shareDirs : (lastCore?.dirs || []);
  return [...list].sort((a, b) => (a.name || a.id).localeCompare(b.name || b.id));
}

const shareDirName = (d) => `${d.name || d.id}${d.mode === "shared" ? " · Shared" : ""}`;
function shareDirLabel(dirId) {
  if (dirId === "*") return "All directories (*)";
  const found = getKnownShareDirs().find((d) => d.id === dirId);
  return found ? shareDirName(found) : `Unknown directory (${String(dirId).slice(0, 8)})`;
}

function validateACLDraft() {
  const errors = [];
  const compiled = [];
  aclDraft.forEach((rule, idx) => {
    const clientVal = aclRuleClientValue(rule);
    const spec = parseACLClientSpec(clientVal);
    if (!spec.ok) errors.push({index: idx, message: `Rule #${idx + 1}: ${spec.error}.`});
    compiled.push({spec, dir: rule.dir || "*", access: rule.access || "none", index: idx + 1, clientVal});
  });
  return {errors, compiled};
}

function evalCompiledACL(compiled, ipParsed, dirId) {
  let access = "none";
  let matched = 0;
  let matchedRule = null;
  for (const r of compiled) {
    if (!aclClientMatches(r.spec, ipParsed)) continue;
    if (r.dir !== "*" && (dirId === "*" || r.dir !== dirId)) continue;
    access = r.access;
    matched = r.index;
    matchedRule = r;
  }
  return {access, matched, matchedRule};
}

function syncWritableControl() {
  const hasSavedACL = Array.isArray(shareConfig?.acl) && shareConfig.acl.length > 0;
  const writableInput = shareForm.elements.writable;
  writableInput.disabled = hasSavedACL;
  $("#share-writable-note").hidden = !hasSavedACL;
}

function updateACLMeta() {
  const saved = Array.isArray(shareConfig?.acl) ? shareConfig.acl : [];
  const normalized = normalizeDraftRules(aclDraft);
  aclDirty = !aclRulesEqual(normalized, saved);
  const {errors, compiled} = validateACLDraft();

  const hasVisibleErrors = errors.some((err) => {
    const rule = aclDraft[err.index];
    return !(rule?._pristine && !aclRuleClientValue(rule));
  });
  const aclBadge = $("#acl-badge");
  if (hasVisibleErrors) {
    aclBadge.textContent = `${count(aclDraft.length, "rule")} · Invalid`;
    aclBadge.className = "badge error";
  } else if (aclDraft.length === 0) {
    aclBadge.textContent = aclDirty ? "Unrestricted · Unsaved" : "Unrestricted";
    aclBadge.className = `badge ${aclDirty ? "attention" : ""}`;
  } else {
    aclBadge.textContent = `${count(aclDraft.length, "rule")}${aclDirty ? " · Unsaved" : " active"}`;
    aclBadge.className = `badge ${aclDirty ? "attention" : "good"}`;
  }

  $("#acl-footer").hidden = aclDraft.length === 0 && !aclDirty;
  $("#acl-save").disabled = sharePending || !shareConfig || !aclDirty || errors.length > 0;
  $("#acl-discard").hidden = !aclDirty;
  $("#acl-discard").disabled = sharePending;
  $("#acl-clear").hidden = aclDraft.length === 0;
  $("#acl-clear").disabled = sharePending || !shareConfig;

  // Compute policy-level hints and warnings (field validation errors show inline per row)
  const hints = [];
  if (!errors.length && aclDraft.length > 0) {
    const dirs = getKnownShareDirs();
    const knownIds = new Set(dirs.map((d) => d.id));
    for (let i = 0; i < aclDraft.length; i++) {
      const r = aclDraft[i];
      if (r.dir !== "*" && dirs.length > 0 && !knownIds.has(r.dir)) {
        hints.push({tone: "warn", text: `Rule #${i + 1} references a directory (${r.dir.slice(0, 8)}) that is not currently live.`});
      }
      if (i > 0 && aclRuleClientValue(r) === "*" && r.dir === "*") {
        const onlyDenyBefore = i === 1 && aclRuleClientValue(aclDraft[0]) === "*" && aclDraft[0].dir === "*" && aclDraft[0].access === "none";
        if (!onlyDenyBefore) {
          hints.push({tone: "warn", text: `Rule #${i + 1} (Any IP · All directories) overrides all ${count(i, "rule")} above it.`});
        }
      }
    }
    if (aclDraft.length > 0 && !(aclRuleClientValue(aclDraft[0]) === "*" && aclDraft[0].dir === "*")) {
      hints.push({tone: "info", text: "Any IP or directory not matched by a rule defaults to No access."});
    }
  }
  const hintsEl = $("#acl-hints");
  if (hints.length) {
    hintsEl.replaceChildren(...hints.map((h) => el("div", h.text, `acl-hint${h.tone === "error" ? " is-error" : h.tone === "warn" ? " is-warn" : ""}`)));
    hintsEl.hidden = false;
  } else {
    hintsEl.replaceChildren();
    hintsEl.hidden = true;
  }

  renderACLTester(compiled, errors.length > 0);
}

function renderACLTester(compiled, hasErrors) {
  const tester = $("#acl-tester");
  if (!aclDraft.length) {
    tester.hidden = true;
    return;
  }
  tester.hidden = false;

  // Build quick-test IP chips from rules + common examples
  const chips = [];
  const seen = new Set();
  const pushChip = (ip, label) => {
    if (!ip || seen.has(ip)) return;
    seen.add(ip);
    chips.push({ip, label: label ? `${ip} (${label})` : ip});
  };
  for (const r of aclDraft) {
    const raw = String(r.client || "").trim();
    if (raw && raw !== "*") {
      const base = raw.includes("/") ? raw.split("/")[0] : raw;
      if (parseIPAddr(base)) pushChip(base, r.note || "");
    }
  }
  pushChip("127.0.0.1", "localhost");
  pushChip("192.0.2.99", "unlisted");

  if (!aclTestIP && chips.length) {
    aclTestIP = chips[0].ip;
    $("#acl-test-ip").value = aclTestIP;
  }
  const chipsWrap = $("#acl-test-chips");
  chipsWrap.replaceChildren(...chips.slice(0, 8).map((c) => {
    const b = el("button", c.label, "acl-chip");
    b.type = "button";
    b.setAttribute("aria-pressed", String(aclTestIP.trim() === c.ip));
    b.onclick = () => {
      aclTestIP = c.ip;
      $("#acl-test-ip").value = c.ip;
      updateACLMeta();
    };
    return b;
  }));

  const out = $("#acl-test-output");
  if (hasErrors) {
    out.replaceChildren(el("p", "Fix rule validation errors above to simulate access.", "muted"));
    return;
  }
  const rawIP = aclTestIP.trim();
  if (!rawIP) {
    out.replaceChildren(el("p", "Enter an IP address or pick a sample IP above.", "muted"));
    return;
  }
  const parsed = parseIPAddr(rawIP);
  if (!parsed) {
    out.replaceChildren(el("p", `“${rawIP}” is not a valid IPv4 or IPv6 address.`, "error"));
    return;
  }

  const dirs = getKnownShareDirs();
  const defRes = evalCompiledACL(compiled, parsed, "*");
  const dirResults = dirs.map((d) => ({id: d.id, name: shareDirName(d), ...evalCompiledACL(compiled, parsed, d.id)}));
  const canRead = defRes.access !== "none" || dirResults.some((r) => r.access !== "none");
  const canWrite = defRes.access === "rw" || dirResults.some((r) => r.access === "rw");

  const summary = el("div", null, "acl-test-summary");
  const summaryLeft = el("span", `${rawIP} · Share root /`);
  const summaryBadge = !canRead ? badge("Blocked (403)", "error")
    : canWrite ? badge("Can mount · Read & write", "good")
    : badge("Can mount · Read-only", "attention");
  summary.append(summaryLeft, summaryBadge);

  const grid = el("div", null, "acl-test-grid");
  const ruleDesc = (res) => {
    if (!res.matched) return "Default (no matching rule)";
    const r = res.matchedRule;
    return `Rule #${res.matched} · ${r.clientVal} → ${r.dir === "*" ? "All dirs" : shareDirLabel(r.dir)}`;
  };
  for (const dr of dirResults) {
    const item = el("div", null, "acl-test-item");
    const top = el("div", null, "acl-test-item-top");
    const title = el("div", null, "acl-test-item-name");
    title.append(icon("folder"), el("span", dr.name));
    const meta = ACL_ACCESS_META[dr.access];
    top.append(title, badge(meta.short, meta.tone));
    item.append(top, el("span", ruleDesc(dr), "acl-test-item-rule"));
    grid.append(item);
  }
  // Also show default/future directories card
  const defItem = el("div", null, "acl-test-item");
  const defTop = el("div", null, "acl-test-item-top");
  const defTitle = el("div", null, "acl-test-item-name");
  defTitle.append(icon("shield"), el("span", dirs.length ? "Other / future directories" : "All directories"));
  const defMeta = ACL_ACCESS_META[defRes.access];
  defTop.append(defTitle, badge(defMeta.short, defMeta.tone));
  defItem.append(defTop, el("span", ruleDesc(defRes), "acl-test-item-rule"));
  grid.append(defItem);

  out.replaceChildren(summary, grid);
}

function applyACLTemplate(rules) {
  aclDraft = rules.map((r) => ({
    client: String(r.client || ""),
    dir: r.dir || "*",
    access: r.access || "none",
    note: r.note || "",
  }));
  renderACL();
}

function addACLRule(rule, focusIP = false) {
  aclDraft.push({
    client: String(rule.client || ""),
    dir: rule.dir || "*",
    access: rule.access || "none",
    note: rule.note || "",
    _pristine: !String(rule.client || "").trim(),
  });
  renderACL();
  if (focusIP) {
    const inputs = $$("#acl-rules-wrap .acl-ip-input");
    inputs.at(-1)?.focus();
  }
}

function renderACL() {
  const wrap = $("#acl-rules-wrap");
  const dirs = getKnownShareDirs();

  if (!aclDraft.length) {
    const box = el("div", null, "acl-empty");
    box.append(el("p", "No access rules configured — all clients use the global share mode above. Start from a template or add rules above:"));
    const templates = el("div", null, "acl-templates");
    templates.append(
      button("Deny all (allowlist only)", () => applyACLTemplate([
        {client: "*", dir: "*", access: "none", note: "Default deny"},
      ])),
      button("Read all + specific writers", () => applyACLTemplate([
        {client: "*", dir: "*", access: "none", note: "Default deny"},
        {client: "*", dir: "*", access: "ro", note: "Read all"},
      ])),
      button("Localhost only (RW)", () => applyACLTemplate([
        {client: "*", dir: "*", access: "none", note: "Default deny"},
        {client: "127.0.0.1", dir: "*", access: "rw", note: "Localhost"},
        {client: "::1", dir: "*", access: "rw", note: "Localhost IPv6"},
      ])),
    );
    box.append(templates);
    wrap.replaceChildren(box);
    updateACLMeta();
    return;
  }

  const list = el("div", null, "acl-list");
  const head = el("div", null, "acl-head-row");
  head.append(
    el("span", "#"),
    el("span", "Client (IP / CIDR)"),
    el("span", "Directory"),
    el("span", "Access"),
    el("span", "Note"),
    el("span", "Actions", "acl-col-actions"),
  );
  list.append(head);

  aclDraft.forEach((rule, idx) => {
    const row = el("div", null, "acl-rule");
    row.dataset.access = rule.access;
    row.dataset.index = String(idx);

    const num = el("span", String(idx + 1), "acl-rule-num");

    // Client cell: uniform IP/CIDR input + attached Any (*) toggle
    const clientCell = el("div", null, "acl-cell acl-cell-client");
    clientCell.append(el("span", "Client (IP / CIDR)", "acl-cell-label"));
    const clientGroup = el("div", null, "acl-client-group");
    const ipInput = el("input", null, "acl-ip-input");
    ipInput.type = "text";
    ipInput.value = rule.client;
    ipInput.placeholder = "IP or CIDR";
    ipInput.spellcheck = false;
    ipInput.autocomplete = "off";
    ipInput.setAttribute("aria-label", `Rule ${idx + 1} client IP or CIDR`);

    const anyBtn = el("button", "Any", "acl-any-btn");
    anyBtn.type = "button";
    anyBtn.title = "Match any IP (*)";
    anyBtn.setAttribute("aria-label", `Rule ${idx + 1}: match any IP`);

    const errNode = el("span", "", "acl-rule-err");
    errNode.hidden = true;

    const syncClientState = () => {
      const trimmed = String(ipInput.value || "").trim();
      const isAny = trimmed === "*";
      anyBtn.setAttribute("aria-pressed", String(isAny));
      const spec = parseACLClientSpec(trimmed);
      const showError = !spec.ok && !(rule._pristine && !trimmed);
      ipInput.classList.toggle("is-invalid", showError);
      row.classList.toggle("is-invalid", showError);
      errNode.textContent = showError ? spec.error : "";
      errNode.hidden = !showError;
    };
    syncClientState();

    ipInput.oninput = () => {
      rule.client = ipInput.value;
      if (rule._pristine && ipInput.value.trim()) rule._pristine = false;
      syncClientState();
      updateACLMeta();
    };
    ipInput.onblur = () => {
      if (rule._pristine) {
        rule._pristine = false;
        syncClientState();
        updateACLMeta();
      }
    };
    anyBtn.onclick = () => {
      const wasAny = String(rule.client || "").trim() === "*";
      rule.client = wasAny ? "" : "*";
      rule._pristine = wasAny;
      ipInput.value = rule.client;
      syncClientState();
      updateACLMeta();
      if (wasAny) ipInput.focus();
    };
    clientGroup.append(ipInput, anyBtn);
    clientCell.append(clientGroup, errNode);

    // Directory cell
    const dirCell = el("div", null, "acl-cell");
    dirCell.append(el("span", "Directory", "acl-cell-label"));
    const dirWrap = el("div", null, "acl-select-wrap");
    const dirSel = el("select");
    dirSel.setAttribute("aria-label", `Rule ${idx + 1} directory`);
    dirSel.append(Object.assign(el("option", "All directories (*)"), {value: "*"}));
    for (const d of dirs) {
      dirSel.append(Object.assign(el("option", shareDirName(d)), {value: d.id}));
    }
    if (rule.dir !== "*" && !dirs.some((d) => d.id === rule.dir)) {
      dirSel.append(Object.assign(el("option", `Unknown directory (${rule.dir.slice(0, 8)})`), {value: rule.dir}));
    }
    dirSel.value = rule.dir;
    dirSel.onchange = () => {
      rule.dir = dirSel.value;
      updateACLMeta();
    };
    dirWrap.append(dirSel);
    dirCell.append(dirWrap);

    // Access cell
    const accCell = el("div", null, "acl-cell");
    accCell.append(el("span", "Access", "acl-cell-label"));
    const accWrap = el("div", null, "acl-select-wrap acl-access-wrap");
    const accDot = el("span", null, `acl-access-dot tone-${rule.access}`);
    accDot.setAttribute("aria-hidden", "true");
    const accSel = el("select", null, "acl-access-select");
    accSel.setAttribute("aria-label", `Rule ${idx + 1} access`);
    for (const [val, meta] of Object.entries(ACL_ACCESS_META)) {
      accSel.append(Object.assign(el("option", meta.label), {value: val}));
    }
    accSel.value = rule.access;
    accSel.onchange = () => {
      rule.access = accSel.value;
      row.dataset.access = rule.access;
      accDot.className = `acl-access-dot tone-${rule.access}`;
      updateACLMeta();
    };
    accWrap.append(accDot, accSel);
    accCell.append(accWrap);

    // Note cell
    const noteCell = el("div", null, "acl-cell acl-cell-note");
    noteCell.append(el("span", "Note", "acl-cell-label"));
    const noteInput = el("input");
    noteInput.type = "text";
    noteInput.maxLength = 120;
    noteInput.value = rule.note || "";
    noteInput.placeholder = "Optional note";
    noteInput.setAttribute("aria-label", `Rule ${idx + 1} note`);
    noteInput.oninput = () => {
      rule.note = noteInput.value;
      updateACLMeta();
    };
    noteCell.append(noteInput);

    // Row actions
    const acts = el("div", null, "acl-row-actions");
    const up = button(`Move rule ${idx + 1} up`, () => {
      if (idx === 0) return;
      [aclDraft[idx - 1], aclDraft[idx]] = [aclDraft[idx], aclDraft[idx - 1]];
      renderACL();
    }, {glyph: "arrow-up", compact: true, cls: "icon-button quiet"});
    up.disabled = idx === 0;
    const down = button(`Move rule ${idx + 1} down`, () => {
      if (idx === aclDraft.length - 1) return;
      [aclDraft[idx], aclDraft[idx + 1]] = [aclDraft[idx + 1], aclDraft[idx]];
      renderACL();
    }, {glyph: "arrow-down", compact: true, cls: "icon-button quiet"});
    down.disabled = idx === aclDraft.length - 1;
    const del = button(`Remove rule ${idx + 1}`, () => {
      aclDraft.splice(idx, 1);
      renderACL();
    }, {glyph: "x", compact: true, cls: "icon-button quiet danger-icon"});
    acts.append(up, down, del);

    row.append(num, clientCell, dirCell, accCell, noteCell, acts);
    list.append(row);
  });

  wrap.replaceChildren(list);
  updateACLMeta();
}

$("#acl-add-deny").onclick = () => addACLRule({client: "*", dir: "*", access: "none"});
$("#acl-add-read-all").onclick = () => addACLRule({client: "*", dir: "*", access: "ro"});
$("#acl-add-ip-write-all").onclick = () => addACLRule({client: "", dir: "*", access: "rw"}, true);
$("#acl-add-ip-dir-rw").onclick = () => {
  const firstDir = getKnownShareDirs()[0]?.id || "*";
  addACLRule({client: "", dir: firstDir, access: "rw"}, true);
};
$("#acl-add-custom").onclick = () => addACLRule({client: "", dir: "*", access: "ro"}, true);
$("#acl-discard").onclick = () => { syncDraftFromSaved(); renderACL(); };
$("#acl-test-ip").oninput = (event) => {
  aclTestIP = event.target.value;
  updateACLMeta();
};

function saveShareACL(rules, successMsg) {
  if (!shareConfig) return;
  const payload = {
    enabled: shareConfig.enabled,
    writable: shareConfig.writable,
    host: shareConfig.host,
    port: shareConfig.port,
    backend: "native",
    acl: rules,
  };
  return shareTask(async () => {
    try {
      const result = await api("PUT", "/api/share", payload);
      aclDirty = false;
      renderShare(result);
      flash(successMsg);
    } catch (error) {
      flash(`Could not save access rules: ${error.message}`, true);
      await loadShare();
    }
  });
}

$("#acl-save").onclick = () => {
  const {errors} = validateACLDraft();
  if (errors.length) return flash(errors[0].message, true);
  saveShareACL(normalizeDraftRules(aclDraft), "Access control rules saved.");
};

$("#acl-clear").onclick = () => {
  const hasSaved = Array.isArray(shareConfig?.acl) && shareConfig.acl.length > 0;
  if (!hasSaved) {
    aclDraft = [];
    renderACL();
    return;
  }
  action({
    title: "Clear all ACL rules?",
    description: "Remove all WebDAV IP access rules? Without ACL rules, every reachable client gets the global share read-only or read-write setting.",
    submit: "Clear all rules", danger: true,
    run: async () => {
      const result = await api("PUT", "/api/share", {
        enabled: shareConfig.enabled,
        writable: shareConfig.writable,
        host: shareConfig.host,
        port: shareConfig.port,
        backend: "native",
        acl: [],
      });
      aclDirty = false;
      renderShare(result);
    },
    done: () => flash("All ACL rules cleared."),
  });
};

function renderShare({config, status}) {
  if (!config || typeof config.host !== "string" || typeof status?.running !== "boolean") {
    throw new Error("The service did not return share settings and status.");
  }
  shareConfig = config;
  shareForm.elements.enabled.checked = config.enabled;
  shareForm.elements.writable.checked = config.writable;
  shareForm.elements.host.value = config.host;
  shareForm.elements.port.value = config.port;
  const host = status.host || config.host, port = status.port || config.port;
  const endpoint = address(host, port);
  const aclCount = Number(status.acl_rules || 0);
  const modeText = aclCount > 0
    ? `ACL (${count(aclCount, "rule")}) · ${status.writable ? "read-write" : "read-only"}`
    : (status.writable ? "read-write" : "read-only");
  const details = status.running ? `http://${endpoint}/ · ${modeText}` : "The share is not running.";
  $("#share-status").textContent = `${details}${status.error ? ` · ${status.error}` : ""}`;
  const b = $("#share-badge");
  b.hidden = false;
  b.textContent = status.running ? "Serving" : config.enabled ? "Not running" : "Disabled";
  b.className = `badge ${status.running ? "good" : config.enabled ? "attention" : ""}`;
  $("#share-macos").textContent = `http://${endpoint}/`;
  $("#share-gvfs").textContent = `gvfs-mount dav://${endpoint}/`;
  $("#share-davfs").textContent = `mount -t davfs http://${endpoint}/ /mnt/okdisk`;
  $("#share-mount").hidden = false;
  syncWritableControl();
  if (!aclDirty) syncDraftFromSaved();
  renderACL();
}
async function shareTask(run) {
  if (sharePending) return;
  sharePending = true;
  const refresh = $("#refresh-share");
  const focused = document.activeElement;
  refresh.disabled = true;
  shareFields.disabled = true;
  $("#acl-save").disabled = true;
  try { await run(); }
  finally {
    sharePending = false;
    refresh.disabled = false;
    shareFields.disabled = !shareConfig;
    syncWritableControl();
    updateACLMeta();
    if (page() === "sharing" && document.activeElement === document.body &&
        (focused === refresh || shareFields.contains(focused))) focused.focus();
  }
}
async function loadShare() {
  const dirsPromise = api("GET", "/admin/files/v1/dirs").then((res) => {
    if (Array.isArray(res?.dirs)) shareDirs = res.dirs;
  }).catch(() => {});
  try {
    const [shareRes] = await Promise.all([api("GET", "/api/share"), dirsPromise]);
    renderShare(shareRes);
  } catch (error) {
    $("#share-status").textContent = `Could not load share settings: ${error.message}`;
    $("#share-badge").hidden = true;
    $("#share-mount").hidden = true;
    $("#acl-rules-wrap").replaceChildren(el("p", `Could not load access rules: ${error.message}`, "inset error"));
  }
}
function refreshShare() { return shareTask(loadShare); }
$("#refresh-share").onclick = refreshShare;
shareForm.onsubmit = (event) => {
  event.preventDefault();
  const data = formData(shareForm);
  const hasSavedACL = Array.isArray(shareConfig?.acl) && shareConfig.acl.length > 0;
  const config = {
    enabled: data.enabled === "on",
    writable: hasSavedACL ? Boolean(shareConfig.writable) : data.writable === "on",
    host: data.host.trim(),
    port: Number(data.port),
    backend: "native",
  };
  if (hasSavedACL) config.acl = shareConfig.acl;
  shareTask(async () => {
    try {
      renderShare(await api("PUT", "/api/share", config));
      flash("Share settings saved.");
    } catch (error) {
      flash(`Could not confirm the share save: ${error.message}`, true);
      await loadShare();
    }
  });
};

// Insights: interactive directory size donut, store color assignments, biggest items, and store capacity.
const INSIGHT_SVG_NS = "http://www.w3.org/2000/svg";
const STORE_PALETTE = ["#e8c76c", "#70d6bb", "#73adff", "#e07a6c", "#75efa0", "#c4a8fa", "#ff8ecf", "#a9a9a9"];
const RECYCLE_BIN_COLOR = "#e8c76c";
const OTHER_DISK_COLOR = "#4a4a4a";
const REST_GROUP_COLOR = "#7c7c7c";
const FREE_SPACE_COLOR = "#191919";
const DIR_PALETTE = [
  "#73adff", "#70d6bb", "#c4a8fa", "#75efa0", "#ff8ecf", "#6bd4e8",
  "#f29f6d", "#a8df65", "#9b9bff", "#e8899c", "#58c49f", "#d89ef5",
];
let insightsRequest = null;
const insightsState = {
  core: null,
  metric: "logical", // "logical" | "replicated"
  filterStoreId: null,
  drillDirId: null,
  biggestTab: "files", // "files" | "entries"
  storeSelection: {}, // storeId -> segmentId
};

function hashString(str) {
  let h = 0x811c9dc5;
  const text = String(str || "");
  for (let i = 0; i < text.length; i++) {
    h ^= text.charCodeAt(i);
    h = Math.imul(h, 0x01000193);
  }
  return h >>> 0;
}

function dirColor(dirOrKey) {
  const key = typeof dirOrKey === "string" ? dirOrKey : (dirOrKey?.id || dirOrKey?.name || "");
  return DIR_PALETTE[hashString(key) % DIR_PALETTE.length];
}

// How a directory keeps its files: copies on several stores, or one copy spread over disks.
function dirKindText(d, badged = false) {
  if (d?.mode !== "shared") return count(d.replicas, "replica");
  const disks = count(Number.isFinite(d.members) ? d.members : (d.stores || []).length, "disk");
  return badged ? disks : `Shared · ${disks}`;
}
function fmtPct(part, whole) {
  if (!Number.isFinite(part) || !Number.isFinite(whole) || whole <= 0 || part <= 0) return "0%";
  const p = (part / whole) * 100;
  if (p < 0.1) return "<0.1%";
  return `${Number(p.toFixed(1))}%`;
}

function buildStoreColorMap(stores) {
  const map = new Map();
  const baseCounts = new Map();
  for (const s of stores || []) {
    const base = (s.path || "").replace(/\/+$/, "").split("/").filter(Boolean).at(-1) || s.id.slice(0, 8);
    baseCounts.set(base, (baseCounts.get(base) || 0) + 1);
  }
  (stores || []).forEach((s, i) => {
    const parts = (s.path || "").replace(/\/+$/, "").split("/").filter(Boolean);
    const base = parts.at(-1) || s.id.slice(0, 8);
    let shortName = base;
    if ((baseCounts.get(base) || 0) > 1 && parts.length >= 2) shortName = `${parts.at(-2)}/${base}`;
    map.set(s.id, {
      color: STORE_PALETTE[i % STORE_PALETTE.length],
      shortName,
      store: s,
    });
  });
  return map;
}

function storeDot(color) {
  const d = el("span", null, "store-dot");
  d.style.backgroundColor = color;
  return d;
}

function storePills(storeIds, storeMeta) {
  const wrap = el("div", null, "store-pills");
  for (const sid of storeIds || []) {
    const info = storeMeta.get(sid);
    const pill = el("span", null, "store-pill");
    const color = info?.color || "#626262";
    pill.append(storeDot(color), el("span", info?.shortName || sid.slice(0, 8)));
    if (info?.store?.path) pill.title = info.store.path;
    wrap.append(pill);
  }
  return wrap;
}

function multiSwatch(colors) {
  const wrap = el("span", null, "insight-swatch");
  const list = colors.length ? colors : ["#626262"];
  for (const c of list) {
    const seg = el("span");
    seg.style.backgroundColor = c;
    wrap.append(seg);
  }
  return wrap;
}

function multiBar(pctWidth, colors) {
  const track = el("div", null, "insight-bar-track");
  if (pctWidth <= 0) return track;
  const list = colors.length ? colors : ["#626262"];
  const clamped = Math.max(1.5, Math.min(100, pctWidth));
  const segWidth = clamped / list.length;
  for (const c of list) {
    const seg = el("span", null, "insight-bar-seg");
    seg.style.width = `${segWidth}%`;
    seg.style.backgroundColor = c;
    track.append(seg);
  }
  return track;
}

function annularArcPath(cx, cy, rOuter, rInner, startAngle, endAngle) {
  const sweep = endAngle - startAngle;
  if (sweep >= Math.PI * 2 - 1e-4) {
    const mid = startAngle + Math.PI;
    return `${annularArcPath(cx, cy, rOuter, rInner, startAngle, mid)} ${annularArcPath(cx, cy, rOuter, rInner, mid, startAngle + Math.PI * 2)}`;
  }
  const large = sweep > Math.PI ? 1 : 0;
  const ox1 = cx + rOuter * Math.cos(startAngle), oy1 = cy + rOuter * Math.sin(startAngle);
  const ox2 = cx + rOuter * Math.cos(endAngle), oy2 = cy + rOuter * Math.sin(endAngle);
  const ix2 = cx + rInner * Math.cos(endAngle), iy2 = cy + rInner * Math.sin(endAngle);
  const ix1 = cx + rInner * Math.cos(startAngle), iy1 = cy + rInner * Math.sin(startAngle);
  return [
    `M ${ox1.toFixed(2)} ${oy1.toFixed(2)}`,
    `A ${rOuter.toFixed(2)} ${rOuter.toFixed(2)} 0 ${large} 1 ${ox2.toFixed(2)} ${oy2.toFixed(2)}`,
    `L ${ix2.toFixed(2)} ${iy2.toFixed(2)}`,
    `A ${rInner.toFixed(2)} ${rInner.toFixed(2)} 0 ${large} 0 ${ix1.toFixed(2)} ${iy1.toFixed(2)}`,
    "Z",
  ].join(" ");
}

function svgEl(tag, attrs = {}) {
  const node = document.createElementNS(INSIGHT_SVG_NS, tag);
  for (const [k, v] of Object.entries(attrs)) node.setAttribute(k, String(v));
  return node;
}

function buildInteractiveDonut({items, total, defaultTitle, defaultSub, onSelect, storeMeta}) {
  const stage = el("div", null, "donut-stage");
  const wrap = el("div", null, "donut-wrap");
  const svg = svgEl("svg", {viewBox: "0 0 280 280", class: "donut-svg", role: "img", "aria-label": defaultTitle});
  const cx = 140, cy = 140, rOuter = 118, rInner = 64;

  const center = el("div", null, "donut-center");
  const centerTitle = el("span", defaultTitle, "donut-center-title");
  centerTitle.title = defaultTitle;
  const centerValue = el("strong", size(total), "donut-center-value");
  const centerSub = el("span", defaultSub, "donut-center-sub");
  center.append(centerTitle, centerValue, centerSub);

  const inspect = el("div", null, "donut-inspect");
  const setInspectDefault = () => {
    inspect.replaceChildren(el("span", onSelect ? "Hover a slice to inspect · Click a directory to explore its biggest items." : "Hover a slice or row to inspect size details.", "muted"));
  };
  setInspectDefault();

  const positive = items.filter((it) => it.value > 0);
  if (!positive.length || total <= 0) {
    svg.append(svgEl("circle", {cx, cy, r: (rOuter + rInner) / 2, fill: "none", stroke: "#2b2b2b", "stroke-width": rOuter - rInner}));
    wrap.append(svg, center);
    stage.append(wrap, inspect);
    return {stage, setActive: () => {}};
  }

  // Normalize tiny slivers so every non-empty directory stays interactive on the ring.
  const minAngle = positive.length > 1 ? 0.04 : 0;
  const rawAngles = positive.map((it) => (it.value / total) * Math.PI * 2);
  const clamped = rawAngles.map((a) => Math.max(a, minAngle));
  const sumAngle = clamped.reduce((s, a) => s + a, 0);
  const angles = clamped.map((a) => (a / sumAngle) * Math.PI * 2);

  const sliceNodes = new Map();
  const rowNodes = new Map();
  let angle = -Math.PI / 2;

  function setActive(id) {
    svg.classList.toggle("has-hover", Boolean(id));
    for (const [key, entry] of sliceNodes) {
      const on = key === id;
      entry.g.classList.toggle("is-active", on);
      entry.g.setAttribute("transform", on && (entry.dx || entry.dy) ? `translate(${entry.dx.toFixed(2)}, ${entry.dy.toFixed(2)})` : "");
    }
    for (const [key, rowEl] of rowNodes) rowEl.classList.toggle("is-active", key === id);
    if (!id) {
      setInspectDefault();
      return;
    }
    const item = positive.find((it) => it.id === id);
    if (!item) return;
    const head = el("div", null, "donut-inspect-head");
    const labelNode = el("strong", item.label);
    labelNode.title = item.label;
    head.append(labelNode, el("span", `${size(item.value)} (${fmtPct(item.value, total)})`));
    const body = [head];
    if (item.storeIds?.length) body.push(storePills(item.storeIds, storeMeta));
    else if (item.detail) body.push(el("small", item.detail, "muted"));
    inspect.replaceChildren(...body);
  }

  const hoverShift = positive.length > 1 ? 6 : 0;
  positive.forEach((item, idx) => {
    const start = angle;
    const end = angle + angles[idx];
    const mid = (start + end) / 2;
    angle = end;
    const dx = Math.cos(mid) * hoverShift;
    const dy = Math.sin(mid) * hoverShift;
    const g = svgEl("g", {
      class: "insight-slice",
      tabindex: "0",
      role: item.clickable && onSelect ? "button" : "graphics-symbol",
      "aria-label": `${item.label}: ${size(item.value)} (${fmtPct(item.value, total)})`,
    });
    const colors = item.colors.length ? item.colors.slice(0, 6) : ["#626262"];
    const bandWidth = (rOuter - rInner) / colors.length;
    colors.forEach((col, bi) => {
      const ro = rOuter - bi * bandWidth;
      const ri = bi === colors.length - 1 ? rInner : ro - bandWidth;
      const path = svgEl("path", {
        d: annularArcPath(cx, cy, ro, ri, start, end),
        fill: col,
        stroke: "#111111",
        "stroke-width": positive.length === 1 && colors.length === 1 ? "0" : "1.5",
        "stroke-linejoin": "round",
      });
      g.append(path);
    });
    g.addEventListener("mouseenter", () => setActive(item.id));
    g.addEventListener("mouseleave", () => setActive(null));
    g.addEventListener("focus", () => setActive(item.id));
    g.addEventListener("blur", () => setActive(null));
    if (item.clickable && onSelect) {
      g.addEventListener("click", () => onSelect(item));
      g.addEventListener("keydown", (event) => {
        if (event.key === "Enter" || event.key === " ") { event.preventDefault(); onSelect(item); }
      });
    }
    svg.append(g);
    sliceNodes.set(item.id, {g, dx, dy});
  });

  wrap.append(svg, center);
  stage.append(wrap, inspect);
  return {
    stage,
    setActive,
    registerRow(id, node) { rowNodes.set(id, node); },
  };
}

function renderInsights(core) {
  insightsState.core = core;
  const root = $("#insights-content");
  if (!core || core.initialized === false) {
    render("#insights-content", el("div", null, "card"));
    $("#insights-content .card").append(empty("drive", "No catalog data yet", "Register stores and create directories to see storage insights.", link("Go to Stores", "#stores", "chevron")));
    return;
  }

  const stores = core.stores || [];
  const allDirs = core.dirs || [];
  const summary = core.summary || {};
  const storeMeta = buildStoreColorMap(stores);

  // Keep filter/drill valid after a refresh.
  if (insightsState.filterStoreId && !stores.some((s) => s.id === insightsState.filterStoreId)) {
    insightsState.filterStoreId = null;
  }
  if (insightsState.drillDirId && !allDirs.some((d) => d.id === insightsState.drillDirId)) {
    insightsState.drillDirId = null;
  }

  const stack = el("div", null, "insights-stack");

  // 1. Summary metric strip (deduplicate physical filesystems by fs_dev so shared disks aren't double-counted).
  const seenDev = new Set();
  let diskTotal = 0, diskUsed = 0, diskFree = 0, diskOnlineCount = 0;
  let highFullStores = 0;
  for (const s of stores) {
    if (!s.online || !Number.isFinite(s.total_bytes) || s.total_bytes <= 0) continue;
    diskOnlineCount++;
    if ((s.used_bytes / s.total_bytes) >= 0.85) highFullStores++;
    const key = Number.isFinite(s.fs_dev) ? String(s.fs_dev) : s.id;
    if (seenDev.has(key)) continue;
    seenDev.add(key);
    diskTotal += s.total_bytes;
    diskUsed += Math.max(0, s.used_bytes || 0);
    diskFree += Math.max(0, s.free_bytes || 0);
  }
  const onlineCount = stores.filter((s) => s.online).length;
  const offlineCount = stores.length - onlineCount;
  const liveBytes = summary.total_live_bytes || 0;
  const repBytes = summary.total_replicated_bytes || 0;
  const trashBytes = summary.total_trash_bytes || 0;
  const liveFiles = summary.total_live_files || 0;

  const metrics = el("div", null, "insights-metrics");
  metrics.append(
    metric("folder", "Logical data", size(liveBytes), `${count(liveFiles, "file")} across ${count(allDirs.length, "directory")}`),
    metric("pie", "Replicated footprint", size(repBytes), trashBytes > 0 ? `Plus ${size(trashBytes)} in Recycle bin` : "Total data across all replicas"),
    metric("drive", "Disk capacity", diskTotal > 0 ? fmtPct(diskUsed, diskTotal) : "—",
      diskTotal > 0 ? `${size(diskUsed)} used of ${size(diskTotal)} · ${size(diskFree)} free${seenDev.size < diskOnlineCount ? " (unique disks)" : ""}` : "No online stores",
      diskTotal > 0 && (diskUsed / diskTotal) >= 0.85 ? "attention" : ""),
    metric("activity", "Store health", `${onlineCount} of ${stores.length}`,
      !stores.length ? "No stores registered" : offlineCount ? `${count(offlineCount, "store")} offline` : highFullStores ? `${count(highFullStores, "store")} over 85% full` : "All stores online",
      offlineCount ? "error" : highFullStores ? "attention" : stores.length ? "good" : ""),
  );
  stack.append(metrics);

  if (!stores.length) {
    const emptyCard = el("div", null, "card");
    emptyCard.append(empty("drive", "Start by registering a store", "Register a mounted disk or folder to see capacity and directory graphs.", link("Go to Stores", "#stores", "chevron")));
    stack.append(emptyCard);
    root.replaceChildren(stack);
    return;
  }

  // 2. Store color legend & interactive store filter bar.
  const legendCard = el("div", null, "card store-legend-bar");
  legendCard.append(el("span", "Stores", "store-legend-label"));
  const allChip = el("button", "All stores", "store-chip");
  allChip.type = "button";
  allChip.setAttribute("aria-pressed", String(!insightsState.filterStoreId));
  allChip.onclick = () => {
    insightsState.filterStoreId = null;
    renderInsights(core);
  };
  legendCard.append(allChip);
  for (const s of stores) {
    const meta = storeMeta.get(s.id);
    const chip = el("button", null, "store-chip");
    chip.type = "button";
    chip.title = s.path || s.id;
    const active = insightsState.filterStoreId === s.id;
    chip.setAttribute("aria-pressed", String(active));
    const pctText = s.online && s.total_bytes > 0 ? fmtPct(s.used_bytes, s.total_bytes) : s.online ? "Online" : "Offline";
    chip.append(storeDot(meta.color), el("span", meta.shortName), el("span", pctText, s.online ? "store-chip-meta" : "store-chip-meta is-offline"));
    chip.onclick = () => {
      insightsState.filterStoreId = active ? null : s.id;
      if (insightsState.drillDirId) {
        const drilled = allDirs.find((d) => d.id === insightsState.drillDirId);
        if (insightsState.filterStoreId && drilled && !(drilled.stores || []).includes(insightsState.filterStoreId)) {
          insightsState.drillDirId = null;
        }
      }
      renderInsights(core);
    };
    legendCard.append(chip);
  }
  stack.append(legendCard);

  // 3. Interactive Directory Size Donut & Ranked Breakdown Card.
  const chartCard = el("div", null, "card");
  const filteredDirs = insightsState.filterStoreId
    ? allDirs.filter((d) => (d.stores || []).includes(insightsState.filterStoreId))
    : allDirs;
  const drilledDir = insightsState.drillDirId ? allDirs.find((d) => d.id === insightsState.drillDirId) : null;

  const chartHead = el("div", null, "card-head split");
  const chartTitleWrap = el("div");
  if (drilledDir) {
    chartTitleWrap.append(
      el("h2", `Inside “${drilledDir.name}”`),
      el("p", "Biggest top-level folders and files inside this directory."),
    );
  } else {
    const filterInfo = insightsState.filterStoreId ? storeMeta.get(insightsState.filterStoreId) : null;
    chartTitleWrap.append(
      el("h2", filterInfo ? `Directory sizes on ${filterInfo.shortName}` : "Directory sizes by assigned stores"),
      el("p", allDirs.some((d) => d.mode === "shared")
        ? "Each slice’s color bands show which stores hold that directory: replicas of a replicated one, the parts of a shared one. Click any directory to inspect its biggest items."
        : "Each slice’s color bands show which stores hold replicas of that directory. Click any directory to inspect its biggest items."),
    );
  }
  const controls = el("div", null, "insight-controls");
  if (!drilledDir) {
    const seg = el("div", null, "insight-seg");
    seg.setAttribute("role", "group");
    seg.setAttribute("aria-label", "Size metric");
    for (const [key, label] of [["logical", "Logical size"], ["replicated", "With replicas"]]) {
      const btn = el("button", label);
      btn.type = "button";
      btn.setAttribute("aria-pressed", String(insightsState.metric === key));
      btn.onclick = () => { insightsState.metric = key; renderInsights(core); };
      seg.append(btn);
    }
    controls.append(seg);
  }
  chartHead.append(chartTitleWrap, controls);
  chartCard.append(chartHead);

  if (drilledDir) {
    const crumb = el("div", null, "insight-crumb");
    const back = button("All directories", () => {
      insightsState.drillDirId = null;
      renderInsights(core);
    }, {glyph: "arrow-left"});
    const openFiles = link("Open in Files", "#files", "folder");
    openFiles.classList.add("insight-crumb-link");
    openFiles.addEventListener("click", () => { setTimeout(() => fileBrowser.refreshDirs(drilledDir.id), 0); });
    crumb.append(back, el("span", drilledDir.name, "insight-crumb-name"), storePills(drilledDir.stores, storeMeta), openFiles);
    if (drilledDir.mode === "shared") {
      const details = link("Disks & capacity", poolHref(drilledDir.id), "drive");
      details.classList.add("insight-crumb-link", "is-second");
      crumb.append(details);
    }
    chartCard.append(crumb);

    const topEntries = drilledDir.top_entries || [];
    const dirTotal = drilledDir.size_bytes || 0;
    const sumTop = topEntries.reduce((s, e) => s + (e.size_bytes || 0), 0);
    const items = topEntries.map((entry, idx) => ({
      id: `${entry.kind}:${entry.name}`,
      label: entry.kind === "folder" ? `${entry.name}/` : entry.name,
      kind: entry.kind,
      value: entry.size_bytes || 0,
      sub: entry.kind === "folder" ? count(entry.file_count || 0, "file") : "File",
      detail: entry.kind === "folder" ? `Folder · ${count(entry.file_count || 0, "file")}` : "Root file",
      colors: [dirColor(`${drilledDir.id}:${entry.kind}:${entry.name}`)],
      clickable: false,
    }));
    if (dirTotal > sumTop) {
      items.push({
        id: "__other__",
        label: "Other items",
        kind: "other",
        value: dirTotal - sumTop,
        sub: "Remaining items",
        detail: "Smaller items in this directory",
        colors: ["#626262"],
        clickable: false,
      });
    }
    if (!items.length || dirTotal <= 0) {
      chartCard.append(empty("folder", "Directory is empty", "Upload files to this directory to see its breakdown.", link("Go to Files", "#files", "chevron")));
    } else {
      const body = el("div", null, "donut-layout");
      const donut = buildInteractiveDonut({
        items,
        total: dirTotal,
        defaultTitle: drilledDir.name,
        defaultSub: `${count(drilledDir.file_count || 0, "file")} · ${dirKindText(drilledDir)}`,
        storeMeta,
      });
      const list = el("div", null, "insight-list");
      for (const it of items) {
        const row = el("div", null, "insight-row is-static");
        row.tabIndex = 0;
        const top = el("div", null, "insight-row-top");
        const title = el("span", null, "insight-row-title");
        title.append(multiSwatch(it.colors), el("span", it.label, "insight-row-name"));
        const nums = el("span", null, "insight-row-nums");
        nums.append(el("strong", size(it.value)), el("small", fmtPct(it.value, dirTotal)));
        top.append(title, nums);
        const metaRow = el("div", null, "insight-row-meta");
        metaRow.append(el("span", it.detail));
        row.append(top, multiBar((it.value / dirTotal) * 100, it.colors), metaRow);
        row.addEventListener("mouseenter", () => donut.setActive(it.id));
        row.addEventListener("mouseleave", () => donut.setActive(null));
        row.addEventListener("focus", () => donut.setActive(it.id));
        row.addEventListener("blur", () => donut.setActive(null));
        donut.registerRow(it.id, row);
        list.append(row);
      }
      body.append(donut.stage, list);
      chartCard.append(body);
    }
  } else if (!filteredDirs.length) {
    chartCard.append(empty("folder", insightsState.filterStoreId ? "No directories on this store" : "No directories yet",
      insightsState.filterStoreId ? "No live directories are assigned to the selected store." : "Create a directory in Files to see size graphs.",
      insightsState.filterStoreId ? button("Show all stores", () => { insightsState.filterStoreId = null; renderInsights(core); }) : link("Go to Files", "#files", "chevron")));
  } else {
    const dirValue = (d) => insightsState.metric === "replicated" ? (d.replicated_bytes || 0) : (d.size_bytes || 0);
    const sortedDirs = [...filteredDirs].sort((a, b) => dirValue(b) - dirValue(a) || (a.name || "").localeCompare(b.name || ""));
    const nonEmpty = sortedDirs.filter((d) => dirValue(d) > 0);
    const zeroDirs = sortedDirs.filter((d) => dirValue(d) <= 0);
    const chartTotal = nonEmpty.reduce((s, d) => s + dirValue(d), 0);

    const chartItems = nonEmpty.map((d) => ({
      id: d.id,
      dir: d,
      label: d.name || d.id,
      value: dirValue(d),
      sub: `${count(d.file_count || 0, "file")} · ${dirKindText(d)}`,
      storeIds: d.stores || [],
      colors: (d.stores || []).map((sid) => storeMeta.get(sid)?.color || "#626262"),
      clickable: true,
    }));

    const body = el("div", null, "donut-layout");
    const donut = buildInteractiveDonut({
      items: chartItems,
      total: chartTotal,
      defaultTitle: insightsState.metric === "replicated" ? "Replicated total" : "Logical total",
      defaultSub: `${count(filteredDirs.length, "directory")}`,
      onSelect: (it) => {
        if (!it.dir) return;
        insightsState.drillDirId = it.dir.id;
        renderInsights(core);
      },
      storeMeta,
    });

    const list = el("div", null, "insight-list");
    if (!chartItems.length) {
      list.append(el("p", "All directories currently contain 0 B of live data.", "muted"));
    }
    chartItems.forEach((it, idx) => {
      const d = it.dir;
      const row = el("button", null, "insight-row");
      row.type = "button";
      const top = el("div", null, "insight-row-top");
      const title = el("span", null, "insight-row-title");
      title.append(multiSwatch(it.colors), el("span", `#${idx + 1} ${it.label}`, "insight-row-name"));
      if (d.mode === "shared") title.append(badge("Shared"));
      const nums = el("span", null, "insight-row-nums");
      nums.append(el("strong", size(it.value)), el("small", fmtPct(it.value, chartTotal)));
      top.append(title, nums);

      const metaRow = el("div", null, "insight-row-meta");
      const statsText = `${count(d.file_count || 0, "file")} · ${dirKindText(d, true)}${d.state && d.state !== "ok" ? ` · ${titleCase(d.state)}` : ""}`;
      metaRow.append(el("span", statsText), storePills(d.stores, storeMeta));

      row.append(top, multiBar((it.value / chartTotal) * 100, it.colors), metaRow);
      row.addEventListener("mouseenter", () => donut.setActive(it.id));
      row.addEventListener("mouseleave", () => donut.setActive(null));
      row.addEventListener("focus", () => donut.setActive(it.id));
      row.addEventListener("blur", () => donut.setActive(null));
      row.addEventListener("click", () => {
        insightsState.drillDirId = d.id;
        renderInsights(core);
      });
      donut.registerRow(it.id, row);
      list.append(row);
    });

    if (zeroDirs.length) {
      const emptyWrap = el("div", null, "insight-empty-dirs");
      emptyWrap.append(el("span", `Empty directories (${zeroDirs.length})`, "insight-empty-dirs-label"));
      for (const d of zeroDirs) {
        const erow = el("div", null, "insight-empty-row");
        erow.append(el("span", `${d.name || d.id} · 0 B${d.mode === "shared" ? ` · ${dirKindText(d)}${d.state && d.state !== "ok" ? ` · ${titleCase(d.state)}` : ""}` : ""}`), storePills(d.stores, storeMeta));
        emptyWrap.append(erow);
      }
      list.append(emptyWrap);
    }
    body.append(donut.stage, list);
    chartCard.append(body);
  }
  stack.append(chartCard);

  const dirById = new Map(allDirs.map((d) => [d.id, d]));

  // 4. Biggest Items Card (shown when inspecting a specific directory, not on the main Insights page).
  if (drilledDir) {
    const biggestCard = el("div", null, "card");
    const biggestHead = el("div", null, "card-head split");
    const scopeLabel = `in “${drilledDir.name}”`;
    const bigTitleWrap = el("div");
    bigTitleWrap.append(el("h2", "Biggest items"), el("p", `Largest items ${scopeLabel}, colored by assigned stores.`));
    const bigSeg = el("div", null, "insight-seg");
    bigSeg.setAttribute("role", "group");
    bigSeg.setAttribute("aria-label", "Biggest items view");
    for (const [key, label] of [["files", "Largest files"], ["entries", "Top folders & root items"]]) {
      const btn = el("button", label);
      btn.type = "button";
      btn.setAttribute("aria-pressed", String(insightsState.biggestTab === key));
      btn.onclick = () => { insightsState.biggestTab = key; renderInsights(core); };
      bigSeg.append(btn);
    }
    biggestHead.append(bigTitleWrap, bigSeg);
    biggestCard.append(biggestHead);

    const scopeTotalBytes = drilledDir.size_bytes || 0;
    let bigRows = [];
    if (insightsState.biggestTab === "files") {
      bigRows = (drilledDir.largest_files || []).map((f) => ({
        kind: "file",
        label: f.path,
        dirName: drilledDir.name,
        dirId: drilledDir.id,
        bytes: f.size_bytes || 0,
        storeIds: drilledDir.stores || [],
      }));
    } else {
      bigRows = (drilledDir.top_entries || []).map((e) => ({
        kind: e.kind,
        label: e.kind === "folder" ? `${e.name}/` : e.name,
        dirName: drilledDir.name,
        dirId: drilledDir.id,
        bytes: e.size_bytes || 0,
        fileCount: e.file_count || 0,
        storeIds: drilledDir.stores || [],
      })).sort((a, b) => b.bytes - a.bytes || a.label.localeCompare(b.label)).slice(0, 15);
    }

    if (!bigRows.length) {
      biggestCard.append(empty("file", "No files yet", `No live items found ${scopeLabel}.`));
    } else {
      const maxBytes = bigRows[0].bytes || 1;
      const listWrap = el("div", null, "biggest-list");
      bigRows.forEach((item, idx) => {
        const row = el("div", null, "biggest-row");
        row.append(el("span", `#${idx + 1}`, "biggest-rank"));
        const main = el("div", null, "biggest-main");
        const pathNode = el("div", null, `biggest-path${item.kind === "file" ? " is-file" : ""}`);
        pathNode.append(icon(item.kind === "folder" ? "folder" : "file"), el("span", item.label));
        const sub = el("div", null, "biggest-sub");
        sub.append(el("span", item.dirName));
        if (item.kind === "folder") sub.append(el("span", `· ${count(item.fileCount, "file")}`));
        sub.append(storePills(item.storeIds, storeMeta));
        main.append(pathNode, sub);

        const sz = el("div", null, "biggest-size");
        sz.append(el("strong", size(item.bytes)), el("small", fmtPct(item.bytes, scopeTotalBytes)));

        const colors = item.storeIds.map((sid) => storeMeta.get(sid)?.color || "#626262");
        const bar = el("div", null, "biggest-bar");
        const barPct = maxBytes > 0 ? Math.max(1.5, (item.bytes / maxBytes) * 100) : 0;
        const segColors = colors.length ? colors : ["#626262"];
        for (const c of segColors) {
          const seg = el("span", null, "insight-bar-seg");
          seg.style.width = `${barPct / segColors.length}%`;
          seg.style.backgroundColor = c;
          bar.append(seg);
        }
        row.append(main, sz, bar);
        listWrap.append(row);
      });
      biggestCard.append(listWrap);
    }
    stack.append(biggestCard);
  }

  // 5. Store Status & Capacity Cards (single thick clickable bar per store, biggest to smallest).
  const storesSection = el("div", null, "insights-stack");
  const storesHeading = el("div", null, "split");
  const shTitle = el("div");
  shTitle.append(el("h2", "Store status & capacity"), el("p", "Each bar shows total disk capacity, ordered biggest to smallest. Click any section to inspect details.", "muted"));
  storesHeading.append(shTitle);
  storesSection.append(storesHeading);

  function computeBarWidths(segs, targetPct) {
    const positive = segs.filter((seg) => seg.barBytes > 0);
    const out = new Map();
    if (!positive.length || targetPct <= 0) return out;
    const sum = positive.reduce((acc, seg) => acc + seg.barBytes, 0);
    if (sum <= 0) return out;
    const widths = positive.map((seg) => (seg.barBytes / sum) * targetPct);
    const minPct = Math.min(2.6, targetPct / (positive.length * 1.5));
    // A section too thin to see is widened, but on a log scale: each tenfold less data is a
    // fifth of minPct narrower, down to a floor. Small sections stay visible and still keep
    // their order by size (a 66 MB directory is not as wide as a 1.7 GB one).
    const floorPct = minPct * 0.3;
    const bumped = widths.map((w) => w < minPct);
    let deficit = 0;
    for (let i = 0; i < widths.length; i++) {
      if (!bumped[i]) continue;
      const shown = Math.max(floorPct, minPct * (1 + Math.log10(widths[i] / minPct) / 5));
      deficit += shown - widths[i];
      widths[i] = shown;
    }
    if (deficit > 0) {
      let slack = 0;
      for (let i = 0; i < widths.length; i++) {
        if (!bumped[i] && widths[i] > minPct) slack += widths[i] - minPct;
      }
      if (slack > 0) {
        const ratio = Math.min(1, deficit / slack);
        for (let i = 0; i < widths.length; i++) {
          if (!bumped[i] && widths[i] > minPct) widths[i] -= (widths[i] - minPct) * ratio;
        }
      }
    }
    positive.forEach((seg, i) => out.set(seg.id, widths[i]));
    return out;
  }

  function buildStoreBarData(s) {
    const hasDiskCap = Boolean(s.online && Number.isFinite(s.total_bytes) && s.total_bytes > 0);
    const rawDirs = (s.dirs || []).map((d) => ({...d, size_bytes: Math.max(0, d.size_bytes || 0)}));
    const nonEmptyDirs = rawDirs.filter((d) => d.size_bytes > 0).sort((a, b) => b.size_bytes - a.size_bytes || (a.name || "").localeCompare(b.name || ""));
    const emptyDirs = rawDirs.filter((d) => d.size_bytes <= 0).sort((a, b) => (a.name || "").localeCompare(b.name || ""));
    const sumDirBytes = nonEmptyDirs.reduce((acc, d) => acc + d.size_bytes, 0);
    const trashBytes = Math.max(0, s.trash_bytes || 0);

    let total = 0, used = 0, free = 0, avail = 0, liveOnDisk = 0, binOnDisk = 0, otherDisk = 0;
    if (hasDiskCap) {
      total = s.total_bytes;
      used = Math.min(total, Math.max(0, s.used_bytes || 0));
      free = Math.max(0, Number.isFinite(s.free_bytes) ? s.free_bytes : total - used);
      avail = Number.isFinite(s.available_bytes) ? Math.max(0, s.available_bytes) : free;
      liveOnDisk = Math.min(used, s.unique_live_bytes ?? s.live_bytes ?? 0);
      binOnDisk = Math.min(Math.max(0, used - liveOnDisk), trashBytes);
      otherDisk = Math.max(0, used - liveOnDisk - binOnDisk);
    } else {
      liveOnDisk = sumDirBytes;
      binOnDisk = trashBytes;
      used = liveOnDisk + binOnDisk;
      total = used;
    }

    const dirScale = sumDirBytes > 0 && liveOnDisk > 0 ? liveOnDisk / sumDirBytes : 1;
    const maxDirs = 5;
    const tinyThreshold = total > 0 ? total * 0.012 : 0;
    let splitIdx = Math.min(nonEmptyDirs.length, maxDirs);
    for (let i = 3; i < splitIdx; i++) {
      if ((nonEmptyDirs[i].size_bytes * dirScale) < tinyThreshold && (nonEmptyDirs.length - i) >= 2) {
        splitIdx = i;
        break;
      }
    }
    if (nonEmptyDirs.length - splitIdx === 1) splitIdx = nonEmptyDirs.length;
    const shownDirs = nonEmptyDirs.slice(0, splitIdx);
    const restDirs = nonEmptyDirs.slice(splitIdx);

    const usedSegs = shownDirs.map((d) => ({
      id: `dir:${d.id}`,
      kind: "dir",
      label: d.name || d.id,
      bytes: d.size_bytes,
      barBytes: d.size_bytes * dirScale,
      color: dirColor(d),
      dir: d,
      fullDir: dirById.get(d.id) || null,
    }));

    if (restDirs.length > 0) {
      const restBytes = restDirs.reduce((acc, d) => acc + d.size_bytes, 0);
      const restFiles = restDirs.reduce((acc, d) => acc + (d.file_count || 0), 0);
      usedSegs.push({
        id: "rest",
        kind: "rest",
        label: `Rest (${restDirs.length})`,
        bytes: restBytes,
        barBytes: restBytes * dirScale,
        fileCount: restFiles,
        color: REST_GROUP_COLOR,
        children: restDirs,
      });
    }

    if (trashBytes > 0) {
      usedSegs.push({
        id: "bin",
        kind: "bin",
        label: "Recycle bin",
        bytes: trashBytes,
        barBytes: hasDiskCap ? binOnDisk : trashBytes,
        fileCount: s.trash_file_count || 0,
        color: RECYCLE_BIN_COLOR,
      });
    }

    if (hasDiskCap && otherDisk > 0) {
      usedSegs.push({
        id: "other",
        kind: "other",
        label: "Other",
        bytes: otherDisk,
        barBytes: otherDisk,
        color: OTHER_DISK_COLOR,
      });
    }

    usedSegs.sort((a, b) => b.barBytes - a.barBytes || b.bytes - a.bytes || a.label.localeCompare(b.label));

    const freeSeg = hasDiskCap && free > 0 ? {
      id: "free",
      kind: "free",
      label: "Free",
      bytes: free,
      availBytes: avail,
      barBytes: free,
      color: FREE_SPACE_COLOR,
    } : null;

    const emptySegs = emptyDirs.map((d) => ({
      id: `dir:${d.id}`,
      kind: "dir",
      label: d.name || d.id,
      bytes: 0,
      barBytes: 0,
      color: dirColor(d),
      dir: d,
      fullDir: dirById.get(d.id) || null,
    }));

    return {hasDiskCap, total, used, free, avail, usedSegs, freeSeg, emptySegs};
  }

  const cardsGrid = el("div", null, "store-cards-grid");
  for (const s of stores) {
    const meta = storeMeta.get(s.id);
    const card = el("article", null, "card store-insight-card");
    card.style.borderTopColor = meta.color;

    const head = el("div", null, "store-card-head");
    const idBox = el("div", null, "store-card-id");
    const pathText = el("div");
    const titleNode = el("h3", meta.shortName);
    titleNode.title = s.id;
    pathText.append(titleNode);
    if (s.path && s.path !== meta.shortName) {
      const pathNode = el("small", s.path, "store-card-path");
      pathNode.title = `${s.path} (${s.id})`;
      pathText.append(pathNode);
    } else {
      pathText.append(el("small", s.id.slice(0, 12), "store-card-path"));
    }
    idBox.append(storeDot(meta.color), pathText);

    const badges = el("div", null, "store-card-badges");
    if (s.online === true) badges.append(badge("Online", "good"));
    else badges.append(badge(s.reason ? `Offline · ${titleCase(s.reason)}` : "Offline", "error"));
    if (s.online && s.writable === false) badges.append(badge("Read-only", "attention"));
    if (s.shares_filesystem) badges.append(badge("Shared disk", "attention"));
    const isFiltered = insightsState.filterStoreId === s.id;
    const filterBtn = button(isFiltered ? "Showing" : "Filter", () => {
      insightsState.filterStoreId = isFiltered ? null : s.id;
      insightsState.drillDirId = null;
      renderInsights(core);
      window.scrollTo({top: 0, behavior: "smooth"});
    }, {cls: isFiltered ? "primary store-filter-btn" : "store-filter-btn"});
    badges.append(filterBtn);
    head.append(idBox, badges);
    card.append(head);

    const body = el("div", null, "store-card-body");
    const barData = buildStoreBarData(s);
    const {hasDiskCap, total, used, free, usedSegs, freeSeg, emptySegs} = barData;
    const allSegs = [...usedSegs, ...(freeSeg ? [freeSeg] : []), ...emptySegs];
    const segById = new Map(allSegs.map((seg) => [seg.id, seg]));

    if (!s.online) {
      body.append(el("div", `Store is offline${s.reason ? ` (${titleCase(s.reason)})` : ""}. Live disk capacity cannot be read until it is reachable.`, "store-offline-note is-error"));
    } else if (!hasDiskCap) {
      body.append(el("div", "Disk capacity counters unavailable for this store.", "store-offline-note"));
    }

    if (hasDiskCap || allSegs.length > 0) {
      const capBox = el("div", null, "store-cap-box");
      const capHead = el("div", null, "store-cap-head");
      if (hasDiskCap) {
        const usedRatio = used / total;
        const pctTone = usedRatio >= 0.92 ? "error" : usedRatio >= 0.8 ? "attention" : "";
        const hero = el("span", null, "store-cap-hero");
        hero.append(el("strong", fmtPct(used, total), `store-cap-pct ${pctTone}`), el("span", "used", "store-cap-unit"));
        capHead.append(hero, el("span", `${size(used)} / ${size(total)}`, "store-cap-summary"));
      } else {
        const hero = el("span", null, "store-cap-hero");
        hero.append(el("strong", size(used), "store-cap-pct"), el("span", "cataloged", "store-cap-unit"));
        capHead.append(hero, el("span", count((s.dirs || []).length, "directory"), "store-cap-summary"));
      }
      capBox.append(capHead);

      const usedPct = total > 0 ? Math.max(0, Math.min(100, (used / total) * 100)) : 0;
      const barWidths = computeBarWidths(usedSegs, hasDiskCap ? usedPct : 100);
      const segButtons = new Map();
      const chipButtons = new Map();
      const bar = el("div", null, "store-bar");
      bar.setAttribute("role", "group");
      bar.setAttribute("aria-label", hasDiskCap
        ? `${meta.shortName} disk usage: ${fmtPct(used, total)} used (${size(used)} of ${size(total)})`
        : `${meta.shortName} cataloged data: ${size(used)}`);

      const detailBox = el("div", null, "store-seg-detail");
      let selectedId = insightsState.storeSelection[s.id];
      if (selectedId && !segById.has(selectedId)) {
        selectedId = null;
        delete insightsState.storeSelection[s.id];
      }

      function setHover(id) {
        for (const [k, node] of segButtons) node.classList.toggle("is-hover", k === id);
        for (const [k, node] of chipButtons) node.classList.toggle("is-hover", k === id);
      }

      function renderDetail(id) {
        const seg = id ? segById.get(id) : null;
        bar.classList.toggle("has-selection", Boolean(seg));
        for (const [k, node] of segButtons) node.setAttribute("aria-pressed", String(k === id));
        for (const [k, node] of chipButtons) node.setAttribute("aria-pressed", String(k === id));

        if (!seg) {
          detailBox.classList.add("is-empty");
          const dirCount = (s.dirs || []).length;
          const summary = dirCount
            ? `${count(dirCount, "directory")} (${size(s.live_bytes || 0)}) · Click any section in the bar to inspect.`
            : "No OKDisk directories on this store · Click any section in the bar to inspect.";
          detailBox.replaceChildren(el("span", summary));
          return;
        }
        detailBox.classList.remove("is-empty");

        const dHead = el("div", null, "store-seg-detail-head");
        const title = el("span", null, "store-seg-detail-title");
        const swatch = el("span", null, `store-seg-swatch${seg.kind === "free" ? " is-free" : ""}`);
        if (seg.kind !== "free") swatch.style.backgroundColor = seg.color;
        title.append(swatch, el("span", seg.kind === "other" ? "Other disk data" : seg.kind === "free" ? "Free space" : seg.label));

        const nums = el("span", null, "store-seg-detail-nums");
        nums.append(el("strong", size(seg.bytes)));
        if (total > 0) nums.append(el("small", `${fmtPct(seg.bytes, total)}${hasDiskCap ? " of disk" : ""}`));
        dHead.append(title, nums);

        const nodes = [dHead];
        if (seg.kind === "dir") {
          const d = seg.dir;
          const metaRow = el("div", null, "store-seg-detail-meta");
          const sharedPart = d.mode === "shared";
          const infoParts = [count(d.file_count || 0, "file"), sharedPart ? "Shared: the part on this disk" : count(d.replicas, "replica")];
          if (d.state && d.state !== "ok") infoParts.push(titleCase(d.state));
          if (s.unique_live_bytes != null && s.unique_live_bytes < (s.live_bytes || 0)) {
            infoParts.push("deduplicated on disk");
          }
          const infoWrap = el("div", null, "store-seg-detail-info");
          infoWrap.append(el("span", infoParts.join(" · ")));
          const peerIds = (seg.fullDir?.stores || []).filter((peerId) => peerId !== s.id);
          if (peerIds.length) {
            const peers = el("div", null, "store-dir-peers");
            peers.append(el("span", sharedPart ? "Other disks:" : "Also on:"), storePills(peerIds, storeMeta));
            infoWrap.append(peers);
          }
          const inspectBtn = button("Inspect directory", () => {
            insightsState.drillDirId = d.id;
            renderInsights(core);
            window.scrollTo({top: 0, behavior: "smooth"});
          }, {cls: "store-detail-btn"});
          metaRow.append(infoWrap, inspectBtn);
          nodes.push(metaRow);
        } else if (seg.kind === "bin") {
          const metaRow = el("div", null, "store-seg-detail-meta");
          const text = seg.fileCount
            ? `${count(seg.fileCount, "deleted file")} still taking space on this store.`
            : "Deleted items still taking space on this store.";
          const openBin = link("Open Recycle bin", binHome, "trash");
          openBin.classList.add("store-detail-btn");
          metaRow.append(el("span", text), openBin);
          nodes.push(metaRow);
        } else if (seg.kind === "other") {
          const metaRow = el("div", null, "store-seg-detail-meta");
          metaRow.append(el("span", "Files on this filesystem outside OKDisk."));
          nodes.push(metaRow);
        } else if (seg.kind === "free") {
          const metaRow = el("div", null, "store-seg-detail-meta");
          const note = seg.availBytes != null && seg.availBytes < seg.bytes
            ? `${size(seg.availBytes)} available to non-root users · ${size(seg.bytes)} total free.`
            : "Available space remaining on this filesystem.";
          metaRow.append(el("span", note));
          nodes.push(metaRow);
        } else if (seg.kind === "rest") {
          const metaRow = el("div", null, "store-seg-detail-meta");
          metaRow.append(el("span", `${count(seg.children.length, "smaller directory")} · ${count(seg.fileCount, "file")}. Click a directory to inspect.`));
          nodes.push(metaRow);
          const restList = el("div", null, "store-rest-list");
          for (const child of seg.children) {
            const btn = el("button", null, "store-rest-item");
            btn.type = "button";
            const left = el("span", null, "store-rest-left");
            left.append(storeDot(dirColor(child)), el("span", child.name || child.id, "store-rest-name"), el("small", count(child.file_count || 0, "file"), "muted"));
            const right = el("span", size(child.size_bytes || 0), "store-rest-size");
            btn.append(left, right);
            btn.onclick = () => {
              insightsState.drillDirId = child.id;
              renderInsights(core);
              window.scrollTo({top: 0, behavior: "smooth"});
            };
            restList.append(btn);
          }
          nodes.push(restList);
        }
        detailBox.replaceChildren(...nodes);
      }

      function selectSegment(id) {
        selectedId = selectedId === id ? null : id;
        if (selectedId) insightsState.storeSelection[s.id] = selectedId;
        else delete insightsState.storeSelection[s.id];
        renderDetail(selectedId);
      }

      for (const seg of usedSegs) {
        const w = barWidths.get(seg.id);
        if (!w || w <= 0) continue;
        const btn = el("button", null, "store-bar-seg");
        btn.type = "button";
        btn.dataset.segId = seg.id;
        btn.dataset.segKind = seg.kind;
        btn.style.width = `${w}%`;
        btn.style.backgroundColor = seg.color;
        const pctLabel = total > 0 ? ` (${fmtPct(seg.bytes, total)})` : "";
        btn.title = `${seg.label}: ${size(seg.bytes)}${pctLabel}`;
        btn.setAttribute("aria-label", `${seg.label}: ${size(seg.bytes)}${pctLabel}`);
        btn.addEventListener("mouseenter", () => setHover(seg.id));
        btn.addEventListener("mouseleave", () => setHover(null));
        btn.addEventListener("click", () => selectSegment(seg.id));
        bar.append(btn);
        segButtons.set(seg.id, btn);
      }

      if (freeSeg) {
        const btn = el("button", null, "store-bar-seg is-free");
        btn.type = "button";
        btn.dataset.segId = freeSeg.id;
        btn.dataset.segKind = "free";
        const pctLabel = total > 0 ? ` (${fmtPct(freeSeg.bytes, total)})` : "";
        btn.title = `Free: ${size(freeSeg.bytes)}${pctLabel}`;
        btn.setAttribute("aria-label", `Free: ${size(freeSeg.bytes)}${pctLabel}`);
        btn.addEventListener("mouseenter", () => setHover(freeSeg.id));
        btn.addEventListener("mouseleave", () => setHover(null));
        btn.addEventListener("click", () => selectSegment(freeSeg.id));
        bar.append(btn);
        segButtons.set(freeSeg.id, btn);
      }

      if (bar.children.length > 0) capBox.append(bar);

      const legend = el("div", null, "store-bar-legend");
      for (const seg of allSegs) {
        const chip = el("button", null, `store-seg-chip${seg.kind === "free" ? " is-free" : ""}${seg.bytes === 0 ? " is-zero" : ""}`);
        chip.type = "button";
        chip.dataset.segId = seg.id;
        chip.dataset.segKind = seg.kind;
        const sw = el("span", null, `store-seg-swatch${seg.kind === "free" ? " is-free" : ""}`);
        if (seg.kind !== "free") sw.style.backgroundColor = seg.color;
        chip.append(sw, el("span", seg.label, "store-seg-name"), el("span", size(seg.bytes), "store-seg-size"));
        chip.addEventListener("mouseenter", () => setHover(seg.id));
        chip.addEventListener("mouseleave", () => setHover(null));
        chip.addEventListener("click", () => selectSegment(seg.id));
        legend.append(chip);
        chipButtons.set(seg.id, chip);
      }
      if (legend.children.length > 0) capBox.append(legend);

      renderDetail(selectedId);
      capBox.append(detailBox);
      body.append(capBox);
    } else {
      body.append(el("p", "No directories assigned to this store.", "muted store-empty-note"));
    }

    card.append(body);
    cardsGrid.append(card);
  }
  storesSection.append(cardsGrid);
  stack.append(storesSection);
  root.replaceChildren(stack);
}

function refreshInsights() {
  if (insightsRequest) return insightsRequest;
  const container = $("#insights-content");
  container.setAttribute("aria-busy", "true");
  $("#refresh-insights").disabled = true;
  insightsRequest = api("GET", "/api/insights").then((res) => {
    if (res.core_error) {
      throw new Error(res.core_error.message || res.core_error.error || "Insights unavailable.");
    }
    renderInsights(res.core);
  }).catch((error) => {
    fail("#insights-content", "Insights unavailable", error, refreshInsights);
  }).finally(() => {
    container.setAttribute("aria-busy", "false");
    $("#refresh-insights").disabled = false;
    insightsRequest = null;
  });
  return insightsRequest;
}
$("#refresh-insights").onclick = refreshInsights;

// Hash navigation keeps Back/Forward and deep links working without a router dependency.
const loaders = {insights: refreshInsights, stores: refreshStatus, files: () => {}, maintenance: refreshStatus, api: refreshListener, sharing: refreshShare, logs: () => { refreshPoolOps(); return refreshJobs(); }};
function page() {
  const part = location.hash.slice(1).split("/")[0];
  return Object.hasOwn(loaders, part) ? part : "insights";
}
function filesView() { return isBinRoute() ? "bin" : isPoolRoute() ? "shared" : "browse"; }
function currentHeading() { return isBinRoute() ? $("#bin-title") : isPoolRoute() ? $("#pools-title") : $(`#${page()}-title`); }
function route(focus = false) {
  if (location.hash === "#main") { $("#main").focus(); return; }
  const current = page();
  const view = filesView();
  const bin = view === "bin";
  if (!bin) ++binVersion;
  if (view !== "shared") { ++poolVersion; lastForget = null; }
  $$('[data-panel]').forEach((view) => { view.hidden = view.dataset.panel !== current; });
  $$('[data-nav], [data-file-view]').forEach((nav) => {
    const active = nav.dataset.nav ? nav.dataset.nav === current : nav.dataset.fileView === view;
    if (active) nav.setAttribute("aria-current", "page");
    else nav.removeAttribute("aria-current");
  });
  $("#browser").hidden = view !== "browse";
  $("#bin").hidden = !bin;
  $("#pools").hidden = view !== "shared";
  if (current === "files") {
    if (bin) refreshBin();
    else if (view === "shared") refreshPools();
    else fileBrowser.refreshDirs();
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
