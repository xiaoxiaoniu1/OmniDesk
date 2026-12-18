"""OmniDesk Python AI Engine package."""
from __future__ import annotations

import os

# Disable RAGAS telemetry before any submodule imports ragas.
os.environ.setdefault("RAGAS_DO_NOT_TRACK", "true")

# Ensure generated protobuf modules (`omnidesk.*`) are on sys.path.
from app import proto_gen as _proto_gen  # noqa: F401
