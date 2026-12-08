#!/usr/bin/env python3
"""Compare Python and native read-only DAV on the same warm replicated fixture."""

from contextlib import closing, ExitStack
from functools import partial
import json
from pathlib import Path
import platform
import statistics
import sys
from tempfile import TemporaryDirectory

sys.path.insert(0, str(Path(__file__).resolve().parents[1] / "tests"))
from native_dav_fixture import (  # noqa: E402
    CROSS_END, CROSS_START, FOLDER_URL, MEDIA_URL, MIB, Fixture,
    backends, check, common_args, connection, expect, listing, propfind, request, server, verify_range,
)


def list_sample(conn, fixture):
    reply = propfind(conn, FOLDER_URL)
    count = len(listing(reply, fixture.folder_listing))  # validate all hrefs and resource types
    return reply, count


def range_sample(conn, fixture, first, last, expected):
    reply = request(conn, "GET", MEDIA_URL, headers={"Range": f"bytes={first}-{last}"})
    verify_range(reply, fixture, first, last, expected)
    check(reply.header("ETag") == f'"{fixture.sha}"', "range returned wrong ETag")
    return reply, None


def spans(fixture):
    for name, first, last in (("range-cross", CROSS_START, CROSS_END),
                              ("range-tail", fixture.size - 4096, fixture.size - 1)):
        yield name, partial(range_sample, fixture=fixture, first=first, last=last,
                            expected=fixture.span(first, last))


def timed_trials(fixture, names, native, trials, warmups):
    cases = [("list-depth1", partial(list_sample, fixture=fixture)), *spans(fixture)]
    print(f"{'workload':14} {'backend':8} {'body_first_p50_ms':>18} {'total_p50_ms':>12}"
          f" {'hrefs':>6} {'body_bytes':>11}", flush=True)
    with ExitStack() as stack:
        ports = {name: stack.enter_context(server(fixture, name, native)) for name in names}
        for workload, case in cases:
            samples = {name: [] for name in names}
            for trial in range(warmups + trials):
                # Alternate pair order, and use fresh connections for both (includes TCP setup).
                for name in names if trial % 2 == 0 else reversed(names):
                    with closing(connection(ports[name])) as conn:
                        reply, count = case(conn)
                    if trial >= warmups:
                        samples[name].append((reply.first_ms, reply.total_ms, count, len(reply.body)))
            for name, measurements in samples.items():
                first, total, counts, body_sizes = zip(*measurements)
                check(len(set(counts)) == len(set(body_sizes)) == 1, f"inconsistent samples: {workload} {name}")
                print(f"{workload:14} {name:8} {statistics.median(first):18.3f} {statistics.median(total):12.3f}"
                      f" {counts[0] if counts[0] is not None else '-':>6} {body_sizes[0]:11}", flush=True)


def python_evidence(fixture, native):
    # Uninstrumented timings above used the real CLI directly. This second
    # daemon uses a CLI observer: capture the actual published output size at
    # the return boundary, before the DAV provider verifies and deletes it.
    wrapper = fixture.root / "observed-cli"
    log = fixture.root / "python-stage.json"
    wrapper.write_text(f"#!{sys.executable}\n" + f'''
import json, os, subprocess, sys
args = sys.argv[1:]
real = {str(fixture.cli)!r}
if len(args) < 6 or args[2] not in ('get', 'get-range'):
    os.execv(real, [real, *args])
p = subprocess.run([real, *args], stdout=subprocess.PIPE)
if not p.returncode:
    result = json.loads(p.stdout)
    st = os.stat(args[5])
    with open({str(log)!r}, 'w', encoding='utf-8') as f:
        json.dump(dict(command=args[2], staged_bytes=st.st_size,
                       object_bytes_read=result.get('object_bytes_read'),
                       index_bytes_read=result.get('range_index_bytes_read'),
                       range_verification=result.get('range_verification'),
                       sha256=result.get('sha256')), f)
sys.stdout.buffer.write(p.stdout)
sys.exit(p.returncode)
''', encoding="utf-8")
    wrapper.chmod(0o700)
    with server(fixture, "python", native, label="python-evidence", cli_override=wrapper) as port:
        for name, case in spans(fixture):
            log.unlink(missing_ok=True)
            with closing(connection(port)) as conn:
                reply, _ = case(conn)
            evidence = json.loads(log.read_text(encoding="utf-8"))
            check(0 < evidence["staged_bytes"] and evidence["sha256"] == fixture.sha, evidence)
            # Successful HTTP bytes also establish that the real provider accepted this stage.
            del evidence["sha256"]
            print(f"python {name}: HTTP body={len(reply.body)} bytes; observed CLI stage {json.dumps(evidence)}",
                  flush=True)


def native_evidence(fixture, native):
    # Independent observable bound, not a claim to have observed a staging FD
    # or counted its I/O. Full-file GET must refuse; metadata and offsets remain readable.
    cap = 1 * MIB
    with server(fixture, "native", native, label="native-cap-evidence", max_bytes=cap) as port:
        with closing(connection(port)) as conn:
            head = expect(request(conn, "HEAD", MEDIA_URL), 200)
            check(head.header("Content-Length") == str(fixture.size) and not head.body, "cap affected HEAD")
        with closing(connection(port)) as conn:
            full = expect(request(conn, "GET", MEDIA_URL), 413, 507)
        for name, case in spans(fixture):
            with closing(connection(port)) as conn:
                reply, _ = case(conn)
            print(f"native {name}: HTTP body={len(reply.body)} bytes; succeeds with --max-bytes {cap} "
                  f"(full GET status {full.status}); exact staged/read bytes not observed", flush=True)


def main():
    parser = common_args(__doc__, "both")
    parser.add_argument("--trials", type=int, default=7, help="measured samples per workload and backend")
    parser.add_argument("--warmups", type=int, default=2, help="excluded warm-up samples per workload and backend")
    parser.add_argument("--no-evidence", action="store_true", help="omit separate staging-evidence probes")
    args = parser.parse_args()
    names = backends(parser, args)
    if args.trials < 1 or args.warmups < 0:
        parser.error("--trials must be positive and --warmups nonnegative")
    with TemporaryDirectory(prefix="okd-dav-bench-") as tmp:
        fixture = Fixture(Path(tmp), args.cli, args.entries, args.media_mib)
        print(f"{platform.platform()} / Python {platform.python_version()}; warm loopback HTTP/1.1, "
              f"{args.trials} trials, {args.warmups} warmups each", flush=True)
        print(f"fixture: two replicas, {len(fixture.folder_listing)} listing responses, "
              f"{fixture.size} media bytes, sha256={fixture.sha}", flush=True)
        print(f"direct fixture get-range evidence (not HTTP/native telemetry): {fixture.core_probe}", flush=True)
        timed_trials(fixture, names, args.native, args.trials, args.warmups)
        if not args.no_evidence:
            if "python" in names:
                python_evidence(fixture, args.native)
            if "native" in names:
                native_evidence(fixture, args.native)


if __name__ == "__main__":
    main()
