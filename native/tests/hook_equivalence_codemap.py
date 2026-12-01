"""Check the native SubagentStart code-map hint against hooks/run.py (Windows; run by CI).

`toidx hook run.py skills/token-optimizer/scripts/codemap_hint.py` answers a SubagentStart
payload itself when it is certain of codemap_hint.main()'s outcome (native/toidx/ch_hint.go).
Compare only (the index file name hashes the project path, so a recording would not replay on
another machine): each scenario runs twice, through `python hooks/run.py ...` and through
`toidx hook ...`, in fresh homes, and compares exit codes, stdout and a dump of the home,
plus the path toidx took ("codemap-native", or "fast" when it handed the call to Python).

    python native/tests/hook_equivalence_codemap.py path/to/toidx.exe

The code-map index a scenario needs is written by hand (meta + files, what the hint reads),
so no `codemap.py refresh` runs. The driver comes from hook_equivalence_guard.py.
"""
import hashlib
import os
import sqlite3
import sys
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_equivalence as he  # noqa: E402
import hook_equivalence_guard as hg  # noqa: E402

CODEMAP = "skills/token-optimizer/scripts/codemap_hint.py"
ON = {"TOKEN_OPTIMIZER_CODEMAP_HINT": "1"}
PROJ = {}  # project dirs under the shared work dir, set by prep()


def prep(base):
    work = he.shared_work(base)
    code = work / "proj"
    (code / ".git").mkdir(parents=True, exist_ok=True)
    (code / "main.py").write_text("x = 1\n", encoding="utf-8")
    (code / "lib").mkdir(exist_ok=True)
    (code / "lib" / "util.js").write_text("export const a = 1;\n", encoding="utf-8")
    plain = work / "plain"
    (plain / ".git").mkdir(parents=True, exist_ok=True)
    (plain / "README.md").write_text("# readme\n", encoding="utf-8")
    for p in [work / "proj" / "main.py", work / "proj" / "lib" / "util.js", plain / "README.md"]:
        os.utime(p, ns=(he.WORK_MTIME_NS, he.WORK_MTIME_NS))
    PROJ.update(code=code.resolve(), plain=plain.resolve())
    return work


def index_path(home, root):
    digest = hashlib.sha256(str(root).encode("utf-8", "replace")).hexdigest()[:16]
    return home / "snap" / "codemap" / f"{digest}-bounded-v1.db"


def seed_index(complete="1", paths=("lib/util.js", "main.py"), lock_age=None, root_key="code"):
    def setup(home):
        db = index_path(home, PROJ[root_key])
        db.parent.mkdir(parents=True, exist_ok=True)
        conn = sqlite3.connect(db)
        conn.executescript("CREATE TABLE meta (k TEXT PRIMARY KEY, v TEXT);"
                           "CREATE TABLE files (fid INTEGER PRIMARY KEY, path TEXT UNIQUE);")
        conn.execute("INSERT INTO meta VALUES ('schema', '2')")
        conn.execute("INSERT INTO meta VALUES ('complete', ?)", (complete,))
        conn.executemany("INSERT INTO files (path) VALUES (?)", [(p,) for p in paths])
        conn.commit()
        conn.close()
        if lock_age is not None:
            lock = db.with_suffix(".building")
            lock.write_text("1", encoding="utf-8")
            t = lock.stat().st_mtime - lock_age
            os.utime(lock, (t, t))
    return setup


def payload(cwd, sid="eq-cm", agent="agent-1", agent_type="general-purpose", **extra):
    p = {"hook_event_name": "SubagentStart", "session_id": sid, "agent_id": agent, "agent_type": agent_type,
         "cwd": str(cwd)}
    p.update(extra)
    return he.js(p)


def scenarios():
    """(name, [stdin bytes, ...], setup(home) or None, path toidx must take, extra env or None)"""
    out = []

    def one(name, stdins, expected, setup=None, env=None):
        out.append((name, stdins if isinstance(stdins, list) else [stdins], setup, expected, env))

    native, fast = "codemap-native", "fast"
    code, plain = PROJ["code"], PROJ["plain"]
    one("hint off by default", payload(code), native, seed_index())
    one("hint off by env", payload(code), native, seed_index(), env={"TOKEN_OPTIMIZER_CODEMAP_HINT": "0"})
    one("codemap off", payload(code), native, seed_index(),
        env={"TOKEN_OPTIMIZER_CODEMAP_HINT": "1", "TOKEN_OPTIMIZER_CODEMAP": "0"})
    one("empty payload", b"{}", native, None, ON)
    one("hint for a code project", payload(code), native, seed_index(), ON)
    one("hint once per session and agent", [payload(code), payload(code)], native, seed_index(), ON)
    one("another agent of the session is hinted", [payload(code), payload(code, agent="agent-2")], native, seed_index(), ON)
    one("another session is hinted", [payload(code), payload(code, sid="eq-cm-2")], native, seed_index(), ON)
    one("no agent id", payload(code, agent=""), native, seed_index(), ON)
    one("no session id", payload(code, sid=""), native, seed_index(), ON)
    one("agent type that never explores code", payload(code, agent_type="web-fetch"), native, seed_index(), ON)
    one("cwd inside the project", payload(code / "lib"), native, seed_index(), ON)
    one("project without code", payload(plain), native, seed_index(root_key="plain", paths=()), ON)
    one("cwd that does not exist", payload(code / "nope"), native, seed_index(), ON)
    one("cwd that is a file", payload(code / "main.py"), native, seed_index(), ON)
    one("no cwd", he.js({"hook_event_name": "SubagentStart", "session_id": "eq-cm", "agent_id": "a"}), native,
        seed_index(), ON)
    one("index without files", payload(code), native, seed_index(paths=()), ON)
    one("index being built (fresh lock)", payload(code), native, seed_index(complete="0", lock_age=10), ON)
    one("index missing", payload(code), fast, None, ON)
    one("index incomplete", payload(code), fast, seed_index(complete="0"), ON)
    one("index incomplete, stale lock", payload(code), fast, seed_index(complete="0", lock_age=900), ON)
    one("relative cwd", he.js({"session_id": "eq-cm", "agent_id": "a", "cwd": "proj"}), fast, seed_index(), ON)
    one("payload is a list", b"[1]", fast, seed_index(), ON)
    return out


def main_codemap():
    suite = hg.Suite("codemap", CODEMAP, [], he.REPO / "native" / "toidx" / "testdata" / "codemap", scenarios,
                     "codemap-native", prep=prep)
    if len(sys.argv) < 2 or sys.argv[1].startswith("--"):
        raise SystemExit("usage: hook_equivalence_codemap.py path/to/toidx.exe (compare only)")
    failures = hg.compare(suite, Path(sys.argv[1]).resolve())
    print("OK" if not failures else f"FAILED ({failures})")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main_codemap())
