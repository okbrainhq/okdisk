#!/usr/bin/env python3
"""Launcher for the OKDisk Linux daemon. Usage: python3 -I linux/service/okdiskd.py --state DIR"""

import os
import signal
import sys

# Record SIGTERM/SIGINT before the slower imports below, so a stop request that arrives during
# start-up is honoured as an orderly shutdown instead of killing the process mid-setup.
_SIGNALS: list = []


def _early_signal(signum, _frame):
    _SIGNALS.append(signum)


signal.signal(signal.SIGTERM, _early_signal)
signal.signal(signal.SIGINT, _early_signal)

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from okdisk_service.daemon import main  # noqa: E402

if __name__ == "__main__":
    sys.exit(main(signals=_SIGNALS))
