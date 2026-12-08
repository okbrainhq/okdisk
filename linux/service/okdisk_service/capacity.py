"""Numeric-only capacity snapshot; never forward core diagnostics to file clients."""
from .cli import CliError
from .httpbase import HttpError

FIELDS = ("total_bytes", "free_bytes", "available_bytes", "total_files", "free_files", "available_files")
MAX = (1 << 63) - 1


def capacity(app, dir_id: str, write_scratch: int) -> dict:
    reserve, budget = app.budget.capacity_budget()
    try:
        result = app.cli.run("capacity", dir_id, app.upload_dir, str(min(reserve, MAX)),
                             str(min(budget, MAX)), str(write_scratch))
    except CliError as exc:
        if exc.code == "not_found":
            raise HttpError(404, "dir_not_found", "directory not found") from exc
        if exc.code == "unknown_command":
            raise HttpError(501, "not_supported", "capacity is not supported by this core") from exc
        raise HttpError(exc.http_status, "capacity_unavailable", "could not query directory capacity") from exc
    values = [result.get(k) for k in FIELDS]
    if (not all(type(v) is int and 0 <= v <= MAX for v in values)
            or not (values[2] <= values[1] <= values[0] and values[5] <= values[4] <= values[3])):
        raise HttpError(500, "cli_bad_output", "invalid core capacity counters")
    return dict(zip(FIELDS, values))
