"""Replay real PostToolUse calls through Python and through `toidx hook`.

Rebuilds PostToolUse / PostToolUseFailure payloads from Claude Code
transcripts (~/.claude/projects/**/*.jsonl: an assistant `tool_use` block plus
the user record that carries its `tool_result` and `toolUseResult`), then runs
each one twice in fresh, throwaway homes: `python hooks/run.py
hooks/posttooluse_runner.py` and `toidx hook ...`. It compares the exit code,
stdout and the resulting databases and files (native/tests/hook_equivalence.py
`dump_state`, timestamps and random ids masked) and reports how many calls Go
answered itself and every difference.

Nothing is written outside a temp dir: tools are not re-run, only their
recorded results are fed to the hook. Edit/Write payloads name real files;
the hook only stats them (and hashes their path), it never writes them.

    python native/tests/posttool_replay.py path/to/toidx.exe [--projects DIR]
        [--limit N] [--per-tool N] [--since DAYS] [--show-diffs N]

Windows only (the native hook front door is Windows-only).
"""
import argparse
import json
import os
import random
import sys
import tempfile
import time
from collections import Counter, defaultdict
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_equivalence as eq  # noqa: E402


def _content_text(content):
    if isinstance(content, str):
        return content
    if isinstance(content, list):
        return "\n".join(b.get("text", "") for b in content if isinstance(b, dict) and b.get("type") == "text")
    return ""


def payloads_from_transcript(path):
    """Yield (tool_name, payload dict) for every tool call with a recorded result."""
    uses = {}
    try:
        lines = path.read_text(encoding="utf-8", errors="replace").splitlines()
    except OSError:
        return
    for line in lines:
        try:
            rec = json.loads(line)
        except ValueError:
            continue
        if not isinstance(rec, dict):
            continue
        msg = rec.get("message") if isinstance(rec.get("message"), dict) else {}
        content = msg.get("content")
        if rec.get("type") == "assistant" and isinstance(content, list):
            for block in content:
                if isinstance(block, dict) and block.get("type") == "tool_use" and block.get("id"):
                    uses[block["id"]] = (block.get("name"), block.get("input"))
        elif rec.get("type") == "user" and isinstance(content, list):
            for block in content:
                if not (isinstance(block, dict) and block.get("type") == "tool_result"):
                    continue
                use = uses.pop(block.get("tool_use_id"), None)
                if use is None:
                    continue
                name, tool_input = use
                base = {"session_id": rec.get("sessionId", ""), "transcript_path": str(path),
                        "cwd": rec.get("cwd", ""), "tool_name": name, "tool_input": tool_input,
                        "tool_use_id": block.get("tool_use_id")}
                if rec.get("agentId"):
                    base["agent_id"] = rec["agentId"]
                if block.get("is_error"):
                    base.update(hook_event_name="PostToolUseFailure", error=_content_text(block.get("content")))
                else:
                    result = rec.get("toolUseResult")
                    base.update(hook_event_name="PostToolUse",
                                tool_response=result if result is not None else block.get("content"))
                yield name, base


def collect(projects, since_days, per_tool, limit, seed):
    cutoff = time.time() - since_days * 86400
    files = [p for p in projects.rglob("*.jsonl") if p.stat().st_mtime >= cutoff]
    by_tool = defaultdict(list)
    for p in files:
        for name, payload in payloads_from_transcript(p):
            key = name if isinstance(name, str) and not name.startswith("mcp__") else "mcp__*"
            if payload["hook_event_name"] == "PostToolUseFailure":
                key += " (failure)"
            by_tool[key].append(payload)
    rng = random.Random(seed)
    picked = []
    for key in sorted(by_tool):
        items = by_tool[key]
        rng.shuffle(items)
        picked.extend(items[:per_tool])
    rng.shuffle(picked)
    return picked[:limit], {k: len(v) for k, v in by_tool.items()}


def main():
    ap = argparse.ArgumentParser(description=__doc__.split("\n\n")[0])
    ap.add_argument("toidx")
    ap.add_argument("--projects", default=str(Path.home() / ".claude" / "projects"))
    ap.add_argument("--limit", type=int, default=400)
    ap.add_argument("--per-tool", type=int, default=60)
    ap.add_argument("--since", type=float, default=14.0, help="transcripts modified in the last N days")
    ap.add_argument("--seed", type=int, default=1)
    ap.add_argument("--show-diffs", type=int, default=10)
    args = ap.parse_args()

    toidx = Path(args.toidx).resolve()
    payloads, available = collect(Path(args.projects), args.since, args.per_tool, args.limit, args.seed)
    print(f"{len(payloads)} payloads replayed of {sum(available.values())} found:",
          ", ".join(f"{k}={v}" for k, v in sorted(available.items())))

    base = Path(tempfile.mkdtemp(prefix="posttool-replay-")).resolve()
    root = eq.build_root(base)
    out = base / "probe.json"
    trace = base / "trace.txt"
    clean = {k: v for k, v in os.environ.items() if not k.startswith(("TOKEN_OPTIMIZER", "CLAUDE", "PYTHON"))}
    clean.update(PROBE_OUT=str(out), TOKEN_OPTIMIZER_NO_PROC_SCAN="1", TOIDX_HOOK_TRACE=str(trace))

    counter = [0]

    def fresh_env():
        counter[0] += 1
        home = base / f"home-{counter[0]}"
        (home / "snap").mkdir(parents=True)
        env = dict(clean, USERPROFILE=str(home), HOME=str(home), TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"),
                   CLAUDE_PLUGIN_ROOT=str(root))
        eq.record(home, env)
        return home, env

    def mask(data, home):
        for s in (str(home), json.dumps(str(home))[1:-1]):
            data = data.replace(s.encode(), b"<home>")
        return data

    paths, diffs = Counter(), []
    t_py = t_go = 0.0
    for i, payload in enumerate(payloads):
        stdin = json.dumps(payload).encode("utf-8")
        res = []
        for cmd in ([sys.executable, str(root / "hooks" / "run.py"), eq.POSTTOOL],
                    [str(toidx), "hook", str(root / "hooks" / "run.py"), eq.POSTTOOL]):
            home, env = fresh_env()
            if trace.exists():
                trace.unlink()
            t0 = time.perf_counter()
            code, stdout, _ = eq.run(cmd, env, out, stdin)
            dt = time.perf_counter() - t0
            res.append((code, mask(stdout, home), eq.dump_state(home)))
            if cmd[0] == sys.executable:
                t_py += dt
            else:
                t_go += dt
        taken = trace.read_text().strip() if trace.exists() else "?"
        paths[taken] += 1
        if res[0] != res[1]:
            diffs.append((payload.get("tool_name"), taken, res[0], res[1]))
        if (i + 1) % 50 == 0:
            print(f"  {i + 1}/{len(payloads)} replayed, {len(diffs)} differences")

    print("toidx paths:", dict(paths))
    print(f"time: python {t_py:.1f} s, toidx {t_go:.1f} s")
    print(f"{len(diffs)} differences")
    for tool, taken, a, b in diffs[:args.show_diffs]:
        print(f"--- {tool} (toidx path {taken})")
        for label, x, y in (("exit", a[0], b[0]), ("stdout", a[1], b[1]), ("files", a[2]["files"], b[2]["files"])):
            if x != y:
                print(f"   {label}: python={x!r}\n   {' ' * len(label)}  toidx ={y!r}")
        for db in sorted(set(a[2]["db"]) | set(b[2]["db"])):
            if a[2]["db"].get(db) != b[2]["db"].get(db):
                print(f"   db {db}:\n     python={a[2]['db'].get(db)!r}\n     toidx ={b[2]['db'].get(db)!r}")
    return 1 if diffs else 0


if __name__ == "__main__":
    sys.exit(main())
