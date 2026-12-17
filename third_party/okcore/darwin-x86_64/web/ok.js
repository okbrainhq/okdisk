/**
 * OkCore Web UI Kit — dependency-free vanilla ES module.
 * Provides an injected-fetch JSON client, cancellation helpers, and
 * accessible DOM helpers for forms, buttons, status regions, and themes.
 */

const textEncoder = new TextEncoder();

/** Built-in theme metadata. Consumers can extend with additional theme IDs. */
export const OK_THEMES = Object.freeze({
  ok: Object.freeze({
    id: "ok",
    label: "OK",
    description: "OKDisk / OKPhotos palette (square corners, monospace)",
  }),
  studio: Object.freeze({
    id: "studio",
    label: "Studio",
    description: "BreadMix Studio palette (5px radius, system-ui)",
  }),
});

/** Structured error thrown by the JSON client for HTTP, network, parse, abort, and timeout errors. */
export class OkHttpError extends Error {
  /**
   * @param {object} info
   * @param {"http"|"network"|"parse"|"abort"|"timeout"} info.kind
   * @param {string} info.message
   * @param {number|null} [info.status]
   * @param {string} [info.url]
   * @param {string} [info.method]
   * @param {unknown} [info.body]
   * @param {number} [info.durationMs]
   * @param {unknown} [info.cause]
   */
  constructor({
    kind,
    message,
    status = null,
    url = "",
    method = "GET",
    body = null,
    durationMs = 0,
    cause,
  }) {
    super(message, cause !== undefined ? { cause } : undefined);
    this.name = "OkHttpError";
    this.kind = kind;
    this.status = status;
    this.url = url;
    this.method = method;
    this.body = body;
    this.durationMs = durationMs;
  }

  isAbort() {
    return this.kind === "abort";
  }

  isTimeout() {
    return this.kind === "timeout";
  }
}

/**
 * Returns the exact UTF-8 byte length of a string.
 * @param {string} value
 * @returns {number}
 */
export function utf8ByteLength(value) {
  return textEncoder.encode(String(value ?? "")).length;
}

/**
 * Joins a base URL, path, and optional query parameters without assuming `window.location`.
 * @param {string} baseUrl
 * @param {string} path
 * @param {Record<string, string | number | boolean | null | undefined>} [query]
 * @returns {string}
 */
export function buildUrl(baseUrl, path, query) {
  const base = String(baseUrl ?? "").replace(/\/+$/, "");
  const rawPath = String(path ?? "");

  let full;
  if (!base) {
    full = rawPath;
  } else if (/^https?:\/\//i.test(rawPath)) {
    full = rawPath;
  } else {
    const cleanPath = rawPath.replace(/^\.\//, "").replace(/^\/+/, "");
    full = cleanPath ? `${base}/${cleanPath}` : base;
  }

  if (!query || typeof query !== "object") {
    return full;
  }

  const params = new URLSearchParams();
  for (const [key, val] of Object.entries(query)) {
    if (val !== undefined && val !== null) {
      params.append(key, String(val));
    }
  }
  const qs = params.toString();
  if (!qs) {
    return full;
  }
  return full.includes("?") ? `${full}&${qs}` : `${full}?${qs}`;
}

/**
 * Returns a clean, plain-text error message suitable for user-facing status regions.
 * @param {unknown} error
 * @param {string} [fallback]
 * @returns {string}
 */
export function safeErrorMessage(error, fallback = "Request failed") {
  if (error instanceof OkHttpError) {
    return error.message || fallback;
  }
  if (error instanceof Error && typeof error.message === "string" && error.message.trim()) {
    return error.message.trim().slice(0, 240);
  }
  return fallback;
}

function nowMs() {
  return typeof performance !== "undefined" && typeof performance.now === "function"
    ? performance.now()
    : Date.now();
}

function extractServerError(parsed, status, statusText) {
  if (parsed && typeof parsed === "object" && typeof parsed.error === "string") {
    const clean = parsed.error.trim();
    if (clean) {
      return clean.slice(0, 240);
    }
  }
  const suffix = typeof statusText === "string" && statusText.trim() ? ` ${statusText.trim()}` : "";
  return `HTTP ${status}${suffix}`;
}

function createAbortLink(externalSignal, timeoutMs) {
  const controller = new AbortController();
  let timedOut = false;
  let timer = null;

  const onExternalAbort = () => {
    controller.abort(externalSignal?.reason);
  };

  if (externalSignal) {
    if (externalSignal.aborted) {
      controller.abort(externalSignal.reason);
    } else {
      externalSignal.addEventListener("abort", onExternalAbort, { once: true });
    }
  }

  if (typeof timeoutMs === "number" && timeoutMs > 0) {
    timer = setTimeout(() => {
      timedOut = true;
      controller.abort(new Error("Request timed out"));
    }, timeoutMs);
  }

  return {
    signal: controller.signal,
    didTimeout: () => timedOut,
    cleanup() {
      if (timer !== null) {
        clearTimeout(timer);
        timer = null;
      }
      if (externalSignal) {
        externalSignal.removeEventListener("abort", onExternalAbort);
      }
    },
  };
}

/**
 * Creates a reusable JSON HTTP client with injected fetch, safe error mapping,
 * timeout/AbortSignal cancellation, and optional exchange observation.
 *
 * @param {object} [options]
 * @param {string} [options.baseUrl]
 * @param {typeof fetch} [options.fetch]
 * @param {Record<string, string>} [options.headers]
 * @param {number} [options.timeoutMs]
 * @param {(record: object) => void} [options.onExchange]
 */
export function createClient({
  baseUrl = "",
  fetch: fetchImpl,
  headers: defaultHeaders = {},
  timeoutMs: defaultTimeoutMs = 0,
  onExchange,
} = {}) {
  let seq = 0;

  function emitExchange(record) {
    if (typeof onExchange === "function") {
      try {
        onExchange(record);
      } catch {
        // Observer errors must not break client calls.
      }
    }
  }

  async function exchange(path, options = {}) {
    const method = String(options.method ?? "GET").toUpperCase();
    const url = buildUrl(baseUrl, path, options.query);
    const timeoutMs = options.timeoutMs ?? defaultTimeoutMs;
    const id = ++seq;
    const started = nowMs();

    const fetchFn =
      typeof fetchImpl === "function"
        ? fetchImpl
        : typeof globalThis.fetch === "function"
          ? globalThis.fetch.bind(globalThis)
          : null;

    if (!fetchFn) {
      const err = new OkHttpError({
        kind: "network",
        message: "Fetch API is unavailable",
        url,
        method,
      });
      emitExchange({ id, ok: false, kind: err.kind, status: null, method, url, durationMs: 0, error: err.message, data: null });
      throw err;
    }

    const reqHeaders = {
      Accept: "application/json",
      ...defaultHeaders,
      ...(options.headers ?? {}),
    };

    const init = { method, headers: reqHeaders };
    if (options.body !== undefined) {
      if (typeof options.body === "string") {
        init.body = options.body;
      } else {
        init.body = JSON.stringify(options.body);
        if (!("Content-Type" in reqHeaders) && !("content-type" in reqHeaders)) {
          reqHeaders["Content-Type"] = "application/json";
        }
      }
    }

    const link = createAbortLink(options.signal, timeoutMs);
    init.signal = link.signal;

    function failTransport(cause, status, fallbackMessage) {
      const durationMs = Math.max(0, Math.round(nowMs() - started));
      const isTimeout = link.didTimeout();
      const isAbort = !isTimeout && (link.signal.aborted || cause?.name === "AbortError");
      const kind = isTimeout ? "timeout" : isAbort ? "abort" : "network";
      const message = isTimeout
        ? `Request timed out after ${timeoutMs} ms`
        : isAbort
          ? "Request cancelled"
          : fallbackMessage;

      const err = new OkHttpError({ kind, message, status, url, method, durationMs, cause });
      link.cleanup();
      emitExchange({ id, ok: false, kind, status, method, url, durationMs, error: message, data: null });
      throw err;
    }

    let response;
    try {
      response = await fetchFn(url, init);
    } catch (cause) {
      failTransport(cause, null, "Unable to reach server");
    }

    if (link.signal.aborted) {
      failTransport(link.signal.reason, null, "Request cancelled");
    }

    let rawText = "";
    try {
      rawText = await response.text();
    } catch (cause) {
      failTransport(cause, response.status, "Failed to read response body");
    } finally {
      link.cleanup();
    }

    if (link.signal.aborted) {
      failTransport(link.signal.reason, response.status, "Request cancelled");
    }

    const durationMs = Math.max(0, Math.round(nowMs() - started));
    let parsed = null;
    let parseFailed = false;

    if (rawText.trim() !== "") {
      try {
        parsed = JSON.parse(rawText);
      } catch {
        parseFailed = true;
      }
    }

    if (!response.ok) {
      const message = extractServerError(parsed, response.status, response.statusText);
      const err = new OkHttpError({
        kind: "http",
        message,
        status: response.status,
        url,
        method,
        body: parsed,
        durationMs,
      });
      emitExchange({ id, ok: false, kind: "http", status: response.status, method, url, durationMs, error: message, data: parsed });
      throw err;
    }

    if (parseFailed) {
      const err = new OkHttpError({
        kind: "parse",
        message: "Server returned invalid JSON",
        status: response.status,
        url,
        method,
        durationMs,
      });
      emitExchange({ id, ok: false, kind: "parse", status: response.status, method, url, durationMs, error: err.message, data: null });
      throw err;
    }

    const record = {
      id,
      ok: true,
      kind: "ok",
      status: response.status,
      method,
      url,
      durationMs,
      data: parsed,
      error: null,
    };
    emitExchange(record);
    return record;
  }

  async function request(path, options) {
    const res = await exchange(path, options);
    return res.data;
  }

  return {
    exchange,
    request,
    get(path, options = {}) {
      return request(path, { ...options, method: "GET" });
    },
    post(path, body, options = {}) {
      return request(path, { ...options, method: "POST", body });
    },
  };
}

/**
 * Manages latest-wins cancellation so a newer request automatically aborts the prior in-flight one.
 */
export function createLatest() {
  let active = null;
  let token = 0;

  return {
    next() {
      if (active) {
        active.abort();
      }
      const controller = new AbortController();
      active = controller;
      const myToken = ++token;
      return {
        signal: controller.signal,
        isCurrent() {
          return myToken === token;
        },
        abort() {
          controller.abort();
        },
      };
    },
    abort() {
      token += 1;
      if (active) {
        active.abort();
        active = null;
      }
    },
  };
}

/**
 * Sets plain text on a DOM node safely via `textContent`.
 * @param {{ textContent: string } | null | undefined} el
 * @param {unknown} value
 */
export function setText(el, value) {
  if (!el) return;
  el.textContent = value == null ? "" : String(value);
}

/**
 * Updates an accessible live status region with tone, ARIA live attributes, and plain text.
 * @param {Element | null | undefined} el
 * @param {{ tone?: "idle"|"busy"|"ok"|"warn"|"error", text?: string, busy?: boolean }} [state]
 */
export function setStatus(el, { tone = "idle", text = "", busy = false } = {}) {
  if (!el) return;
  const isError = tone === "error";
  const isBusy = Boolean(busy || tone === "busy");

  el.setAttribute("data-ok-tone", tone);
  el.setAttribute("role", isError ? "alert" : "status");
  el.setAttribute("aria-live", isError ? "assertive" : "polite");
  if (isBusy) {
    el.setAttribute("aria-busy", "true");
  } else {
    el.removeAttribute("aria-busy");
  }
  el.textContent = String(text ?? "");
}

/**
 * Updates button disabled/loading ARIA state and swaps/restores its label cleanly.
 * @param {HTMLButtonElement | null | undefined} btn
 * @param {{ loading?: boolean, disabled?: boolean, label?: string, loadingLabel?: string }} [state]
 */
export function setButtonState(btn, { loading = false, disabled = false, label, loadingLabel } = {}) {
  if (!btn) return;
  const storedLabel = btn.getAttribute("data-ok-label");
  const baseLabel = label ?? storedLabel ?? String(btn.textContent ?? "").trim();

  if (storedLabel === null && baseLabel) {
    btn.setAttribute("data-ok-label", baseLabel);
  } else if (label !== undefined) {
    btn.setAttribute("data-ok-label", label);
  }

  const isDisabled = Boolean(loading || disabled);
  btn.disabled = isDisabled;

  if (isDisabled) {
    btn.setAttribute("aria-disabled", "true");
  } else {
    btn.removeAttribute("aria-disabled");
  }

  if (loading) {
    btn.setAttribute("aria-busy", "true");
    btn.setAttribute("data-ok-state", "loading");
    if (loadingLabel !== undefined) {
      btn.textContent = loadingLabel;
    }
  } else {
    btn.removeAttribute("aria-busy");
    btn.removeAttribute("data-ok-state");
    btn.textContent = baseLabel;
  }
}

/**
 * Sets or clears an accessible validation error for a form input and linked error element.
 * Preserves any other IDs in `aria-describedby`.
 * @param {Element | null | undefined} input
 * @param {Element | null | undefined} errorEl
 * @param {string} [message]
 */
export function setFieldError(input, errorEl, message = "") {
  const clean = String(message ?? "").trim();
  const errorId = errorEl?.getAttribute?.("id") || errorEl?.id || "";

  if (errorEl) {
    errorEl.textContent = clean;
  }
  if (!input) return;

  const existing = (input.getAttribute("aria-describedby") || "")
    .split(/\s+/)
    .filter(Boolean);

  if (clean) {
    input.setAttribute("aria-invalid", "true");
    if (errorId && !existing.includes(errorId)) {
      existing.push(errorId);
      input.setAttribute("aria-describedby", existing.join(" "));
    }
  } else {
    input.removeAttribute("aria-invalid");
    if (errorId && existing.includes(errorId)) {
      const next = existing.filter((id) => id !== errorId);
      if (next.length > 0) {
        input.setAttribute("aria-describedby", next.join(" "));
      } else {
        input.removeAttribute("aria-describedby");
      }
    }
  }
}

/**
 * Binds an HTML form with validation, cancellation (or busy-lock), and lifecycle cleanup.
 * @param {HTMLFormElement} form
 * @param {object} options
 * @param {(ctx: { form: HTMLFormElement, signal: AbortSignal, isCurrent: () => boolean, event: Event | null }) => Promise<unknown> | unknown} options.onSubmit
 * @param {(form: HTMLFormElement) => boolean} [options.validate]
 * @param {(busy: boolean) => void} [options.onBusyChange]
 * @param {boolean} [options.cancelPrevious]
 */
export function bindForm(
  form,
  { onSubmit, validate, onBusyChange, cancelPrevious = true } = {},
) {
  const latest = createLatest();
  let busy = false;
  let destroyed = false;

  function abort() {
    latest.abort();
    if (busy) {
      busy = false;
      onBusyChange?.(false);
    }
  }

  async function run(event = null) {
    if (event && typeof event.preventDefault === "function") {
      event.preventDefault();
    }
    if (destroyed) {
      return undefined;
    }
    if (!cancelPrevious && busy) {
      return undefined;
    }
    if (typeof validate === "function" && !validate(form)) {
      return undefined;
    }

    const handle = latest.next();
    busy = true;
    onBusyChange?.(true);

    if (destroyed || !handle.isCurrent()) {
      return undefined;
    }

    try {
      return await onSubmit({
        form,
        signal: handle.signal,
        isCurrent: handle.isCurrent,
        event,
      });
    } finally {
      if (handle.isCurrent()) {
        busy = false;
        onBusyChange?.(false);
      }
    }
  }

  const listener = (event) => {
    void run(event);
  };

  form.addEventListener("submit", listener);

  return {
    submit: () => run(null),
    abort,
    destroy() {
      destroyed = true;
      form.removeEventListener("submit", listener);
      abort();
    },
  };
}

/**
 * Creates a theme controller managing `data-ok-theme`, optional persistence, and accessible toggle buttons.
 * @param {object} options
 * @param {Element} options.root
 * @param {string[]} [options.themes]
 * @param {string} [options.defaultTheme]
 * @param {{ getItem?: (k: string) => string | null, setItem?: (k: string, v: string) => void } | null} [options.storage]
 * @param {string} [options.storageKey]
 * @param {(theme: string) => void} [options.onChange]
 */
export function createThemeController({
  root,
  themes = Object.keys(OK_THEMES),
  defaultTheme = "ok",
  storage = null,
  storageKey = "ok.theme",
  onChange,
} = {}) {
  const allowed = Array.isArray(themes) && themes.length > 0 ? [...themes] : ["ok"];
  const fallback = allowed.includes(defaultTheme) ? defaultTheme : allowed[0];
  const boundButtons = new Set();

  function readStored() {
    if (!storage || typeof storage.getItem !== "function") return null;
    try {
      const value = storage.getItem(storageKey);
      return allowed.includes(value) ? value : null;
    } catch {
      return null;
    }
  }

  function writeStored(theme) {
    if (!storage || typeof storage.setItem !== "function") return;
    try {
      storage.setItem(storageKey, theme);
    } catch {
      // Ignore storage failures (e.g. sandboxed or private mode).
    }
  }

  const initialAttr = root?.getAttribute?.("data-ok-theme");
  let current = readStored() ?? (allowed.includes(initialAttr) ? initialAttr : fallback);

  function syncButtons() {
    for (const btn of boundButtons) {
      const choice = btn.getAttribute("data-ok-theme-choice");
      if (choice) {
        btn.setAttribute("aria-pressed", String(choice === current));
      } else {
        btn.setAttribute("aria-pressed", String(current !== fallback));
      }
    }
  }

  function apply(theme, { persist = true } = {}) {
    const next = allowed.includes(theme) ? theme : fallback;
    current = next;
    root?.setAttribute?.("data-ok-theme", next);
    if (persist) {
      writeStored(next);
    }
    syncButtons();
    onChange?.(next);
    return next;
  }

  function toggle() {
    const idx = allowed.indexOf(current);
    const next = allowed[(idx + 1) % allowed.length];
    return apply(next);
  }

  function bindButtons(buttons) {
    const cleanups = [];
    for (const btn of buttons ?? []) {
      if (!btn) continue;
      boundButtons.add(btn);
      const onClick = () => {
        const choice = btn.getAttribute("data-ok-theme-choice");
        if (choice) {
          apply(choice);
        } else {
          toggle();
        }
      };
      btn.addEventListener("click", onClick);
      cleanups.push(() => {
        btn.removeEventListener("click", onClick);
        boundButtons.delete(btn);
      });
    }
    syncButtons();
    return () => {
      for (const off of cleanups) off();
    };
  }

  apply(current, { persist: false });

  return {
    get: () => current,
    apply,
    toggle,
    bindButtons,
    themes: () => [...allowed],
  };
}
