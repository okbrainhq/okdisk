#!/usr/bin/env node
// Helper for pilot/compare/run.sh. Talks only to 127.0.0.1 on ports it is given (node:http,
// which never uses a proxy) and reads only the fixture directory it is given.
//
//   node check.mjs probe --go PORT [--c PORT]   first-launch checks: Go must answer like the
//                                                production admin site; with --c, both must pass
//                                                the paired gate and differences are reported
//   node check.mjs smoke --port PORT --requests N   sequential GET /api/insights timings
//   node check.mjs snapshot DIR                 one hash over every file under DIR (read-only proof)
//
// Exit status: 0 ok, 1 a check failed, 2 usage error.
import http from 'node:http';
import { createHash } from 'node:crypto';
import { readdirSync, lstatSync, readFileSync, readlinkSync } from 'node:fs';
import { join } from 'node:path';

const HOST = '127.0.0.1';
const TIMEOUT_MS = 90_000;

function die(code, msg) {
  process.stderr.write(`check.mjs: ${msg}\n`);
  process.exit(code);
}

function port(v) {
  if (!/^[0-9]{1,5}$/.test(v ?? '') || +v < 1 || +v > 65535) die(2, `invalid port ${JSON.stringify(v)}`);
  return +v;
}

function opts(argv, allowed) {
  const out = {};
  for (let i = 0; i < argv.length; i += 2) {
    const k = argv[i];
    if (!allowed.includes(k) || i + 1 >= argv.length) die(2, `bad argument ${k}`);
    out[k.slice(2)] = argv[i + 1];
  }
  return out;
}

// One request with explicit headers; headers.Host overrides Host (for the bad-Host probes).
function request(p, { method = 'GET', path = '/api/insights', headers = {}, body = null } = {}) {
  return new Promise((resolve, reject) => {
    const h = { Host: `${HOST}:${p}`, Connection: 'close', ...headers };
    if (body !== null) h['Content-Length'] = Buffer.byteLength(body);
    const req = http.request({ host: HOST, port: p, method, path, headers: h, agent: false, setHost: false }, (res) => {
      const chunks = [];
      res.on('data', (c) => chunks.push(c));
      res.on('end', () => resolve({ status: res.statusCode, headers: res.headers, body: Buffer.concat(chunks).toString('utf8') }));
      res.on('error', reject);
    });
    req.setTimeout(TIMEOUT_MS, () => req.destroy(new Error(`timeout after ${TIMEOUT_MS} ms`)));
    req.on('error', reject);
    if (body !== null) req.write(body);
    req.end();
  });
}

const ADMIN = { 'X-OKDisk-Admin': '1' };
const is4xx = (s) => s >= 400 && s < 500;
// Paired gate for the C pilot (and Go): what both servers must do. null = not gated; the C
// pilot is not a Go drop-in (it serves its UI at / and OkCore GET+HEAD routes), so those
// answers are only reported.
const GATE = {
  ok200: ['200 + insights JSON', (s) => s === 200],
  forbid: ['403', (s) => s === 403],
  reject: ['4xx', is4xx],
};
// name, request, status the production Go admin site gives, paired gate
const PROBES = [
  ['insights', () => ({ headers: ADMIN }), 200, GATE.ok200],
  ['no_admin_header', () => ({}), 403, GATE.forbid],
  ['bad_host', (p) => ({ headers: { ...ADMIN, Host: `example.invalid:${p}` } }), 421, GATE.reject],
  ['wrong_port_host', (p) => ({ headers: { ...ADMIN, Host: `${HOST}:${p === 65535 ? 1 : p + 1}` } }), 421, GATE.reject],
  ['foreign_origin', () => ({ headers: { ...ADMIN, Origin: 'http://example.invalid' } }), 403, GATE.forbid],
  ['cross_site', () => ({ headers: { ...ADMIN, 'Sec-Fetch-Site': 'cross-site' } }), 403, GATE.forbid],
  ['same_origin', (p) => ({ headers: { ...ADMIN, Origin: `http://${HOST}:${p}`, 'Sec-Fetch-Site': 'same-origin' } }), 200, null],
  ['options', () => ({ method: 'OPTIONS', headers: ADMIN }), 405, GATE.reject],
  ['get_with_body', () => ({ headers: { ...ADMIN, 'Content-Type': 'application/json' }, body: '{}' }), 400, GATE.reject],
  ['head_insights', () => ({ method: 'HEAD', headers: ADMIN }), 404, null],
  ['post_insights', () => ({ method: 'POST', headers: { ...ADMIN, 'Content-Type': 'application/json' }, body: '{}' }), 404, GATE.reject],
  ['post_register_store', () => ({ method: 'POST', path: '/api/stores', headers: { ...ADMIN, 'Content-Type': 'application/json' }, body: '{}' }), 404, GATE.reject],
  ['get_status', () => ({ path: '/api/status', headers: ADMIN }), 404, null],
  ['get_index', () => ({ path: '/' }), 404, null], // Go: no UI. C: serves its UI here.
];

function errorCode(r) {
  try {
    const j = JSON.parse(r.body);
    return j && typeof j === 'object' && typeof j.error === 'string' ? j.error : null;
  } catch {
    return null;
  }
}

// The insights payload must be the admin envelope around a successful core answer.
function checkPayload(label, r) {
  const problems = [];
  if (!/^application\/json\b/.test(r.headers['content-type'] ?? '')) problems.push(`content-type ${r.headers['content-type']}`);
  let j;
  try {
    j = JSON.parse(r.body);
  } catch (e) {
    return [`${label}: body is not JSON (${e.message})`];
  }
  if (j?.core_error) problems.push(`core_error ${JSON.stringify(j.core_error)}`);
  const core = j?.core;
  if (!core || typeof core !== 'object') problems.push('no core object');
  else {
    if (core.ok !== true || core.initialized !== true) problems.push(`core.ok=${core.ok} core.initialized=${core.initialized}`);
    if (!Array.isArray(core.stores) || core.stores.length === 0) problems.push('core.stores is empty (fixture not loaded?)');
  }
  return problems.map((p) => `${label}: ${p}`);
}

async function probeAll(label, p) {
  const out = {};
  for (const [name, build] of PROBES) {
    let r;
    try {
      r = await request(p, build(p));
    } catch (e) {
      throw new Error(`${label} ${name}: ${e.message}`);
    }
    out[name] = { status: r.status, error: errorCode(r), r };
  }
  return out;
}

// Go is held to the production admin site exactly (the Go-only probes). With --c, both servers
// must pass the paired gate; every other difference from Go (status, error string, HEAD, UI) is
// listed as a conformance difference, which is reported but does not fail the run.
async function probe(argv) {
  const o = opts(argv, ['--go', '--c']);
  if (!o.go) die(2, 'probe needs --go PORT');
  const failures = [];
  const servers = [['go', port(o.go)]];
  if (o.c !== undefined) servers.push(['c', port(o.c)]);
  const results = {};
  for (const [label, p] of servers) {
    try {
      results[label] = await probeAll(label, p);
    } catch (e) {
      die(1, `FAIL ${e.message}`);
    }
    failures.push(...checkPayload(label, results[label].insights.r));
  }
  const fmt = (x) => `${x.status} ${x.error ?? ''}`.trimEnd();
  const diffs = [];
  for (const [name, , want, gate] of PROBES) {
    const g = results.go[name];
    if (g.status !== want) failures.push(`go ${name}: status ${g.status}, the production admin site gives ${want}`);
    if (want !== 200 && name !== 'head_insights' && !g.error) failures.push(`go ${name}: no JSON error body`);
    let verdict = '';
    if (results.c) {
      const c = results.c[name];
      if (gate) {
        verdict = `gate ${gate[0]}`;
        for (const [label, x] of [['go', g], ['c', c]])
          if (!gate[1](x.status)) {
            failures.push(`${label} ${name}: ${fmt(x)}; the paired gate requires ${gate[0]}`);
            verdict = `FAIL gate ${gate[0]}`;
          }
      } else verdict = 'not gated';
      if (c.status !== g.status || c.error !== g.error) diffs.push(`${name.padEnd(20)} c ${fmt(c)}  vs  go ${fmt(g)}${gate ? '  (passes gate)' : '  (out of scope)'}`);
    }
    const row = [name.padEnd(20), `go ${fmt(g)}`.padEnd(30)];
    if (results.c) row.push(`c ${fmt(results.c[name])}`.padEnd(30), verdict);
    process.stdout.write(`  ${row.join(' ').trimEnd()}\n`);
  }
  if (results.c) {
    const same = PROBES.length - diffs.length;
    process.stdout.write(`  conformance vs Go: ${same}/${PROBES.length} probes answer identically (status and error code)`);
    process.stdout.write(diffs.length ? '; the C pilot is NOT a Go drop-in. Differences (reported, not failures):\n' : '\n');
    for (const d of diffs) process.stdout.write(`    ${d}\n`);
  }
  if (failures.length) {
    for (const f of failures) process.stderr.write(`check.mjs: FAIL ${f}\n`);
    process.exit(1);
  }
  process.stdout.write(results.c ? '  Go production checks and paired gate passed (go, c)\n' : '  Go production checks passed\n');
}

async function smoke(argv) {
  const o = opts(argv, ['--port', '--requests']);
  const p = port(o.port);
  const n = /^[0-9]+$/.test(o.requests ?? '') ? +o.requests : die(2, 'smoke needs --requests N');
  if (n < 1 || n > 100000) die(2, 'requests must be 1..100000');
  const ms = [];
  for (let i = 0; i < n; i++) {
    const t = process.hrtime.bigint();
    const r = await request(p, { headers: ADMIN }).catch((e) => die(1, `FAIL request ${i}: ${e.message}`));
    ms.push(Number(process.hrtime.bigint() - t) / 1e6);
    if (r.status !== 200) die(1, `FAIL request ${i}: status ${r.status}`);
    const bad = checkPayload(`request ${i}`, r);
    if (bad.length) die(1, `FAIL ${bad.join('; ')}`);
  }
  ms.sort((a, b) => a - b);
  const q = (f) => ms[Math.min(ms.length - 1, Math.floor(f * ms.length))].toFixed(2);
  process.stdout.write(`  go GET /api/insights x${n} (sequential, new connection each): p50 ${q(0.5)} ms  p95 ${q(0.95)} ms  max ${ms[ms.length - 1].toFixed(2)} ms\n`);
}

// Hash of the tree: path, type, mode, size and content of every entry (lock files included;
// the core does not write them on reads). Changes in mtime alone are not counted.
function snapshot(argv) {
  if (argv.length !== 1 || !argv[0].startsWith('/')) die(2, 'snapshot needs one absolute DIR');
  const h = createHash('sha256');
  let files = 0;
  const walk = (dir, rel) => {
    for (const name of readdirSync(dir).sort()) {
      const abs = join(dir, name);
      const r = rel ? `${rel}/${name}` : name;
      const st = lstatSync(abs);
      h.update(`${r}\0${st.mode}\0`);
      if (st.isDirectory()) walk(abs, r);
      else if (st.isSymbolicLink()) h.update(`L${readlinkSync(abs)}\0`);
      else if (st.isFile()) {
        h.update(`F${st.size}\0`);
        h.update(readFileSync(abs));
        files++;
      } else h.update('O\0');
    }
  };
  walk(argv[0], '');
  process.stdout.write(`${h.digest('hex')} ${files}\n`);
}

const [cmd, ...rest] = process.argv.slice(2);
if (cmd === 'probe') await probe(rest);
else if (cmd === 'smoke') await smoke(rest);
else if (cmd === 'snapshot') snapshot(rest);
else die(2, 'usage: check.mjs probe|smoke|snapshot ...');
