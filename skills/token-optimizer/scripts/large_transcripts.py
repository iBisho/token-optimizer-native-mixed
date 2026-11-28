"""Disclose large transcripts whose resumable scan is unfinished or failed."""
from __future__ import annotations

import time
from pathlib import Path


def count(claude_dir, days=30, now=None, limit=None):
    """Unfinished large transcripts in the Claude Code session roots."""
    try:
        from _measure.transcript_stream import LARGE_BYTES, pending
        if limit is None:
            limit = LARGE_BYTES
        cutoff = (now or time.time()) - max(1, int(days or 30)) * 86400
        n = 0
        for path in Path(claude_dir, "projects").glob("*/*.jsonl"):
            try:
                st = path.stat()
            except OSError:
                continue
            if st.st_mtime >= cutoff and st.st_size > limit:
                n += int(pending(path))
        return {"unscanned_large_sessions": n}
    except Exception:
        return {"unscanned_large_sessions": 0}
