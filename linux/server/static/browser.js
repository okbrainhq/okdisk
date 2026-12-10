"use strict";
// UI primitives, dialogs, and the file browser used by both consoles.
const OKDiskWeb = (() => {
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
    pie: "M21.2 15.9A10 10 0 1 1 8.1 2.8M22 12A10 10 0 0 0 12 2v10z",
    "arrow-left": "M19 12H5m7 7-7-7 7-7",
    "arrow-up": "M12 19V5m-6 6 6-6 6 6",
    "arrow-down": "M12 5v14m-6-6 6 6 6-6",
    shield: "M12 3 5 6v6c0 5 3.5 8 7 9 3.5-1 7-4 7-9V6z",
    x: "M6 6l12 12M18 6 6 18",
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
      "stroke-width": "1.85", "stroke-linecap": "square", "stroke-linejoin": "miter", "aria-hidden": "true", focusable: "false"})) {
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
  function count(n, noun) {
    if (n === 1) return `${n} ${noun}`;
    if (/[^aeiou]y$/i.test(noun)) return `${n} ${noun.slice(0, -1)}ies`;
    if (/(?:s|x|z|ch|sh)$/i.test(noun)) return `${n} ${noun}es`;
    return `${n} ${noun}s`;
  }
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
  function initActions(currentHeading) {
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
      // A control a dialog disabled itself (a store that is offline) stays disabled afterwards.
      const controls = [...event.currentTarget.elements].filter((control) => !control.disabled);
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
    return action;
  }

  function entryLabel(glyph, label, detail) {
    const wrap = el("div", null, `entry ${glyph}`);
    const text = el("div", null, "entry-label");
    text.append(el("span", label));
    if (detail) text.append(el("small", detail));
    wrap.append(icon(glyph), text);
    return wrap;
  }
  function selectOptions(select, options, placeholder, auto = false) {
    const old = select.value;
    select.replaceChildren(...(!auto || !options.length ? [Object.assign(el("option", placeholder), {value: ""})] : []),
      ...options.map(([value, name]) => Object.assign(el("option", name), {value})));
    if (options.some(([value]) => String(value) === old)) select.value = old;
  }

  // Shared file browser. Only the host adapter knows the request origin and headers.
  // newDirectory(created) lets the host replace the "New directory" dialog; sharedHref(dir) links a
  // shared directory to the host's page about it. Both are optional.
  function createFileBrowser({api, action, recycleBin = false, showHealth = false, newDirectory = null, sharedHref = null}) {
    const browser = {dirs: [], dir: null, path: "", entries: [], listVersion: 0, folderVersion: 0};
    const dirURL = (id) => `/${encodeURIComponent(id)}`;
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
    // A shared directory (mode "shared") spreads its files over several stores. A file on a store
    // that is away can only be listed. A folder with a part on such a store cannot be renamed, but
    // it can be deleted: that part follows when the store returns.
    const sharedDir = () => browser.dir?.mode === "shared";
    const dirOption = (d) => [d.name || d.id, d.mode === "shared" && "Shared", d.mode === "shared" && Number.isFinite(d.members) && count(d.members, "disk"),
      d.mode === "shared" && d.state && d.state !== "ok" && titleCase(d.state)].filter(Boolean).join(" · ");
    // What kind of directory is open: nothing for a plain one, so its bar looks as it always did.
    function dirBadges() {
      const node = $("#dir-badges");
      if (!node) return;
      node.replaceChildren();
      node.hidden = !sharedDir();
      if (!sharedDir()) return;
      const {members, state} = browser.dir;
      node.append(badge("Shared"));
      if (Number.isFinite(members)) node.append(badge(count(members, "disk")));
      if (state && state !== "ok") node.append(badge(titleCase(state), "attention"));
      const href = sharedHref?.(browser.dir);
      if (href) node.append(Object.assign(el("a", "Details"), {href}));
    }
    function setFileActions(disabled) {
      for (const sel of ["#new-folder", "#new-file", "#upload"]) $(sel).disabled = disabled;
    }
    async function refreshDirs(preferred, reset = false) {
      const version = ++browser.listVersion;
      if (reset) { browser.dir = null; browser.path = ""; }
      const folderVersion = ++browser.folderVersion;
      $("#file-controls").hidden = true;
      fileListState(true, "Loading directories…");
      try {
        const result = await api("GET", "");
        if (version !== browser.listVersion) return;
        browser.dirs = result.dirs;
        const next = browser.dirs.find((d) => String(d.id) === String(preferred ?? browser.wanted ?? browser.dir?.id)) || browser.dirs[0];
        browser.wanted = null;
        if (!next) {
          browser.dir = null;
          browser.path = "";
          render("#file-entries", empty("folder", "No directories yet", "Create a directory before adding folders or files."));
          return;
        }
        if (next.id !== browser.dir?.id) browser.path = "";
        browser.dir = next;
        const select = $("#file-dir");
        selectOptions(select, browser.dirs.map((d) => [d.id, dirOption(d)]), "Select directory", true);
        select.value = next.id;
        dirBadges();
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
        if (showHealth && (result.latest_unknown || result.degraded)) {
          const warning = el("p", "The server reports that this listing may be degraded or not the latest.", "inset attention");
          warning.setAttribute("role", "status");
          $("#file-entries").prepend(warning);
        }
        if (result.mode === "shared") {
          const away = (result.unavailable_members || []).length;
          const note = el("p", away
            ? `Shared directory. ${away === 1 ? "One disk is" : `${away} disks are`} offline: files on ${away === 1 ? "it" : "them"} are listed but cannot be opened or changed until ${away === 1 ? "it returns" : "they return"}. New files go to the other disks.`
            : "Shared directory: each file has one copy, on one disk. A disk that dies takes its files with it.", `inset ${away ? "attention" : "muted"}`);
          note.setAttribute("role", "status");
          $("#file-entries").prepend(note);
        }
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
        const offline = entry.available === false;
        // Only a shared directory reports "available": false, for what lives on a disk that is away.
        const away = offline ? "Unavailable: its disk is offline" : null;
        let label = folder ? button(entry.name, () => browse(path, true), {glyph: "folder", cls: "text-button entry folder"}) : entryLabel("file", entry.name, away);
        if (offline && folder) {
          const wrap = el("div", null, "entry-stack");
          wrap.append(label, el("small", away));
          label = wrap;
        }
        if (offline) label.classList.add("is-unavailable");
        const actions = el("div", null, "actions");
        if (folder) { if (!(sharedDir() && offline)) actions.append(rowAction(`Rename ${entry.name}`, "edit", () => renameFolder(id, entry, path))); }
        else if (!offline) actions.append(rowAction(`Download ${entry.name}`, "download", (node) => downloadFile(id, path, entry.name, node)));
        if (browser.dirs.length > 1 && !offline) actions.append(rowAction(`Move ${entry.name} to another directory`, "swap", () => transferEntry(id, entry, path)));
        if (!sharedDir() || folder || !offline) actions.append(rowAction(`Delete ${entry.name}`, "trash", () => deleteEntry(id, entry, path), true));
        return [label, folder ? "—" : size(entry.size), actions];
      })));
    }
    $("#file-dir").onchange = (event) => {
      browser.dir = browser.dirs.find((d) => String(d.id) === event.target.value);
      dirBadges();
      browse("");
    };
    $("#refresh-files").onclick = () => browse(browser.path);
    const created = (result) => refreshDirs(result?.id ?? result?.dir?.id);
    $("#add-dir").onclick = () => newDirectory ? newDirectory(created) : action({
      title: "New directory", description: "Create a top-level directory and choose how many copies it should keep.", submit: "Create directory",
      fields: [field("Directory name", "name", {placeholder: "Projects"}), field("Replicas", "replicas", {type: "number", min: 1, max: 64, step: 1, value: 2})],
      run: ({name, replicas}) => api("POST", "", {name: childName(name), replicas: Number(replicas)}),
      done: (result) => { flash("Directory created."); created(result); },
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
      const shared = sharedDir();
      action({title: "Delete directory?", description: shared
        ? `“${name}” disappears from Files, the API and the network share at once and goes to the Recycle bin, where it can be restored or deleted permanently. The part on a disk that is offline is cleared when that disk returns.`
        : `This removes “${name}” and its contents from the file browser.`, submit: "Delete directory", danger: true,
        run: () => api("DELETE", dirURL(id)), done: () => { flash(shared ? "Shared directory moved to the Recycle bin." : "Directory deleted."); refreshDirs(); },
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
    // Move or copy to another top-level directory: the server copies each file, reads the copy
    // back and only then removes the original, so nothing passes through the browser. This is how
    // picks go from a shared directory to a replicated one.
    function transferEntry(id, entry, path) {
      const parent = browser.path;
      const select = Object.assign(el("select"), {name: "to_dir", required: true});
      selectOptions(select, browser.dirs.filter((d) => d.id !== id).map((d) => [d.id, dirOption(d)]), "Select directory", true);
      const target = el("label", "Destination directory");
      target.append(select);
      const keep = el("label", null, "check");
      keep.append(Object.assign(el("input"), {name: "copy", type: "checkbox"}), " Keep the original (copy instead of move)");
      action({title: "Move to another directory", description: `Send “${entry.name}” to another directory. The copy is verified before the original is removed; an item with the same name and other content is never replaced.`,
        submit: "Move", progress: "Transferring…",
        fields: [target, field("Path in that directory", "new_path", {value: path}), keep],
        run: (data) => api("POST", `${dirURL(id)}/transfer`, {path, to_dir: data.to_dir, new_path: withoutSlashes(data.new_path), copy: data.copy === "on"}),
        done: (result) => { flash(result?.operation === "copy" ? "Copied to the other directory." : "Moved to the other directory."); browse(parent, true); },
      });
    }
    function deleteEntry(id, entry, path) {
      const parent = browser.path;
      const folder = entry.kind === "folder";
      action({title: folder ? "Delete folder?" : "Delete file?", description: `Remove “${entry.name}”${folder ? " and its contents" : ""}.${recycleBin ? " Check the Recycle bin to restore deleted items." : ""}`, submit: folder ? "Delete folder" : "Delete file", danger: true,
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
    // prefer(id) names the directory the next listing should open (a link from another page).
    return {refreshDirs, childName, prefer: (id) => { browser.wanted = id; }, directories: () => [...browser.dirs]};
  }

  return {$, $$, el, icon, button, link, badge, titleCase, count, size, stamp, render, empty, fail, table,
    flash, formData, field, initActions, entryLabel, selectOptions, createFileBrowser};
})();
