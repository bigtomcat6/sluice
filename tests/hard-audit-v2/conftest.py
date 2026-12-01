"""Pytest bootstrap: put the isolated tooling package on ``sys.path``.

No live state, environment or provider material is read.
"""
from __future__ import annotations

import os
import sys

sys.path.insert(0, os.path.join(os.path.dirname(__file__), "..", "..", "tools", "hard-audit-v2"))
