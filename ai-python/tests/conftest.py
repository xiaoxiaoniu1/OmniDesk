"""Pytest configuration and shared fixtures for OmniDesk Python AI Engine."""
from __future__ import annotations

import os
from pathlib import Path
import sys

os.environ.setdefault("RAGAS_DO_NOT_TRACK", "true")

AI_PYTHON_DIR = Path(__file__).resolve().parents[1]
if str(AI_PYTHON_DIR) not in sys.path:
    sys.path.insert(0, str(AI_PYTHON_DIR))
