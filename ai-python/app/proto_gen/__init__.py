"""Ensure generated protobuf package root (`omnidesk.*`) is importable."""
from pathlib import Path
import sys

_PROTO_ROOT = str(Path(__file__).resolve().parent)
if _PROTO_ROOT not in sys.path:
    sys.path.insert(0, _PROTO_ROOT)
