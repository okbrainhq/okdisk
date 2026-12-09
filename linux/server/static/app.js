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
    throw error;
  }
  return data;
}
const action = initActions(currentHeading);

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
  if (svc.share?.error) flags.push(`Network share: ${svc.share.error}`);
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
  if (core?.purged_dirs?.length) {
    const inventory = el("details", null, "card disclosure");
    inventory.append(el("summary", `Permanently deleted directory histories (${core.purged_dirs.length})`),
      table("Deleted directory histories", [["Directory"], ["Assigned stores"], ["State", "state-col"]], core.purged_dirs.map((d) => [
        entryLabel("folder", d.name || d.id, d.id),
        d.stores.map((id) => stores?.find((store) => store.id === id)?.path || id).join(" · "),
        titleCase(d.state),
      ])));
    $("#status-snapshot").append(inventory);
  }
  const facts = $("#service-info");
  facts.replaceChildren();
  for (const [key, value] of [["CLI", svc.cli], ["State", svc.state], ["Service directory", svc.service_dir], ["Catalog ID", core?.catalog_id], ["Catalog kind", core?.kind], ["User API", apiLabel], ["Network share", svc.share?.running ? address(svc.share.host, svc.share.port) : svc.share?.error || "Disabled"]]) {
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
function renderStores(stores, error) {
  if (!stores) return fail("#stores-table", "Store inventory unavailable", new Error(error?.message || "The service did not return a store list."), refreshStatus);
  if (!stores.length) return render("#stores-table", empty("drive", "No stores registered", "Use Register store to add a mounted disk or folder."));
  render("#stores-table", table("Registered stores", [["Store path"], ["Availability", "state-col"], ["Action", "row-actions"]], stores.map((s) => {
    const label = s.path || s.id;
    const remove = button("Remove", () => action({
      title: "Remove store?", description: `Remove “${label}” from this catalog? Files on the disk will not be erased.`,
      submit: "Remove store", danger: true,
      run: () => api("POST", "/api/stores/remove", {id: s.id, confirm: true}),
      done: async () => {
        cleanupPlan = null;
        $("#cleanup-plan").hidden = true;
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
      s.online === true ? badge("Online", "good") : s.online === false ? badge("Offline", "attention") : badge("Unknown"),
      remove,
    ];
  })));
}
function fillSelects(core) {
  const active = (core.dirs || []).map((d) => [d.id, `${d.name || d.id}${d.state && d.state !== "ok" ? ` · ${titleCase(d.state)}` : ""}`]);
  const archived = [
    ...(core.trashed_dirs || []).map((d) => [d.id, `${d.name || d.id} · In Recycle Bin`]),
    ...(core.purged_dirs || []).map((d) => [d.id, `${d.name || d.id} · Deleted history (${d.id.slice(0, 8)})`]),
  ];
  const repair = [...active, ...archived];
  const stores = (core.stores || []).map((s) => [s.id, `${s.path || s.id}${s.online === false ? " · Offline" : ""}`]);
  selectOptions($("#repair-form .dir-select"), repair, repair.length ? "Select directory" : "No directories available");
  selectOptions($("#rebalance-form .dir-select"), active, active.length ? "Select directory" : "No active directories available");
  $$(".store-select").forEach((select) => selectOptions(select, stores, stores.length ? "Select store" : "No stores available"));
  $("#repair-form button").disabled = !repair.length;
  $("#rebalance-form button").disabled = !active.length || stores.length < 2;
}
$("#refresh-status").onclick = refreshStatus;
$("#refresh-stores").onclick = refreshStatus;
$("#register-store").onclick = () => action({
  title: "Register store", description: "Enter the absolute path to a mounted disk or folder.", submit: "Register store",
  fields: [field("Store path", "path", {placeholder: "/mnt/replica-a"})],
  run: ({path}) => api("POST", "/api/stores", {path: path.trim()}),
  done: () => { flash("Store registered."); refreshStatus(); },
});

const fileBrowser = createFileBrowser({
  api: (method, suffix, body, options) => api(method, `/admin/files/v1/dirs${suffix}`, body, options),
  action, recycleBin: true,
});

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
function binRestore(item, label) {
  const folder = item.kind !== "file";
  const restore = button(folder ? "Restore folder" : "Restore", () => action({
    title: folder ? "Restore folder?" : "Restore item?",
    description: `Restore “${label}”${folder ? " and its contents" : ""} to its original location.`,
    submit: folder ? "Restore folder" : "Restore item",
    run: () => api("POST", "/admin/bin/restore", {id: item.id}),
    done: () => {
      flash("Item restored.");
      if (!isBinRoute()) return;
      if (location.hash.startsWith(`${binHref(item.id)}/`) || location.hash === binHref(item.id)) {
        history.replaceState(null, "", binHome);
        route();
        currentHeading().focus({preventScroll: true});
      } else refreshBin();
    },
  }));
  restore.setAttribute("aria-label", `Restore ${label}`);
  return restore;
}
function binSnapshot(item) {
  const dir = item.dir_name || item.dir;
  const version = item.deleted_generation ? `Generation ${item.deleted_generation}` : `Bin ID ${item.id.slice(0, 8)}`;
  return [dir, item.deleted_at && `Deleted ${stamp(item.deleted_at)}`, version].filter(Boolean).join(" · ");
}

function binActions(item, label) {
  const buttons = el("div", null, "actions");
  const remove = button("Delete permanently", () => action({
    title: "Delete permanently?",
    description: `Permanently delete “${label}”${item.kind === "dir" ? " and all its contents, including items deleted separately from it" : item.kind === "folder" ? " and its contents" : ""}? ${binSnapshot(item)}. This cannot be undone.`,
    submit: "Delete permanently", danger: true,
    run: () => deleteFromBin("purge", {id: item.id}),
    done: () => {
      flash("Item permanently deleted.");
      if (!isBinRoute()) return;
      if (location.hash === binHref(item.id) || location.hash.startsWith(`${binHref(item.id)}/`)) {
        history.replaceState(null, "", binHome);
        route();
        currentHeading()?.focus({preventScroll: true});
      } else refreshBin();
    },
  }), {cls: "destructive"});
  remove.setAttribute("aria-label", `Delete permanently: ${label}`);
  remove.disabled = item.latest_unknown === true;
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
    $("#cleanup-plan").hidden = true;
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
        return [binEntry(folder ? "folder" : "file", label, binSnapshot(item), folder ? binHref(item.id) : null), binActions(item, label)];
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
      flash(`Settings were not changed: ${error.message}`, true);
    }
  });
};

// Network share (WebDAV): the address it is served on and whether changes are allowed.
const shareForm = $("#share-form");
const shareFields = shareForm.querySelector("fieldset");
let shareConfig, sharePending = false;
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
  const details = status.running ? `http://${endpoint}/ · ${status.writable ? "read-write" : "read-only"}` : "The share is not running.";
  $("#share-status").textContent = `${details}${status.error ? ` · ${status.error}` : ""}`;
  const badge = $("#share-badge");
  badge.hidden = false;
  badge.textContent = status.running ? "Serving" : config.enabled ? "Not running" : "Disabled";
  badge.className = `badge ${status.running ? "good" : config.enabled ? "attention" : ""}`;
  $("#share-macos").textContent = `http://${endpoint}/`;
  $("#share-gvfs").textContent = `gvfs-mount dav://${endpoint}/`;
  $("#share-davfs").textContent = `mount -t davfs http://${endpoint}/ /mnt/okdisk`;
  $("#share-mount").hidden = false;
}
async function shareTask(run) {
  if (sharePending) return;
  sharePending = true;
  const refresh = $("#refresh-share");
  const focused = document.activeElement;
  refresh.disabled = true;
  shareFields.disabled = true;
  try { await run(); }
  finally {
    sharePending = false;
    refresh.disabled = false;
    shareFields.disabled = !shareConfig;
    if (page() === "sharing" && document.activeElement === document.body &&
        (focused === refresh || shareFields.contains(focused))) focused.focus();
  }
}
async function loadShare() {
  try { renderShare(await api("GET", "/api/share")); }
  catch (error) {
    $("#share-status").textContent = `Could not load share settings: ${error.message}`;
    $("#share-badge").hidden = true;
    $("#share-mount").hidden = true;
  }
}
function refreshShare() { return shareTask(loadShare); }
$("#refresh-share").onclick = refreshShare;
shareForm.onsubmit = (event) => {
  event.preventDefault();
  const data = formData(shareForm);
  const config = {enabled: data.enabled === "on", writable: data.writable === "on",
    host: data.host.trim(), port: Number(data.port), backend: "native"};
  shareTask(async () => {
    try {
      renderShare(await api("PUT", "/api/share", config));
      flash("Share settings saved.");
    } catch (error) {
      flash(`Could not confirm the share save: ${error.message}`, true);
      await loadShare();
    }
    refreshStatus();
  });
};

// Hash navigation keeps Back/Forward and deep links working without a router dependency.
const loaders = {status: refreshStatus, stores: refreshStatus, files: () => {}, maintenance: refreshStatus, api: refreshListener, sharing: refreshShare, logs: refreshJobs};
function page() {
  const part = location.hash.slice(1).split("/")[0];
  return Object.hasOwn(loaders, part) ? part : "status";
}
function currentHeading() { return isBinRoute() ? $("#bin-title") : $(`#${page()}-title`); }
function route(focus = false) {
  if (location.hash === "#main") { $("#main").focus(); return; }
  const current = page();
  const bin = isBinRoute();
  if (!bin) ++binVersion;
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
