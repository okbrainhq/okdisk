"""Run real Objective-C volume callbacks against an isolated two-replica service."""
import hashlib
import importlib.util
from pathlib import Path
import select
import subprocess
import sys
import tempfile
from urllib.parse import quote


# Reuse the C test's scratch daemon, HTTP helpers, and lost-response injection.
fixture = Path(__file__).resolve().parents[2] / "client/fuse/engine/tests/test_callbacks.py"
spec = importlib.util.spec_from_file_location("engine_fixture", fixture)
engine = importlib.util.module_from_spec(spec)
sys.dont_write_bytecode = True
spec.loader.exec_module(engine)


def exercise(scratch, binary, cli, service):
    with engine.daemon(scratch, cli, service, "objc-initial") as (admin, log):
        stores = [scratch / "replica-a", scratch / "replica-b"]
        for store in stores:
            store.mkdir()
            engine.request(admin, "POST", "/api/stores", 200, {"path": str(store)})
        port = engine.enable_listener(admin)
        did = engine.request(port, "POST", "/v1/dirs", 201, {"name": "FSKit callbacks", "replicas": 2})["id"]
        prefix = f"/v1/dirs/{did}"
        files = prefix + "/files/" + quote(engine.ROOT) + "/"
        engine.request(port, "POST", prefix + "/folders", 201, {"path": engine.ROOT})

        def verify(path, payload):
            assert engine.request(port, "GET", files + path, 200) == payload
            digest = hashlib.sha256(payload).hexdigest()
            histories = []
            for store in stores:
                assert (store / "objects" / digest[:2] / digest).read_bytes() == payload
                history = store / "dirs" / did / "commits"
                records = [p.read_bytes() for p in sorted(history.glob("*.json"))]
                # Verify the two replicas reached the same durable commit before
                # the next Objective-C callback is allowed to start.
                assert records
                histories.append(records)
            assert histories[0] == histories[1]

        def interact(mode, steps):
            with subprocess.Popen([binary, mode, str(port), did, engine.ROOT],
                                  stdin=subprocess.PIPE, stdout=subprocess.PIPE) as proc:
                try:
                    for stage, check in steps:
                        assert select.select([proc.stdout], [], [], 30)[0], stage
                        assert proc.stdout.readline().strip() == stage.encode(), stage
                        check()
                        proc.stdin.write(b"go\n")
                        proc.stdin.flush()
                    assert proc.wait(timeout=30) == 0, mode
                finally:
                    if proc.poll() is None:
                        proc.kill()
                        proc.wait(timeout=5)

        def renamed():
            verify("moved/nested", b"aXY\x00\x00\xff\x00")
            for old in ("from/file", "replacement"):
                engine.request(port, "GET", files + old, 404)

        def cleaned():
            verify("persist", b"kept")
            engine.request(port, "GET", files + "moved/nested", 404)
            engine.request(port, "GET", files + "readonly", 404)

        interact("exercise", [
            ("written", lambda: verify("from/file", b"aXY\x00\x00\xff\x00")),
            ("renamed", renamed),
            ("truncated", lambda: verify("moved/nested", b"aXY\x00")),
            ("finished", cleaned),
        ])
        engine.request(port, "PUT", files + "conflict", 201, b"old")
        interact("conflict", [("open", lambda: engine.request(port, "PUT", files + "conflict", 201, b"peer"))])
        verify("conflict", b"peer")
        engine.request(port, "PUT", files + "disconnect", 201, b"old")
        interact("ambiguous", [])
        assert log.read_text().count("ENGINE_LOST_REPLY") == 1
        verify("disconnect", b"change")

    with engine.daemon(scratch, cli, service, "objc-restarted") as (admin, _):
        port = engine.request(admin, "GET", "/api/listener", 200)["status"]["port"]
        cleaned()
        verify("conflict", b"peer")
        verify("disconnect", b"change")
    print("Objective-C FSKit callbacks: two replica histories/payloads, restart, failed sync, and cleanup passed", flush=True)


if __name__ == "__main__":
    with tempfile.TemporaryDirectory(prefix="objc-fskit-", dir=sys.argv[4]) as tmp:
        exercise(Path(tmp).resolve(), *(Path(arg).resolve() for arg in sys.argv[1:4]))
