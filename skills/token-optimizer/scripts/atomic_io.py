"""Atomic file writes (tempfile + rename).

Fork: the generic half of upstream's codex_io.py, kept when the Claude-only
cut deleted the Codex adapters; keep-warm and cache_policy write through it.
"""
from __future__ import annotations

import json
import os
import tempfile
from pathlib import Path
from typing import Any


def atomic_write(path: Path, content: str, mode: int = 0o600, *, crlf: bool = False,
                 replace_symlink: bool = False) -> None:
    """Write content to path atomically via tempfile+rename.

    ``crlf`` converts ``\\n`` to ``\\r\\n`` first. A symlinked *path* is
    followed and its target replaced, unless ``replace_symlink=True`` asks to
    replace the link itself (never write through it to a chosen target).
    """
    if crlf:
        content = content.replace("\n", "\r\n")
    write_path = path if replace_symlink or not path.is_symlink() else path.resolve(strict=False)
    write_path.parent.mkdir(parents=True, exist_ok=True)
    fd, tmp_name = tempfile.mkstemp(prefix=f".{write_path.name}.", dir=str(write_path.parent), text=True)
    try:
        with os.fdopen(fd, "w", encoding="utf-8", newline="") as handle:
            handle.write(content)
        os.chmod(tmp_name, mode)
        os.replace(tmp_name, write_path)
    except BaseException:
        try:
            os.unlink(tmp_name)
        except OSError:
            pass
        raise


def atomic_write_json(path: Path, data: Any, mode: int = 0o600,
                      replace_symlink: bool = False) -> None:
    """Serialize data as JSON and write to path atomically."""
    atomic_write(path, json.dumps(data, indent=2, sort_keys=False) + "\n", mode=mode,
                 replace_symlink=replace_symlink)
