#!/usr/bin/env node
// Offline Linux loopback (127.0.0.1) C vs Go HTTP benchmark and preflight tool.
// Node built-ins only: node:http, no fetch, no redirects, new connection per request.

import fs from "node:fs";
import http from "node:http";
import process from "node:process";
import { parseArgs } from "node:util";

const HOST = "127.0.0.1";
const UTF8 = new TextDecoder("utf-8", { fatal: true });
const VOLATILE_KEYS = ["used_bytes", "free_bytes", "available_bytes"];
const LIMITATIONS = [
  "New TCP/HTTP connection per request (agent: false, Connection: close) for both servers; does not measure Go keep-alive or pooling.",
  "Preflight checks only listed 127.0.0.1 GET paths (allowing named volatile non-negative integer JSON fields to differ); never claims general parity.",
];
const USAGE = "Usage: node ok-compare.mjs --c PORT --go PORT --paths FILE [--rounds 6] [--requests 100] [--concurrency 1,4] [--ignore-keys used_bytes,free_bytes,available_bytes] [--disk-admin]\n";

const isNonNegInt = (v) => typeof v === "number" && Number.isSafeInteger(v) && v >= 0;
const r4 = (n) => (Number.isFinite(n) ? Math.round(n * 1e4) / 1e4 : null);
const ratio = (a, b) => (Number.isFinite(a) && Number.isFinite(b) && b !== 0 ? r4(a / b) : null);

function intOpt(raw, name, min, max, fallback) {
  if (raw === undefined && fallback !== undefined) return fallback;
  const n = typeof raw === "string" && /^\d+$/.test(raw) ? Number(raw) : NaN;
  if (!Number.isSafeInteger(n) || n < min || n > max) throw new Error(`${name} must be an integer in ${min}..${max}`);
  return n;
}

function readOpts(argv) {
  const keys = ["c", "go", "paths", "rounds", "requests", "concurrency", "ignore-keys", "timeout-ms", "max-bytes", "max-total-ms"];
  const options = { ...Object.fromEntries(keys.map((k) => [k, { type: "string" }])), help: { type: "boolean", short: "h" }, "disk-admin": { type: "boolean" } };
  const v = parseArgs({ args: argv, options, strict: true, allowPositionals: false }).values;
  if (v.help) return { help: true };
  if (!v.paths) throw new Error("missing required option --paths");

  const concurrency = v.concurrency === undefined
    ? [1, 4]
    : v.concurrency.split(",").map((x) => intOpt(x, "--concurrency", 1, 256));
  if (!concurrency.length || concurrency.length > 16 || new Set(concurrency).size !== concurrency.length) {
    throw new Error("--concurrency must be 1..16 unique positive integers");
  }
  const ignoreKeys = v["ignore-keys"] === undefined
    ? [...VOLATILE_KEYS]
    : v["ignore-keys"] === "" ? [] : v["ignore-keys"].split(",");
  if (ignoreKeys.length > 256 || ignoreKeys.some((k) => !k)) {
    throw new Error("--ignore-keys must be comma-separated non-empty names or empty");
  }
  const rounds = intOpt(v.rounds, "--rounds", 1, 1000, 6);
  const requests = intOpt(v.requests, "--requests", 1, 100_000, 100);
  if (rounds * requests * concurrency.length > 200_000) throw new Error("total timed requests per server exceeds 200000");
  return {
    cPort: intOpt(v.c, "--c", 1, 65535), goPort: intOpt(v.go, "--go", 1, 65535),
    pathsFile: v.paths, rounds, requests, concurrency, ignoreKeys: [...new Set(ignoreKeys)],
    timeoutMs: intOpt(v["timeout-ms"], "--timeout-ms", 50, 60_000, 5000),
    maxBytes: intOpt(v["max-bytes"], "--max-bytes", 1, 64 * 1024 * 1024, 16 * 1024 * 1024),
    maxTotalMs: intOpt(v["max-total-ms"], "--max-total-ms", 500, 3_600_000, 300_000),
    diskAdmin: v["disk-admin"] === true,
  };
}

function loadPaths(filePath) {
  const st = fs.statSync(filePath);
  if (!st.isFile() || st.size > 1024 * 1024) throw new Error("--paths must be a regular file <= 1 MiB");
  const buf = fs.readFileSync(filePath);
  if (buf.includes(0)) throw new Error("--paths contains NUL byte");
  const text = UTF8.decode(buf);
  const body = text.endsWith("\n") ? text.slice(0, -1) : text;
  const lines = body ? body.split("\n") : [];
  if (!lines.length || lines.length > 10_000) throw new Error("--paths must have 1..10000 lines");
  const bad = lines.findIndex((p) => !/^\/(?!\/)[\x21-\x22\x24-\x7e]{0,2047}$/.test(p));
  if (bad !== -1) throw new Error(`--paths line ${bad + 1}: invalid literal absolute path`);
  return lines;
}

function parseContentType(raw) {
  if (typeof raw !== "string") return null;
  const [head, ...rest] = raw.split(";");
  const media = head.trim().toLowerCase();
  if (!/^[a-z0-9!#$&^_.+-]+\/[a-z0-9!#$&^_.+-]+$/.test(media)) return null;
  const params = rest.map((x) => x.trim()).filter(Boolean);
  if (params.some((p) => !/^[a-z0-9!#$&^_.+-]+\s*=\s*"?[^"]*"?$/i.test(p))) return null;
  const cs = params.map((p) => p.match(/^charset\s*=\s*"?([^"]*)"?$/i)?.[1]).find(Boolean) ?? "";
  const isJson = media === "application/json" || media.endsWith("+json");
  return { raw, key: `${media};${(cs || (isJson ? "utf-8" : "")).toLowerCase()}`, isJson };
}

function decodeJson(buf, label) {
  try { return JSON.parse(UTF8.decode(buf)); }
  catch (e) { throw new Error(`${label}: invalid UTF-8 JSON (${e.message})`); }
}

function compareJson(a, b, ignore, loc = "$", depth = 0) {
  if (depth > 128) return `${loc}: exceeds max JSON depth`;
  if (a === b) return null;
  if (!a || !b || typeof a !== "object" || typeof b !== "object" || Array.isArray(a) !== Array.isArray(b)) {
    return `${loc}: mismatch (${JSON.stringify(a)} vs ${JSON.stringify(b)})`;
  }
  if (Array.isArray(a)) {
    if (a.length !== b.length) return `${loc}: length ${a.length} vs ${b.length}`;
    for (let i = 0; i < a.length; i++) {
      const d = compareJson(a[i], b[i], ignore, `${loc}[${i}]`, depth + 1);
      if (d) return d;
    }
    return null;
  }
  const ka = Object.keys(a).sort();
  const kb = Object.keys(b).sort();
  if (ka.length !== kb.length || ka.some((k, i) => k !== kb[i])) return `${loc}: key set mismatch`;
  for (const k of ka) {
    if (ignore.has(k) && isNonNegInt(a[k]) && isNonNegInt(b[k])) continue;
    const d = compareJson(a[k], b[k], ignore, `${loc}.${k}`, depth + 1);
    if (d) return d;
  }
  return null;
}

function computeStats(latencies, elapsedMs, bytes) {
  const s = latencies.slice().sort((a, b) => a - b);
  const n = s.length;
  const pct = (p) => s[Math.min(n - 1, Math.max(0, Math.ceil((p / 100) * n) - 1))];
  return {
    requests: n, errors: 0, bytes, elapsed_ms: r4(elapsedMs),
    requests_per_sec: elapsedMs > 0 ? Math.round((n / (elapsedMs / 1000)) * 100) / 100 : null,
    p50_ms: n ? r4(pct(50)) : null, p95_ms: n ? r4(pct(95)) : null, p99_ms: n ? r4(pct(99)) : null,
  };
}

function summarizePair(c, go) {
  return {
    c, go,
    ratios: {
      c_to_go_requests_per_sec: ratio(c.requests_per_sec, go.requests_per_sec),
      c_to_go_p50_ms: ratio(c.p50_ms, go.p50_ms),
      c_to_go_p95_ms: ratio(c.p95_ms, go.p95_ms),
      c_to_go_p99_ms: ratio(c.p99_ms, go.p99_ms),
      c_to_go_bytes: c.bytes === 0 && go.bytes === 0 ? 1 : ratio(c.bytes, go.bytes),
    },
  };
}

function httpGetOnce(side, port, reqPath, opts, deadlineNs, keepBody, active) {
  return new Promise((resolve, reject) => {
    const remMs = Number(deadlineNs - process.hrtime.bigint()) / 1e6;
    if (remMs <= 0) return reject(Object.assign(new Error("overall time budget exceeded"), { server: side }));
    const waitMs = Math.max(1, Math.min(opts.timeoutMs, Math.ceil(remMs)));
    let done = false;
    const t0 = process.hrtime.bigint();
    const req = http.request({
      host: HOST, family: 4, port, method: "GET", path: reqPath, agent: false,
      // --disk-admin (OkDisk only): fixed X-OKDisk-Admin: 1 on every request to both servers.
      headers: { Host: `${HOST}:${port}`, Connection: "close", ...(opts.diskAdmin ? { "X-OKDisk-Admin": "1" } : {}) },
    });
    active?.add(req);
    const finish = (err, val) => {
      if (done) return;
      done = true;
      clearTimeout(timer);
      active?.delete(req);
      if (err) {
        req.destroy();
        return reject(Object.assign(err, { server: side }));
      }
      resolve(val);
    };
    const timer = setTimeout(() => finish(new Error(`timed out after ${waitMs} ms`)), waitMs);
    req.on("error", finish);
    req.on("response", (res) => {
      if (res.statusCode !== 200) return finish(new Error(`HTTP ${res.statusCode} (expected 200, no redirects)`));
      const ct = parseContentType(Array.isArray(res.headers["content-type"]) ? "" : res.headers["content-type"]);
      if (!ct) return finish(new Error("missing or invalid Content-Type"));
      const cl = res.headers["content-length"];
      const chunked = /\bchunked\b/i.test(String(res.headers["transfer-encoding"] ?? ""));
      const wantLen = cl === undefined ? null : (/^\d+$/.test(String(cl).trim()) ? Number(cl) : NaN);
      if (wantLen === null && !chunked) return finish(new Error("missing Content-Length and chunked Transfer-Encoding"));
      if (wantLen !== null && (Array.isArray(cl) || !Number.isSafeInteger(wantLen) || wantLen > opts.maxBytes)) {
        return finish(new Error(`invalid or oversized Content-Length (max-bytes ${opts.maxBytes})`));
      }
      let bytes = 0;
      const chunks = keepBody ? [] : null;
      res.on("data", (c) => {
        bytes += c.length;
        if (bytes > opts.maxBytes) return finish(new Error(`body exceeded max-bytes (${opts.maxBytes})`));
        if (wantLen !== null && bytes > wantLen) return finish(new Error("body exceeded Content-Length"));
        if (chunks) chunks.push(c);
      });
      res.on("error", finish);
      res.on("aborted", () => finish(new Error("truncated response: aborted")));
      res.on("end", () => {
        if (!res.complete || (wantLen !== null && bytes !== wantLen)) {
          return finish(new Error(`truncated response (${bytes}/${wantLen ?? "chunked"} bytes)`));
        }
        finish(null, { ct, bytes, latencyMs: Number(process.hrtime.bigint() - t0) / 1e6, body: chunks ? Buffer.concat(chunks, bytes) : null });
      });
      res.on("close", () => finish(new Error("truncated response: closed early")));
    });
    req.end();
  });
}

async function runBatch(side, seq, concurrency, expected, fetchOne) {
  const latencies = new Array(seq.length);
  const active = new Set();
  let bytes = 0, next = 0, firstErr = null;
  const start = process.hrtime.bigint();
  async function worker() {
    while (!firstErr && next < seq.length) {
      const i = next++;
      const reqPath = seq[i];
      const exp = expected.get(reqPath);
      try {
        const r = await fetchOne(side, reqPath, exp.isJson, active);
        if (r.ct.key !== exp.ct[side].key) throw new Error(`Content-Type mismatch: ${r.ct.raw}`);
        if (exp.isJson) decodeJson(r.body, `${side} ${reqPath}`);
        latencies[i] = r.latencyMs;
        bytes += r.bytes;
      } catch (e) {
        if (!firstErr) {
          firstErr = Object.assign(new Error(e.message), { server: side, path: reqPath, index: i });
          for (const r of active) r.destroy();
        }
      }
    }
  }
  await Promise.all(Array.from({ length: Math.min(concurrency, seq.length) }, worker));
  if (firstErr) throw firstErr;
  const elapsedMs = Number(process.hrtime.bigint() - start) / 1e6;
  return { latencies, bytes, elapsedMs, stats: computeStats(latencies, elapsedMs, bytes) };
}

async function main(argv) {
  let opts, paths;
  try {
    opts = readOpts(argv);
    if (opts.help) return process.stdout.write(USAGE);
    paths = loadPaths(opts.pathsFile);
  } catch (e) {
    process.stderr.write(`ok-compare: ${e.message}\n`);
    process.exitCode = 2;
    return;
  }

  const unique = [...new Set(paths)];
  const ignoreSet = new Set(opts.ignoreKeys);
  const seq = Array.from({ length: opts.requests }, (_, i) => paths[i % paths.length]);
  const warmSeq = seq.slice(0, Math.min(opts.requests, Math.max(unique.length, Math.min(4, opts.requests))));
  const deadlineNs = process.hrtime.bigint() + BigInt(opts.maxTotalMs) * 1_000_000n;
  const fetchOne = (side, reqPath, keepBody, active) =>
    httpGetOnce(side, side === "c" ? opts.cPort : opts.goPort, reqPath, opts, deadlineNs, keepBody, active);
  const pairAcc = () => ({ c: { lat: [], ms: 0, bytes: 0 }, go: { lat: [], ms: 0, bytes: 0 } });
  const sumPair = (p) =>
    summarizePair(computeStats(p.c.lat, p.c.ms, p.c.bytes), computeStats(p.go.lat, p.go.ms, p.go.bytes));
  const report = {
    tool: "ok-compare", ok: false, host: HOST, ports: { c: opts.cPort, go: opts.goPort },
    connection_mode: "new_connection_per_request", limitations: [...LIMITATIONS],
    workload: {
      paths_file: opts.pathsFile, paths, rounds: opts.rounds, requests_per_round: opts.requests,
      concurrency: opts.concurrency, warmup_requests_per_server: warmSeq.length, ignore_keys: opts.ignoreKeys,
      disk_admin: opts.diskAdmin,
    },
    preflight: { ok: false, checked_paths: 0, bytes: { c: 0, go: 0 } },
    warmup: { ok: false, requests_per_server: warmSeq.length, bytes: { c: 0, go: 0 } },
    results: [], totals: null, errors: [],
  };

  let phase = "preflight", errPath = null, errMeta = {};
  try {
    const expected = new Map();
    for (const reqPath of unique) {
      errPath = reqPath;
      const [rc, rg] = [await fetchOne("c", reqPath, true), await fetchOne("go", reqPath, true)];
      if (rc.ct.key !== rg.ct.key) throw new Error(`Content-Type mismatch: c=${rc.ct.raw} vs go=${rg.ct.raw}`);
      if (rc.ct.isJson) {
        const diff = compareJson(decodeJson(rc.body, `c ${reqPath}`), decodeJson(rg.body, `go ${reqPath}`), ignoreSet);
        if (diff) throw new Error(`JSON mismatch: ${diff}`);
      } else if (Buffer.compare(rc.body, rg.body) !== 0) {
        const idx = rc.body.findIndex((b, i) => b !== rg.body[i]);
        throw new Error(`binary mismatch at byte ${idx === -1 ? Math.min(rc.bytes, rg.bytes) : idx}`);
      }
      expected.set(reqPath, { isJson: rc.ct.isJson, ct: { c: rc.ct, go: rg.ct } });
      report.preflight.bytes.c += rc.bytes;
      report.preflight.bytes.go += rg.bytes;
    }
    report.preflight.checked_paths = unique.length;
    report.preflight.ok = true;

    phase = "warmup";
    errPath = null;
    for (const side of ["c", "go"]) report.warmup.bytes[side] += (await runBatch(side, warmSeq, 1, expected, fetchOne)).bytes;
    report.warmup.ok = true;

    phase = "timing";
    const grand = pairAcc();
    for (const concurrency of opts.concurrency) {
      const level = pairAcc();
      const rounds = [];
      for (let round = 1; round <= opts.rounds; round++) {
        const order = round % 2 === 1 ? ["c", "go"] : ["go", "c"];
        const rs = {};
        for (const side of order) {
          errMeta = { concurrency, round };
          const b = await runBatch(side, seq, concurrency, expected, fetchOne);
          rs[side] = b.stats;
          for (const acc of [level[side], grand[side]]) {
            acc.ms += b.elapsedMs;
            acc.bytes += b.bytes;
            for (const v of b.latencies) acc.lat.push(v);
          }
        }
        rounds.push({ round, order, ...summarizePair(rs.c, rs.go) });
      }
      report.results.push({ concurrency, ...sumPair(level), rounds });
    }
    report.totals = sumPair(grand);
    report.ok = true;
  } catch (e) {
    report.errors.push({
      phase, server: e.server ?? "both", path: e.path ?? errPath, message: e.message,
      ...(e.index !== undefined ? { request_index: e.index } : {}), ...errMeta,
    });
  }

  process.stdout.write(`${JSON.stringify(report, null, 2)}\n`);
  if (!report.ok) {
    const e = report.errors[0];
    process.stderr.write(`ok-compare: failed (${e.phase} ${e.server}${e.path ? ` ${e.path}` : ""}): ${e.message}\n`);
    process.exitCode = 1;
  }
}

main(process.argv.slice(2));
