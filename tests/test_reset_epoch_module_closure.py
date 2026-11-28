"""Install closure for the reset-epoch module (K2).

session_store.py and read_cache.py import `reset_epoch` as a plain sibling
module. The runtime tree that ships those two files must ship the sibling
too, or the read-cache hook fails to import at runtime.
"""
import re
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
TREES = (
    ROOT / "skills/token-optimizer/scripts",
)
MODULE = "reset_epoch"


def test_every_tree_that_imports_it_ships_it():
    pat = re.compile(rf"^\s*from {MODULE} import ", re.M)
    for tree in TREES:
        importers = [p.name for p in tree.glob("*.py") if pat.search(p.read_text(encoding="utf-8"))]
        assert sorted(importers) == ["read_cache.py", "session_store.py"], (tree, importers)
        assert (tree / f"{MODULE}.py").is_file(), tree
