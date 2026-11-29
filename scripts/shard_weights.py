"""Rebuild tests/shard_weights.json from CI JUnit reports.

Usage:
    gh run download <tests-run-id> -R <repo> -p 'junit-*' -D <dir>
    python scripts/shard_weights.py <dir>

Each job of tests.yml uploads junit/parallel.xml and junit/serial.xml as the
artifact junit-<os>-<python>-<shard>. Seconds are summed per test file within
one OS/Python pair, and the slowest pair wins, so the split balances the
slowest runner (Windows). Files that took under 0.05 s get 0.05.
"""
from __future__ import annotations

import json
import sys
import xml.etree.ElementTree as ET
from pathlib import Path

REPO = Path(__file__).resolve().parent.parent
OUT = REPO / "tests" / "shard_weights.json"


def _test_file(classname: str) -> str | None:
    parts = classname.split(".")
    for i, part in enumerate(parts):
        if part.startswith("test_"):
            return "/".join(parts[: i + 1]) + ".py"
    return None


def main(root: str) -> int:
    per_pair: dict[str, dict[str, float]] = {}
    for xml in Path(root).rglob("*.xml"):
        job = xml.parent.name  # junit-<os>-<python>-<shard>
        pair = job.rsplit("-", 1)[0]
        totals = per_pair.setdefault(pair, {})
        for case in ET.parse(xml).getroot().iter("testcase"):
            name = _test_file(case.get("classname", ""))
            if name:
                totals[name] = totals.get(name, 0.0) + float(case.get("time") or 0)
    if not per_pair:
        print("no JUnit reports under", root, file=sys.stderr)
        return 1
    weights: dict[str, float] = {}
    for totals in per_pair.values():
        for name, secs in totals.items():
            weights[name] = max(weights.get(name, 0.0), secs)
    data = {k: max(0.05, round(v, 2)) for k, v in sorted(weights.items()) if (REPO / k).exists()}
    OUT.write_text(json.dumps(data, indent=1) + "\n", encoding="utf-8")
    print(f"{len(data)} files from {len(per_pair)} OS/Python pairs -> {OUT.relative_to(REPO)}")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1] if len(sys.argv) > 1 else "."))
