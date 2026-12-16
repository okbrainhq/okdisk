// OKDisk Insights pilot UI. Renders GET /api/insights ({"core":…} or {"core_error":…}) with DOM
// APIs and textContent only: no HTML strings are ever parsed.
import {
  OkHttpError,
  createClient,
  createLatest,
  createThemeController,
  safeErrorMessage,
  setButtonState,
  setStatus,
  setText,
} from "./ok/ok.js";

const UNITS = ["B", "KiB", "MiB", "GiB", "TiB", "PiB", "EiB"];
const countFmt = new Intl.NumberFormat("en");

const num = (v) => (typeof v === "number" && Number.isFinite(v) && v >= 0 ? v : 0);
const str = (v) => (typeof v === "string" ? v : "");
const list = (v) => (Array.isArray(v) ? v.filter((x) => x && typeof x === "object") : []);

/** Binary byte size, e.g. 1536 -> "1.5 KiB". */
export function formatBytes(value) {
  let n = num(value);
  let i = 0;
  while (n >= 1024 && i < UNITS.length - 1) {
    n /= 1024;
    i += 1;
  }
  const digits = i === 0 || n >= 100 ? 0 : n >= 10 ? 1 : 2;
  return `${n.toFixed(digits)} ${UNITS[i]}`;
}

export function formatCount(value) {
  return countFmt.format(num(value));
}

/** Classifies the admin envelope: {kind:"core", core} or {kind:"core_error", code, message}. */
export function readEnvelope(data) {
  if (data && typeof data.core === "object" && data.core !== null) {
    return { kind: "core", core: data.core };
  }
  if (data && "core_error" in data) {
    const e = data.core_error && typeof data.core_error === "object" ? data.core_error : {};
    return {
      kind: "core_error",
      code: str(e.error) || "unknown",
      message: str(e.message).slice(0, 300),
    };
  }
  return { kind: "invalid" };
}

function el(tag, { cls, text, attrs } = {}, children = []) {
  const node = document.createElement(tag);
  if (cls) node.className = cls;
  if (text !== undefined) node.textContent = String(text);
  for (const [k, v] of Object.entries(attrs ?? {})) node.setAttribute(k, String(v));
  for (const child of children) if (child) node.append(child);
  return node;
}

function stateTone(state) {
  return state === "ok" ? "ok" : state === "degraded" || state === "in_doubt" ? "warn" : "error";
}

function stateBadge(label, tone) {
  return el("span", { cls: "ins-state", attrs: { "data-ok-tone": tone } }, [
    el("span", { cls: "ok-dot", attrs: { "aria-hidden": "true" } }),
    el("span", { text: label }),
  ]);
}

function pct(part, whole) {
  return whole > 0 ? Math.min(100, Math.max(0, (part / whole) * 100)) : 0;
}

function tile(label, value, sub, tone) {
  const box = el("div", { cls: "ins-tile" });
  if (tone) box.setAttribute("data-ok-tone", tone);
  box.append(el("dt", { cls: "ok-label", text: label }), el("dd", { cls: "ins-tile-value", text: value }));
  if (sub) box.append(el("dd", { cls: "ins-tile-sub", text: sub }));
  return box;
}

function renderTiles(root, core) {
  const s = core.summary && typeof core.summary === "object" ? core.summary : {};
  const stores = num(s.store_count);
  const online = num(s.stores_online);
  root.replaceChildren(
    tile("Live data", formatBytes(s.total_live_bytes), `${formatCount(s.total_live_files)} files`),
    tile("With copies", formatBytes(s.total_replicated_bytes), "all replicas"),
    tile("Directories", formatCount(s.dir_count), ""),
    tile("Stores online", `${formatCount(online)} / ${formatCount(stores)}`, "",
      stores === 0 ? undefined : online === stores ? "ok" : online === 0 ? "error" : "warn"),
    tile("Trash", formatBytes(s.total_trash_bytes), `${formatCount(s.total_trash_files)} files`),
  );
}

function renderStore(s) {
  const online = s.online === true;
  const path = str(s.path) || str(s.id);
  const name = path.split("/").filter(Boolean).pop() || path;
  const head = el("div", { cls: "ins-store-head" }, [
    el("span", { cls: "ins-store-name", text: name }),
    stateBadge(online ? "online" : "offline", online ? "ok" : "error"),
    el("span", { cls: "ins-path ins-store-path ok-mono", text: path, attrs: { title: path } }),
  ]);
  const item = el("li", { cls: "ins-store" }, [head]);
  if (!online) {
    item.append(el("p", { cls: "ins-store-note", text: `Unavailable: ${str(s.reason) || "unknown reason"}` }));
    return item;
  }
  const total = num(s.total_bytes);
  const used = num(s.used_bytes);
  const okdisk = Math.min(num(s.live_bytes), used);
  const other = Math.max(0, used - okdisk);
  const free = num(s.available_bytes);
  const label = `OKDisk data ${formatBytes(okdisk)}, other used ${formatBytes(other)}, ` +
    `${formatBytes(free)} available of ${formatBytes(total)}`;
  const bar = el("div", { cls: "ins-bar", attrs: { role: "img", "aria-label": label, title: label } });
  for (const [cls, part] of [["ins-seg-okdisk", okdisk], ["ins-seg-other", other]]) {
    const seg = el("span", { cls: `ins-seg ${cls}` });
    seg.style.width = `${pct(part, total)}%`;
    if (part > 0) seg.classList.add("ins-seg-nonzero"); // stays visible however small
    bar.append(seg);
  }
  const notes = [
    `OKDisk ${formatBytes(okdisk)}`,
    `${formatCount(s.dir_count)} dirs · ${formatCount(s.file_count)} files`,
    s.shares_filesystem === true ? "shares a filesystem" : "",
    s.writable === false ? "read-only" : "",
  ].filter(Boolean);
  item.append(
    bar,
    el("div", { cls: "ins-store-foot" }, [
      el("span", { cls: "ins-muted", text: notes.join(" · ") }),
      el("span", { cls: "ok-mono", text: `${formatBytes(free)} free of ${formatBytes(total)}` }),
    ]),
  );
  return item;
}

function renderDirs(body, dirs) {
  const max = dirs.reduce((m, d) => Math.max(m, num(d.size_bytes)), 0);
  body.replaceChildren(...dirs.map((d) => {
    const share = el("span", { cls: "ins-share" });
    const fill = el("span", { cls: "ins-share-fill" });
    fill.style.width = `${pct(num(d.size_bytes), max)}%`;
    share.append(fill);
    const state = str(d.state) || "unknown";
    const stores = Array.isArray(d.stores) ? d.stores.length : 0;
    return el("tr", {}, [
      el("th", { cls: "ins-name", text: str(d.name), attrs: { scope: "row" } }),
      el("td", {}, [stateBadge(state.replace(/_/g, " "), stateTone(state))]),
      el("td", { cls: "ins-num ok-mono", text: `${formatCount(d.replicas)}`,
        attrs: { title: `${formatCount(d.stores_online)} of ${formatCount(stores)} stores online` } }),
      el("td", { cls: "ins-num ok-mono", text: formatCount(d.file_count) }),
      el("td", { cls: "ins-num ok-mono", text: formatBytes(d.size_bytes) }),
      el("td", { cls: "ins-share-col", attrs: { "aria-hidden": "true" } }, [share]),
    ]);
  }));
}

function renderFiles(body, files) {
  body.replaceChildren(...files.map((f) => el("tr", {}, [
    el("th", { cls: "ins-path ok-mono", text: str(f.path), attrs: { scope: "row", title: str(f.path) } }),
    el("td", { cls: "ins-name", text: str(f.dir_name) }),
    el("td", { cls: "ins-num ok-mono", text: formatBytes(f.size_bytes) }),
  ])));
}

function showSection(wrap, empty, hasRows) {
  if (wrap) wrap.hidden = !hasRows;
  if (empty) empty.hidden = hasRows;
}

export function mountInsights({ root, fetch: fetchImpl, storage = null } = {}) {
  const $ = (sel) => root.querySelector(sel);
  const ui = {
    status: $("[data-ins-status]"),
    main: $("[data-ins-main]"),
    refresh: $("[data-ins-refresh]"),
    updated: $("[data-ins-updated]"),
    tiles: $("[data-ins-tiles]"),
    stores: $("[data-ins-stores]"),
    storesEmpty: $("[data-ins-stores-empty]"),
    dirs: $("[data-ins-dirs]"),
    dirsWrap: $("[data-ins-dirs-wrap]"),
    dirsEmpty: $("[data-ins-dirs-empty]"),
    dirsCount: $("[data-ins-dirs-count]"),
    files: $("[data-ins-files]"),
    filesWrap: $("[data-ins-files-wrap]"),
    filesEmpty: $("[data-ins-files-empty]"),
    filesCount: $("[data-ins-files-count]"),
  };
  // okdiskd and the pilot refuse API calls without this header (linux/server/admin.go).
  const client = createClient({ fetch: fetchImpl, timeoutMs: 30000, headers: { "X-OKDisk-Admin": "1" } });
  const latest = createLatest();
  const theme = createThemeController({ root, storage, storageKey: "okdisk.insights.theme" });
  theme.bindButtons(root.querySelectorAll("[data-ok-theme-choice]"));
  let lastGood = null;

  function render(core) {
    renderTiles(ui.tiles, core);
    const stores = list(core.stores);
    ui.stores.replaceChildren(...stores.map(renderStore));
    showSection(ui.stores, ui.storesEmpty, stores.length > 0);
    const dirs = list(core.dirs);
    renderDirs(ui.dirs, dirs);
    showSection(ui.dirsWrap, ui.dirsEmpty, dirs.length > 0);
    setText(ui.dirsCount, dirs.length ? formatCount(dirs.length) : "");
    const files = list(core.largest_files);
    renderFiles(ui.files, files);
    showSection(ui.filesWrap, ui.filesEmpty, files.length > 0);
    setText(ui.filesCount, files.length ? `top ${formatCount(files.length)}` : "");
  }

  function fail(text) {
    const stale = lastGood ? ` Showing the result from ${lastGood}.` : "";
    setStatus(ui.status, { tone: "error", text: `${text}${stale}` });
    ui.main.hidden = !lastGood;
  }

  async function refresh() {
    const handle = latest.next();
    ui.main.setAttribute("aria-busy", "true");
    setButtonState(ui.refresh, { loading: true, label: "Refresh", loadingLabel: "Loading…" });
    if (!lastGood) setStatus(ui.status, { tone: "busy", text: "Loading insights…", busy: true });
    try {
      const res = await client.exchange("./api/insights", { signal: handle.signal });
      if (!handle.isCurrent()) return;
      const env = readEnvelope(res.data);
      const at = new Date().toLocaleTimeString();
      if (env.kind === "core") {
        render(env.core);
        lastGood = at;
        ui.main.hidden = false;
        setText(ui.updated, `updated ${at} · ${res.durationMs} ms`);
        if (env.core.initialized === false) {
          setStatus(ui.status, { tone: "warn", text: "The catalog is not initialized yet: register a store first." });
        } else {
          setStatus(ui.status, { tone: "ok", text: "Insights are up to date." });
        }
      } else if (env.kind === "core_error") {
        fail(`okdiskctl insights failed (${env.code})${env.message ? `: ${env.message}` : "."}`);
      } else {
        fail("The server returned an unexpected response.");
      }
    } catch (err) {
      if (err instanceof OkHttpError && err.isAbort()) return;
      if (!handle.isCurrent()) return;
      fail(safeErrorMessage(err, "Unable to load insights."));
    } finally {
      if (handle.isCurrent()) {
        ui.main.removeAttribute("aria-busy");
        setButtonState(ui.refresh, { loading: false, label: "Refresh" });
      }
    }
  }

  ui.refresh.addEventListener("click", () => void refresh());
  return { ready: refresh(), refresh };
}

function browserStorage() {
  try {
    return globalThis.localStorage ?? null;
  } catch {
    return null;
  }
}

if (typeof document !== "undefined" && document.querySelector("[data-ins-app]")) {
  mountInsights({ root: document.documentElement, storage: browserStorage() });
}
