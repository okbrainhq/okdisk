import {
  OkHttpError,
  bindForm,
  createClient,
  createLatest,
  createThemeController,
  safeErrorMessage,
  setButtonState,
  setFieldError,
  setStatus,
  setText,
  utf8ByteLength,
} from "./ok/ok.js";

export const MAX_NAME_BYTES = 80;

/**
 * Validates a raw name input against the /api/hello UTF-8 byte limit.
 * Empty / whitespace-only values are valid and fall back to the server default ("World").
 * @param {string} raw
 */
export function validateName(raw) {
  const value = String(raw ?? "").trim();
  const bytes = utf8ByteLength(value);
  if (bytes > MAX_NAME_BYTES) {
    return {
      ok: false,
      value,
      bytes,
      error: `Name must be ${MAX_NAME_BYTES} UTF-8 bytes or fewer (${bytes} B).`,
    };
  }
  return { ok: true, value, bytes, error: "" };
}

/**
 * Formats an exchange record's payload as readable plain text for the inspector.
 * @param {{ data?: unknown, error?: string | null, kind?: string }} record
 */
export function formatExchangeBody(record) {
  if (!record) return "{}";
  if (record.data !== null && record.data !== undefined) {
    return JSON.stringify(record.data, null, 2);
  }
  if (record.error) {
    return JSON.stringify({ error: record.error, kind: record.kind ?? "error" }, null, 2);
  }
  return "{}";
}

function getSafeBrowserStorage() {
  try {
    return typeof globalThis.localStorage !== "undefined" ? globalThis.localStorage : null;
  } catch {
    return null;
  }
}

/**
 * Mounts the OkCore Hello demo onto a root DOM element.
 * Accepts injected `fetch` and `storage` for deterministic testing.
 *
 * @param {object} options
 * @param {Element} options.root
 * @param {typeof fetch} [options.fetch]
 * @param {Storage | null} [options.storage]
 * @param {string} [options.baseUrl]
 * @param {boolean} [options.autoLoad]
 */
export function mountHelloApp({
  root,
  fetch: fetchImpl,
  storage = getSafeBrowserStorage(),
  baseUrl = "",
  autoLoad = true,
} = {}) {
  if (!root) {
    throw new Error("mountHelloApp requires a root element");
  }

  const form = root.querySelector("[data-hello-form]");
  const input = root.querySelector("[data-hello-input]");
  const submitBtn = root.querySelector("[data-hello-submit]");
  const bytesEl = root.querySelector("[data-hello-bytes]");
  const errorEl = root.querySelector("[data-hello-error]");
  const resultBox = root.querySelector("[data-hello-result-box]");
  const outputEl = root.querySelector("[data-hello-output]");
  const metaEl = root.querySelector("[data-hello-meta]");
  const statusBtn = root.querySelector("[data-hello-status-btn]");
  const statusText = root.querySelector("[data-hello-status-text]");
  const pingBtn = root.querySelector("[data-hello-ping]");
  const inspectSummary = root.querySelector("[data-hello-inspector-summary]");
  const inspectUrl = root.querySelector("[data-hello-inspect-url]");
  const inspectStatus = root.querySelector("[data-hello-inspect-status]");
  const inspectBody = root.querySelector("[data-hello-inspect-body]");
  const themeButtons = root.querySelectorAll("[data-ok-theme-choice]");

  const state = {
    lastExchange: null,
    lastGreeting: null,
    lastStatus: null,
  };

  function renderInspector(record) {
    if (!record || record.kind === "abort") return;
    state.lastExchange = record;

    const statusLabel = record.status !== null ? String(record.status) : record.kind.toUpperCase();
    const timing = `${record.durationMs} ms`;
    const tone = record.ok ? "ok" : "error";

    setText(inspectSummary, `${record.method} ${record.url} · ${statusLabel} (${timing})`);
    setText(inspectUrl, `${record.method} ${record.url}`);
    if (inspectStatus) {
      inspectStatus.setAttribute("data-ok-tone", tone);
      setText(inspectStatus, `${statusLabel} · ${timing}`);
    }
    setText(inspectBody, formatExchangeBody(record));
  }

  const client = createClient({
    baseUrl,
    fetch: fetchImpl,
    onExchange: renderInspector,
  });

  const theme = createThemeController({
    root,
    storage,
    defaultTheme: "ok",
    storageKey: "okcore.hello.theme",
  });
  const unbindThemes = theme.bindButtons(themeButtons);

  const statusLatest = createLatest();

  function updateByteCounter() {
    const check = validateName(input?.value ?? "");
    if (bytesEl) {
      setText(bytesEl, `${check.bytes} / ${MAX_NAME_BYTES} B`);
      const tone = !check.ok ? "error" : check.bytes >= 64 ? "warn" : "idle";
      bytesEl.setAttribute("data-ok-tone", tone);
    }
    if (check.ok) {
      setFieldError(input, errorEl, "");
    } else {
      setFieldError(input, errorEl, check.error);
    }
    return check;
  }

  async function checkStatus() {
    const handle = statusLatest.next();
    if (statusBtn) {
      statusBtn.setAttribute("data-ok-tone", "busy");
    }
    setText(statusText, "checking…");

    try {
      const res = await client.exchange("./api/status", { signal: handle.signal });
      if (!handle.isCurrent()) return null;

      state.lastStatus = res.data;
      const version = typeof res.data?.version === "string" ? res.data.version : "";
      if (res.data?.ok === true) {
        statusBtn?.setAttribute("data-ok-tone", "ok");
        setText(statusText, version ? `online · v${version}` : "online");
      } else {
        statusBtn?.setAttribute("data-ok-tone", "warn");
        setText(statusText, version ? `degraded · v${version}` : "degraded");
      }
      return res.data;
    } catch (err) {
      if (err instanceof OkHttpError && err.isAbort()) return null;
      if (!handle.isCurrent()) return null;

      statusBtn?.setAttribute("data-ok-tone", "error");
      setText(statusText, "offline");
      return null;
    }
  }

  async function runGreeting({ signal, isCurrent }) {
    const check = updateByteCounter();
    if (!check.ok) {
      input?.focus?.();
      return null;
    }

    if (resultBox) {
      resultBox.setAttribute("data-ok-tone", "busy");
    }
    setStatus(outputEl, { tone: "busy", text: "Contacting server…", busy: true });
    setText(metaEl, "…");

    try {
      const query = check.value ? { name: check.value } : undefined;
      const res = await client.exchange("./api/hello", { query, signal });
      if (!isCurrent()) return null;

      const message = typeof res.data?.message === "string" ? res.data.message : "";
      if (!message) {
        throw new OkHttpError({
          kind: "parse",
          status: res.status,
          url: res.url,
          method: res.method,
          durationMs: res.durationMs,
          message: "Server response is missing a greeting message",
        });
      }

      state.lastGreeting = res.data;
      const version = typeof res.data?.version === "string" ? `v${res.data.version}` : "";
      const metaParts = [version, `${res.durationMs} ms`].filter(Boolean);

      resultBox?.setAttribute("data-ok-tone", "ok");
      setStatus(outputEl, { tone: "ok", text: message });
      setText(metaEl, metaParts.join(" · "));
      return res.data;
    } catch (err) {
      if (err instanceof OkHttpError && err.isAbort()) return null;
      if (!isCurrent()) return null;

      const msg = safeErrorMessage(err, "Unable to load greeting");
      const metaParts = [
        err instanceof OkHttpError && err.status !== null ? `HTTP ${err.status}` : "error",
        err instanceof OkHttpError ? `${err.durationMs} ms` : "",
      ].filter(Boolean);

      resultBox?.setAttribute("data-ok-tone", "error");
      setStatus(outputEl, { tone: "error", text: msg });
      setText(metaEl, metaParts.join(" · "));
      return null;
    }
  }

  const formBinding = bindForm(form, {
    cancelPrevious: true,
    validate: () => {
      const check = updateByteCounter();
      if (!check.ok) {
        input?.focus?.();
      }
      return check.ok;
    },
    onBusyChange(busy) {
      setButtonState(submitBtn, {
        loading: busy,
        label: "Greet",
        loadingLabel: "Sending…",
      });
    },
    onSubmit: runGreeting,
  });

  const onInput = () => {
    updateByteCounter();
  };
  const onStatusClick = () => {
    void checkStatus();
  };

  input?.addEventListener("input", onInput);
  statusBtn?.addEventListener("click", onStatusClick);
  pingBtn?.addEventListener("click", onStatusClick);

  updateByteCounter();

  let ready = Promise.resolve();
  if (autoLoad) {
    ready = Promise.all([checkStatus(), formBinding.submit()]).then(() => undefined);
  }

  return {
    ready,
    greet: () => formBinding.submit(),
    checkStatus,
    setTheme: (id) => theme.apply(id),
    getTheme: () => theme.get(),
    getState: () => ({ ...state }),
    destroy() {
      formBinding.destroy();
      statusLatest.abort();
      unbindThemes();
      input?.removeEventListener("input", onInput);
      statusBtn?.removeEventListener("click", onStatusClick);
      pingBtn?.removeEventListener("click", onStatusClick);
    },
  };
}

if (typeof document !== "undefined" && document.querySelector?.("[data-hello-app]")) {
  mountHelloApp({ root: document.documentElement });
}
