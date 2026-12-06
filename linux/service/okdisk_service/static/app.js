"use strict";
// OKDisk admin UI. All data is rendered with textContent (never innerHTML).

let csrf = null;
let lastStatus = null;

const $ = (sel) => document.querySelector(sel);
const $$ = (sel) => Array.from(document.querySelectorAll(sel));

function el(tag, text, cls) {
  const e = document.createElement(tag);
  if (text !== undefined && text !== null) e.textContent = String(text);
  if (cls) e.className = cls;
  return e;
}

async function api(method, path, body) {
  const opts = { method, headers: {}, credentials: "same-origin" };
  if (method !== "GET") opts.headers["X-CSRF-Token"] = csrf || "";
  if (body !== undefined) {
    opts.headers["Content-Type"] = "application/json";
    opts.body = JSON.stringify(body);
  }
  const res = await fetch(path, opts);
  let data = null;
  try { data = await res.json(); } catch (_) { data = null; }
  if (res.status === 401 && path !== "/api/login") { showLogin(); }
  if (!res.ok) {
    const msg = data && (data.message ? `${data.error}: ${data.message}` : data.error) || res.statusText;
    const err = new Error(msg);
    err.data = data;
    throw err;
  }
  return data;
}

function flash(msg, isError) {
  const f = $("#flash");
  f.textContent = msg;
  f.className = "flash " + (isError ? "error" : "ok");
  clearTimeout(flash._t);
  flash._t = setTimeout(() => f.classList.add("hidden"), 8000);
}

function table(rows, columns) {
  if (!Array.isArray(rows) || rows.length === 0) return el("p", "(none)", "muted");
  const cols = columns || Array.from(rows.reduce((s, r) => { Object.keys(r || {}).forEach((k) => s.add(k)); return s; }, new Set()));
  const t = el("table");
  const hr = el("tr");
  cols.forEach((c) => hr.appendChild(el("th", c)));
  t.appendChild(hr);
  rows.forEach((r) => {
    const tr = el("tr");
    cols.forEach((c) => {
      let v = r ? r[c] : "";
      if (v !== null && typeof v === "object") v = JSON.stringify(v);
      const td = el("td", v === undefined ? "" : v);
      if (v === false) td.className = "bad";
      tr.appendChild(td);
    });
    t.appendChild(tr);
  });
  return t;
}

function setChild(sel, node) {
  const c = $(sel);
  c.replaceChildren(node);
}

// ---------- session ----------
function showLogin() {
  $("#login").classList.remove("hidden");
  $("#app").classList.add("hidden");
  $("#logout").classList.add("hidden");
}

function showApp() {
  $("#login").classList.add("hidden");
  $("#app").classList.remove("hidden");
  $("#logout").classList.remove("hidden");
  refreshStatus();
  refreshJobs();
  refreshListener();
  refreshCandidates();
}

async function login(token) {
  try {
    const r = await api("POST", "/api/login", { token });
    csrf = r.csrf;
    $("#login-error").textContent = "";
    showApp();
  } catch (e) {
    $("#login-error").textContent = e.message;
  }
}

// ---------- status ----------
async function refreshStatus() {
  try {
    const s = await api("GET", "/api/status");
    lastStatus = s;
    const svc = s.service || {};
    const info = el("div");
    const lst = svc.listener || {};
    info.appendChild(el("p", `CLI: ${svc.cli} (${svc.cli_available ? "available" : "MISSING"}) — state: ${svc.state}`));
    info.appendChild(el("p", `User API: ${lst.running ? `listening on ${lst.host}:${lst.port}${lst.tls ? " (TLS)" : ""}` : "disabled"}${lst.error ? " — error: " + lst.error : ""}`));
    if (svc.running_job) info.appendChild(el("p", `Running operation: ${svc.running_job}`, "warn"));
    if (s.core_error) info.appendChild(el("p", `Core status error: ${s.core_error.error} ${s.core_error.message || ""}`, "error"));
    setChild("#service-info", info);
    const core = s.core || {};
    setChild("#stores-table", table(core.stores || []));
    setChild("#dirs-table", table(core.dirs || []));
    $("#status-raw").textContent = JSON.stringify(s, null, 2);
    fillSelects(core);
  } catch (e) {
    flash("Status failed: " + e.message, true);
  }
}

function fillSelects(core) {
  $$(".dir-select").forEach((sel) => {
    const cur = sel.value;
    sel.replaceChildren();
    (core.dirs || []).forEach((d) => {
      const o = el("option", `${d.name || ""} (${d.id})`);
      o.value = d.id;
      sel.appendChild(o);
    });
    if (cur) sel.value = cur;
  });
  $$(".store-select").forEach((sel) => {
    const cur = sel.value;
    sel.replaceChildren();
    (core.stores || []).forEach((st) => {
      const o = el("option", `${st.path || ""} (${st.id})${st.online === false ? " [offline]" : ""}`);
      o.value = st.id;
      sel.appendChild(o);
    });
    if (cur) sel.value = cur;
  });
}

// ---------- jobs ----------
const watchers = {};

async function refreshJobs() {
  try {
    const r = await api("GET", "/api/jobs");
    const rows = r.jobs.map((j) => ({
      id: j.id, kind: j.kind, state: j.state,
      started: new Date(j.started_at * 1000).toLocaleString(),
      params: j.params, error: j.error ? j.error.error : "",
    }));
    const t = table(rows, ["id", "kind", "state", "started", "params", "error"]);
    if (t.tagName === "TABLE") {
      Array.from(t.querySelectorAll("tr")).slice(1).forEach((tr, i) => {
        tr.classList.add("clickable");
        tr.addEventListener("click", () => { $("#job-detail").textContent = JSON.stringify(r.jobs[i], null, 2); });
      });
    }
    setChild("#jobs-table", t);
  } catch (e) {
    flash("Jobs failed: " + e.message, true);
  }
}

function watchJob(job, onDone) {
  flash(`Started ${job.kind} (${job.id})`);
  refreshJobs();
  const tick = async () => {
    try {
      const j = await api("GET", "/api/jobs/" + job.id);
      if (j.state === "running") { watchers[job.id] = setTimeout(tick, 1000); return; }
      delete watchers[job.id];
      refreshJobs();
      refreshStatus();
      if (j.state === "succeeded") flash(`${j.kind} finished`);
      else flash(`${j.kind} failed: ${j.error && (j.error.error + " " + (j.error.message || ""))}`, true);
      if (onDone) onDone(j);
    } catch (e) { flash(e.message, true); }
  };
  watchers[job.id] = setTimeout(tick, 500);
}

async function startJob(path, body, onDone) {
  try {
    const job = await api("POST", path, body || {});
    watchJob(job, onDone);
  } catch (e) {
    flash(e.message, true);
  }
}

// ---------- listener / tokens ----------
async function refreshListener() {
  try {
    const r = await api("GET", "/api/listener");
    const f = $("#listener-form");
    const c = r.config;
    f.enabled.checked = !!c.enabled;
    f.host.value = c.host;
    f.port.value = c.port;
    f.tls_cert.value = c.tls_cert || "";
    f.tls_key.value = c.tls_key || "";
    f.max_upload_bytes.value = c.max_upload_bytes;
    f.allowed_hosts.value = (c.allowed_hosts || []).join(", ");
    const s = r.status;
    $("#listener-status").textContent = s.running ? `listening on ${s.host}:${s.port}${s.tls ? " (TLS)" : " (plain HTTP)"}` : "not running" + (s.error ? ` — ${s.error}` : "");
    const t = await api("GET", "/api/tokens");
    const tbl = table(t.tokens, ["id", "name", "created_at"]);
    if (tbl.tagName === "TABLE") {
      Array.from(tbl.querySelectorAll("tr")).slice(1).forEach((tr, i) => {
        const td = el("td");
        const b = el("button", "Revoke", "secondary");
        b.addEventListener("click", async () => {
          if (!confirm(`Revoke token ${t.tokens[i].name}?`)) return;
          try { await api("DELETE", "/api/tokens/" + encodeURIComponent(t.tokens[i].id)); refreshListener(); } catch (e) { flash(e.message, true); }
        });
        td.appendChild(b);
        tr.appendChild(td);
      });
    }
    setChild("#tokens-table", tbl);
  } catch (e) {
    flash("Listener failed: " + e.message, true);
  }
}

// ---------- recovery ----------
async function refreshCandidates() {
  try {
    const r = await api("GET", "/api/recovery/candidates");
    setChild("#candidates-table", table(r.candidates, ["name", "size", "modified"]));
    const sel = $("#candidate-select");
    sel.replaceChildren();
    r.candidates.forEach((c) => { const o = el("option", c.name); o.value = c.name; sel.appendChild(o); });
  } catch (e) {
    flash("Candidates failed: " + e.message, true);
  }
}

// ---------- wiring ----------
function formJSON(form) {
  return Object.fromEntries(new FormData(form).entries());
}

document.addEventListener("DOMContentLoaded", async () => {
  $$("#tabs button").forEach((b) => b.addEventListener("click", () => {
    $$("#tabs button").forEach((x) => x.classList.toggle("active", x === b));
    $$(".panel").forEach((p) => p.classList.toggle("hidden", p.dataset.panel !== b.dataset.tab));
    if (b.dataset.tab === "ops") refreshJobs();
    if (b.dataset.tab === "recovery") refreshCandidates();
    if (b.dataset.tab === "listener") refreshListener();
  }));

  $("#login-form").addEventListener("submit", (ev) => { ev.preventDefault(); login($("#login-token").value); });
  $("#logout").addEventListener("click", async () => { try { await api("POST", "/api/logout"); } catch (_) {} csrf = null; showLogin(); });
  $("#refresh-status").addEventListener("click", refreshStatus);
  $("#refresh-jobs").addEventListener("click", refreshJobs);

  $("#register-form").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    try {
      const r = await api("POST", "/api/stores", formJSON(ev.target));
      $("#enroll-result").textContent = JSON.stringify(r, null, 2);
      flash("Store registered");
      refreshStatus();
    } catch (e) { $("#enroll-result").textContent = JSON.stringify(e.data || e.message, null, 2); flash(e.message, true); }
  });
  $("#mkdir-form").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const f = formJSON(ev.target);
    try {
      const r = await api("POST", "/api/dirs", { name: f.name, replicas: parseInt(f.replicas, 10) });
      $("#enroll-result").textContent = JSON.stringify(r, null, 2);
      flash(`Dir created: ${r.id}`);
      refreshStatus();
    } catch (e) { $("#enroll-result").textContent = JSON.stringify(e.data || e.message, null, 2); flash(e.message, true); }
  });

  $("#check-btn").addEventListener("click", () => startJob("/api/check"));
  $("#repair-form").addEventListener("submit", (ev) => { ev.preventDefault(); startJob("/api/repair", formJSON(ev.target)); });
  $("#rebalance-form").addEventListener("submit", (ev) => {
    ev.preventDefault();
    const f = formJSON(ev.target);
    if (!confirm(`Rebalance ${f.dir}: ${f.old_store} → ${f.new_store}?`)) return;
    startJob("/api/rebalance", f);
  });
  $("#cleanup-plan-btn").addEventListener("click", () => startJob("/api/cleanup/plan", {}, (j) => {
    if (j.state !== "succeeded") return;
    const items = (j.result && j.result.items) || [];
    $("#cleanup-plan").classList.remove("hidden");
    $("#cleanup-plan-id").textContent = j.result.plan_id;
    $("#cleanup-plan-count").textContent = items.length;
    $("#cleanup-plan-items").textContent = JSON.stringify(items, null, 2);
    $("#cleanup-confirm").checked = false;
  }));
  $("#cleanup-apply-btn").addEventListener("click", () => {
    if (!$("#cleanup-confirm").checked) { flash("Tick the review checkbox first", true); return; }
    startJob("/api/cleanup/apply", { plan_id: $("#cleanup-plan-id").textContent, confirm: true },
      () => $("#cleanup-plan").classList.add("hidden"));
  });

  $("#listener-form").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    const f = ev.target;
    const body = {
      enabled: f.enabled.checked,
      host: f.host.value.trim(),
      port: parseInt(f.port.value, 10),
      tls_cert: f.tls_cert.value.trim(),
      tls_key: f.tls_key.value.trim(),
      max_upload_bytes: parseInt(f.max_upload_bytes.value, 10),
      allowed_hosts: f.allowed_hosts.value.split(",").map((s) => s.trim()).filter(Boolean),
    };
    try {
      await api("PUT", "/api/listener", body);
      flash("Listener settings applied");
    } catch (e) { flash("Listener not changed: " + e.message, true); }
    refreshListener();
  });
  $("#token-form").addEventListener("submit", async (ev) => {
    ev.preventDefault();
    try {
      const r = await api("POST", "/api/tokens", formJSON(ev.target));
      $("#new-token").classList.remove("hidden");
      $("#new-token-value").textContent = r.token;
      ev.target.reset();
      refreshListener();
    } catch (e) { flash(e.message, true); }
  });

  $("#rebuild-form").addEventListener("submit", (ev) => {
    ev.preventDefault();
    const paths = ev.target.store_paths.value.split("\n").map((s) => s.trim()).filter(Boolean);
    startJob("/api/recovery/rebuild", { store_paths: paths }, refreshCandidates);
  });
  $("#promote-form").addEventListener("submit", (ev) => {
    ev.preventDefault();
    const f = formJSON(ev.target);
    if (f.confirm !== "PROMOTE") { flash('Type PROMOTE to confirm', true); return; }
    if (!confirm(`Replace the live catalog with ${f.candidate}?`)) return;
    startJob("/api/recovery/promote", { candidate: f.candidate, confirm: f.confirm }, refreshCandidates);
    ev.target.confirm.value = "";
  });
  $("#discard-btn").addEventListener("click", async () => {
    const name = $("#candidate-select").value;
    if (!name || !confirm(`Delete candidate ${name}?`)) return;
    try { await api("POST", "/api/recovery/discard", { candidate: name }); refreshCandidates(); } catch (e) { flash(e.message, true); }
  });

  // Auto-login via #token=... (fragment never reaches the server), then scrub it.
  const m = location.hash.match(/token=([^&]+)/);
  if (m) {
    history.replaceState(null, "", location.pathname);
    await login(decodeURIComponent(m[1]));
    return;
  }
  try {
    const s = await api("GET", "/api/session");
    if (s.authenticated) { csrf = s.csrf; showApp(); } else showLogin();
  } catch (_) { showLogin(); }
});
