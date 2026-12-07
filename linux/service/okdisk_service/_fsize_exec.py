"""Set a per-file byte limit in a fresh child, then replace it with the CLI (macOS)."""

import json
import os
import resource
import signal
import sys


def main():
    limit = int(sys.argv[1])
    argv = sys.argv[2:]
    try:
        resource.setrlimit(resource.RLIMIT_FSIZE, (limit, limit))
    except (OSError, ValueError, OverflowError) as exc:
        print(json.dumps({"error": "staging_unenforceable",
                          "message": f"cannot set download file-size limit: {exc}"}))
        return 1

    # Python may ignore these on startup. Give the exec'd CLI the same default
    # dispositions as a direct Popen, including SIGXFSZ for staging_limit detection.
    signal.signal(signal.SIGPIPE, signal.SIG_DFL)
    signal.signal(signal.SIGXFSZ, signal.SIG_DFL)
    try:
        os.execv(argv[0], argv)
    except OSError as exc:
        print(json.dumps({"error": "cli_unavailable", "message": str(exc)}))
        return 1


if __name__ == "__main__":
    sys.exit(main())
