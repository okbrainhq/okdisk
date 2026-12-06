#!/usr/bin/env python3
"""Launcher for the OKDisk Linux daemon. Usage: python3 -I linux/service/okdiskd.py --state DIR"""

import os
import sys

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))

from okdisk_service.daemon import main  # noqa: E402

if __name__ == "__main__":
    sys.exit(main())
