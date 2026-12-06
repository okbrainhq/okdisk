"""Background operations (check, repair, rebalance, cleanup, rebuild, promote).

Maintenance operations run one at a time in a worker thread; the admin UI
polls their status. History is kept in memory (bounded).
"""

from __future__ import annotations

import collections
import secrets
import threading
import time

from .cli import CliError


class BusyError(Exception):
    pass


class JobManager:
    def __init__(self, keep: int = 100):
        self._lock = threading.Lock()
        self._jobs: "collections.OrderedDict[str, dict]" = collections.OrderedDict()
        self._keep = keep
        self._running: str | None = None
        self._closed = False

    def close(self) -> None:
        """Daemon shutdown: refuse new jobs (a running one is left to finish)."""
        with self._lock:
            self._closed = True

    def submit(self, kind: str, params: dict, fn, on_done=None) -> dict:
        with self._lock:
            if self._closed:
                raise BusyError("shutting_down")
            if self._running is not None:
                raise BusyError(self._running)
            job_id = secrets.token_hex(8)
            job = {
                "id": job_id,
                "kind": kind,
                "params": params,
                "state": "running",
                "started_at": time.time(),
                "finished_at": None,
                "result": None,
                "error": None,
            }
            self._jobs[job_id] = job
            while len(self._jobs) > self._keep:
                self._jobs.popitem(last=False)
            self._running = job_id
        thread = threading.Thread(target=self._run, args=(job_id, fn, on_done), name=f"job-{kind}", daemon=True)
        thread.start()
        return dict(job)

    def _run(self, job_id: str, fn, on_done):
        result, error = None, None
        try:
            result = fn()
        except CliError as exc:
            error = dict(exc.payload)
            error.setdefault("error", exc.code)
        except Exception as exc:  # pragma: no cover - defensive
            error = {"error": "internal_error", "message": str(exc)}
        with self._lock:
            job = self._jobs.get(job_id)
            if job is not None:
                job["state"] = "failed" if error else "succeeded"
                job["result"] = result
                job["error"] = error
                job["finished_at"] = time.time()
            self._running = None
        if on_done is not None:
            try:
                on_done(result, error)
            except Exception:  # pragma: no cover
                pass

    def get(self, job_id: str) -> dict | None:
        with self._lock:
            job = self._jobs.get(job_id)
            return dict(job) if job else None

    def list(self) -> list[dict]:
        with self._lock:
            return [dict(j) for j in reversed(self._jobs.values())]

    def running(self) -> str | None:
        with self._lock:
            return self._running
