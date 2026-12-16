// Preloaded into the SDK's ok-compare by run.sh: node --import ABS/okguard.mjs ok-compare.mjs ...
//
// ok-compare's preflight already compares the whole parsed /api/insights payload of C and Go
// (ignoring only the named volatile counters), so this adds no second comparison. But its warmup
// and timing phases accept any 200 JSON body, so a CLI failure answered as 200 {"core_error":...}
// would be timed as a success. This hook checks every 200 response ok-compare reads and stops the
// run (exit 1) on the first one that is not a successful Insights answer: no core_error key, and
// core.ok and core.initialized true. Its listeners are added after ok-compare's own, so the check
// runs after ok-compare has taken the latency and is not part of the timing. Nothing is sent
// anywhere; it only reads the responses ok-compare already receives from 127.0.0.1.
import http from 'node:http';

const realRequest = http.request;
let checked = 0;
let failed = false;

function fail(where, msg) {
  failed = true;
  process.stderr.write(`okguard: FAIL ${where}: ${msg} (a 200 that is not a successful Insights answer; timing stopped)\n`);
  process.exit(1);
}

function check(where, body) {
  let j;
  try {
    j = JSON.parse(body);
  } catch (e) {
    return fail(where, `body is not JSON (${e.message})`);
  }
  if (!j || typeof j !== 'object' || Array.isArray(j)) return fail(where, 'body is not a JSON object');
  if (Object.hasOwn(j, 'core_error')) return fail(where, `core_error ${JSON.stringify(j.core_error).slice(0, 300)}`);
  if (j.core?.ok !== true || j.core?.initialized !== true) return fail(where, 'core.ok / core.initialized not true');
  checked++;
}

http.request = function guardedRequest(...args) {
  const req = realRequest.apply(this, args);
  const where = `127.0.0.1:${args[0]?.port} ${args[0]?.path}`;
  // ok-compare adds its 'response' listener right after http.request returns; a response cannot
  // arrive before the next tick, so this listener (and its data/end listeners) always come second.
  process.nextTick(() =>
    req.on('response', (res) => {
      if (res.statusCode !== 200) return; // ok-compare itself fails on any other status
      const chunks = [];
      res.on('data', (c) => chunks.push(c));
      res.on('end', () => check(where, Buffer.concat(chunks).toString('utf8')));
    }),
  );
  return req;
};

process.on('exit', (code) => {
  if (failed) return;
  process.stderr.write(`okguard: ${checked} responses checked: all successful Insights answers\n`);
  if (code === 0 && checked === 0) {
    process.stderr.write('okguard: FAIL no response was checked (hook not effective)\n');
    process.exitCode = 1;
  }
});
