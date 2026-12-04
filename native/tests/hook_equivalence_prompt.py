"""Check `toidx hook` for UserPromptSubmit against hooks/run.py (Windows; run by CI).

Companion of hook_equivalence.py (its helpers are imported, not copied): every
scenario runs through `python hooks/run.py hooks/userpromptsubmit_runner.py`
and through `toidx hook`, each in its own fresh home, and the exit codes,
stdout and the dump of the home's files and databases must agree, as must the
path toidx took ("prompt-native": answered in Go, "fast": handed to Python).

    python native/tests/hook_equivalence_prompt.py path/to/toidx.exe
    python native/tests/hook_equivalence_prompt.py --record native/toidx/testdata/prompt
    python native/tests/hook_equivalence_prompt.py --check native/toidx/testdata/prompt

--record writes the golden fixtures TestPromptGolden replays (run.py side
only); --check re-records into a temp dir and fails when the committed ones
are stale. Scenarios that depend on the wall clock at replay time (marked
live_only) are compared live but not recorded.
"""
import json
import os
import re
import shutil
import subprocess
import sys
import tempfile
import time
from pathlib import Path

sys.path.insert(0, str(Path(__file__).resolve().parent))
import hook_equivalence as he  # noqa: E402

PROMPT = "hooks/userpromptsubmit_runner.py"
FIXTURE_DIR = he.REPO / "native" / "toidx" / "testdata" / "prompt"
SID = "eqprompt-session-1"
OTHER = "aaaaaaaa-1111-2222-3333-444444444444"
THIRD = "bbbbbbbb-1111-2222-3333-555555555555"
NATIVE = "prompt-native"


def prompt_root(base):
    """hook_equivalence.build_root plus the bundled price table the resume_lean credit and the cold-guard
    warning are priced from (without it both hand off to Python: no exact price card)."""
    root = he.build_root(base)
    shutil.copytree(he.REPO / "skills" / "token-optimizer" / "pricing", root / "skills" / "token-optimizer" / "pricing")
    return root


# ---- seeds ------------------------------------------------------------------------------------

def qdir(home):
    d = home / ".claude" / "token-optimizer"
    d.mkdir(parents=True, exist_ok=True)
    return d


def work_dir(home, name="proj"):
    d = home / "work" / name
    d.mkdir(parents=True, exist_ok=True)
    return d


def utime_ago(path, seconds):
    stamp = time.time() - seconds
    os.utime(path, (stamp, stamp))


def checkpoint(home, psid, body, sidecar=None, age_min=300, stamp="20261201-120000", trigger="stop"):
    d = qdir(home) / "checkpoints"
    d.mkdir(parents=True, exist_ok=True)
    md = d / f"{psid}-{stamp}-u0123456789abcdef-{trigger}.md"
    md.write_text(body, encoding="utf-8")
    utime_ago(md, age_min * 60)
    if sidecar is not None:
        js = md.with_suffix(".json")
        js.write_text(json.dumps(sidecar), encoding="utf-8")
        utime_ago(js, age_min * 60)
    return md


def usage(inp, cache_read=0, out=200):
    return {"input_tokens": inp, "cache_read_input_tokens": cache_read, "cache_creation_input_tokens": 0,
            "output_tokens": out}


def user_row(text, t):
    return {"type": "user", "timestamp": f"2026-11-30T10:{t // 60:02d}:{t % 60:02d}.000Z", "message": {"content": text}}


def assistant_row(text, t, tokens, ts=None, **extra):
    return {"type": "assistant", "timestamp": ts or f"2026-11-30T10:{t // 60:02d}:{t % 60:02d}.500Z",
            "message": {"model": "claude-opus-5-5", "content": [{"type": "text", "text": text}] + extra.pop("blocks", []),
                        "usage": tokens}, **extra}


SHORT = [user_row("run the build", 0), assistant_row("Running it now.", 5, usage(1200, 8000, 50))]
HEAVY = [user_row("port the parser", 0), assistant_row("We decided to use Go because it is faster.", 5, usage(150000, 60000)),
         user_row("now run the tests please", 30), assistant_row("Running the tests.", 40, usage(152000, 62000))]


def retries():
    rows = [user_row("run the build", 0)]
    for i in range(1, 4):
        rows.append(assistant_row("", i, usage(1000 + i, 5000), blocks=[{"type": "tool_use", "id": f"b{i}", "name": "Bash",
                                                                         "input": {"command": f"make {i}"}}]))
        rows.append({"type": "user", "timestamp": f"2026-11-30T10:00:0{i}.800Z",
                     "message": {"content": [{"type": "tool_result", "tool_use_id": f"b{i}",
                                              "content": "error: boom", "is_error": True}]}})
    return rows


def session(home, lines=SHORT, cache=None, cache_age=300, transcript_age=None, sid=SID, with_cache=True, trends=False):
    """The session's transcript, quality cache and throttle marker. transcript_age None: older than the cache."""
    proj = home / ".claude" / "projects" / "proj"
    proj.mkdir(parents=True, exist_ok=True)
    transcript = proj / f"{sid}.jsonl"
    transcript.write_text("".join(json.dumps(r) + "\n" for r in lines), encoding="utf-8")
    q = qdir(home)
    if with_cache:
        cache_file = q / f"quality-cache-{sid}.json"
        cache_file.write_text(json.dumps(cache if cache is not None else {"score": 90}), encoding="utf-8")
        marker = q / f".quality-cache-throttle-{sid}"
        marker.write_text("")
        for f in (cache_file, marker):
            utime_ago(f, cache_age)
    utime_ago(transcript, cache_age + 3600 if transcript_age is None else transcript_age)
    if trends:
        env = {k: v for k, v in os.environ.items() if not k.startswith(("TOKEN_OPTIMIZER", "CLAUDE", "PYTHON"))}
        env.update(TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"), USERPROFILE=str(home), HOME=str(home))
        subprocess.run([sys.executable, "-c", "import sys; sys.path.insert(0, sys.argv[1]); import measure;"
                        " measure._init_trends_db().close()", str(he.SHARED["scripts"])],
                       env=env, check=True, capture_output=True, timeout=120)
    work_dir(home)
    return transcript


def prompt_payload(text, sid=SID, **extra):
    return dict({"hook_event_name": "UserPromptSubmit", "session_id": sid,
                 "transcript_path": f"<home:json>/.claude/projects/proj/{sid}.jsonl",
                 "cwd": "<home:json>/work/proj", "prompt": text}, **extra)


def combine(*setups):
    def go(home):
        for s in setups:
            s(home)
    return go


def target_transcript(psid=OTHER, tokens=20_000, ts="2026-11-30T09:00:00.000Z"):
    """The transcript of the prior session a resume reconstructs: its last turn sizes the avoided reload."""
    def go(home):
        proj = home / ".claude" / "projects" / "proj"
        proj.mkdir(parents=True, exist_ok=True)
        (proj / f"{psid}.jsonl").write_text(
            json.dumps(assistant_row("Done.", 5, usage(10, tokens), ts=ts)) + "\n", encoding="utf-8")
    return go


def prior_checkpoint(psid=OTHER, task="Port the keepwarm scheduler", body=None, modified=True, age_min=300, reads=True,
                     quality=True, decisions=True, stamp="20261201-120000", name="proj"):
    def go(home):
        proj = work_dir(home, name)
        sidecar = {"session_id": psid, "active_task": task, "topic": "keepwarm",
                   "git": {"branch": "main"}}
        if modified:
            sidecar["modified_files"] = [{"path": str(proj / "src" / "sched.py")}]
        if reads:
            sidecar["recent_reads"] = [str(proj / "notes.txt")]
        if decisions:
            sidecar["decisions"] = ["use a pure Go driver", "keep the spool format"]
        if quality:
            sidecar["quality"] = {"grade": "A", "score": 91.5,
                                  "breakdown": {"context_fill_degradation": {"fill_pct": 12.4}}}
        checkpoint(home, psid, body or "# Checkpoint\nkeepwarm scheduler native binary parser\n", sidecar,
                   age_min=age_min, stamp=stamp)
    return go


def config(**flags):
    def go(home):
        (qdir(home) / "config.json").write_text(json.dumps(flags), encoding="utf-8")
    return go


# ---- scenarios -------------------------------------------------------------------------------------

def prompt_payloads():
    """(name, [stdin bytes, ...], setup(home) or None, path toidx must take on the last call, extra env,
    live_only)."""
    js = he.js

    def one(name, payload, path, setup=None, env=None, live_only=False):
        data = payload if isinstance(payload, bytes) else js(payload)
        return (name, [data], setup, path, env, live_only)

    def seq(name, payloads, path, setup=None, env=None, live_only=False):
        return (name, [p if isinstance(p, bytes) else js(p) for p in payloads], setup, path, env, live_only)

    keep = "keepwarm scheduler native binary"
    teaser = "keepwarm tokenizer rendering"
    resume = "continue where we left off with the keepwarm scheduler"
    cold_old = "2026-11-30T08:00:00.000Z"
    big = [user_row("hello", 0), assistant_row("Hi.", 5, usage(10, 500_000), ts=cold_old)]
    small_old = [user_row("hello", 0), assistant_row("Hi.", 5, usage(10, 100_000), ts=cold_old)]
    big_1h = [user_row("hello", 0), assistant_row("Hi.", 5, dict(
        usage(10, 400_000), cache_creation_input_tokens=100_000,
        cache_creation={"ephemeral_1h_input_tokens": 100_000, "ephemeral_5m_input_tokens": 0}), ts=cold_old)]
    recent_big = [user_row("hello", 0), assistant_row(
        "Hi.", 5, usage(10, 500_000), ts=time.strftime("%Y-%m-%dT%H:%M:%S.000Z", time.gmtime(time.time() - 60)))]
    return [
        # the consent gate
        one("prompt, opted out", prompt_payload(keep), NATIVE,
            combine(config(enterprise_consent_shown=False, v5_welcome_shown=False), session_setup(SHORT))),
        # the quality tick (quality-cache --warn)
        one("prompt, throttled quality cache and an unchanged transcript", prompt_payload("run it"), NATIVE,
            session_setup(SHORT, cache_age=30)),
        one("prompt, quality tick on a stale cache (short session)", prompt_payload("run it"), NATIVE,
            session_setup(SHORT)),
        one("prompt, quality tick when the transcript is newer than a young cache", prompt_payload("run it"), NATIVE,
            session_setup(SHORT, cache_age=90, transcript_age=0)),
        one("prompt, quality tick takes a progressive checkpoint (20 percent fill)", prompt_payload("run it"), NATIVE,
            session_setup(HEAVY)),
        one("prompt, quality tick, retry loop warns", prompt_payload("run it"), NATIVE,
            session_setup(retries(), trends=True)),
        one("prompt, quality tick with an old cache that holds only a score", prompt_payload("run it"), NATIVE,
            session_setup(SHORT, cache={"score": 55, "last_measured_score": 55})),
        one("prompt, quality cache missing (the 2 s bootstrap)", prompt_payload("run it"), NATIVE,
            session_setup(SHORT, with_cache=False)),
        one("prompt, no transcript path", {"hook_event_name": "UserPromptSubmit", "session_id": SID, "prompt": "run it"},
            "fast", session_setup(SHORT)),
        one("prompt, transcript missing", prompt_payload("run it"), NATIVE,
            lambda home: (qdir(home) / f"quality-cache-{SID}.json").write_text('{"score": 90}')),
        one("prompt, transcript not written yet (its project folder does not exist)",
            prompt_payload("run it", transcript_path=f"<home:json>/.claude/projects/fresh/{SID}.jsonl"), NATIVE,
            lambda home: work_dir(home)),
        # the continuity hint
        one("prompt, hint teaser", prompt_payload(teaser), NATIVE, combine(session_setup(SHORT, cache_age=30), prior_checkpoint())),
        one("prompt, hint block with decisions, files and quality", prompt_payload(keep), NATIVE,
            combine(session_setup(SHORT, cache_age=30), prior_checkpoint())),
        one("prompt, hint block without files", prompt_payload(keep), NATIVE,
            combine(session_setup(SHORT, cache_age=30), prior_checkpoint(modified=False, quality=False, decisions=False))),
        seq("prompt, hint twice in one session (the second is silent)", [prompt_payload(keep), prompt_payload(keep)], NATIVE,
            combine(session_setup(SHORT, cache_age=30), prior_checkpoint())),
        seq("prompt, hint then a different topic of the same prior session", [prompt_payload(keep), prompt_payload(teaser)],
            NATIVE, combine(session_setup(SHORT, cache_age=30), prior_checkpoint())),
        one("prompt, hint lists the other sessions", prompt_payload(keep), NATIVE,
            combine(session_setup(SHORT, cache_age=30), prior_checkpoint(),
                    prior_checkpoint(THIRD, task="Port the keepwarm spool", body="keepwarm scheduler spool\n",
                                     age_min=400, stamp="20261201-110000"))),
        one("prompt, hint of another project is filtered out", prompt_payload(keep, cwd="<home:json>/work/elsewhere"),
            NATIVE, combine(session_setup(SHORT, cache_age=30), prior_checkpoint())),
        one("prompt, hint older than seven days is gone", prompt_payload(keep), NATIVE,
            combine(session_setup(SHORT, cache_age=30), prior_checkpoint(age_min=60 * 24 * 8))),
        one("prompt, no word in common with the checkpoints", prompt_payload("render the sidebar widget"), NATIVE,
            combine(session_setup(SHORT, cache_age=30), prior_checkpoint())),
        seq("prompt, slash command and task notification are silent",
            [prompt_payload("/clear"), prompt_payload("<task-notification>keepwarm scheduler native binary</task-notification>")],
            NATIVE, combine(session_setup(SHORT, cache_age=30), prior_checkpoint())),
        one("prompt, system reminder in front of the prompt", prompt_payload("<system-reminder>x</system-reminder> " + keep),
            NATIVE, combine(session_setup(SHORT, cache_age=30), prior_checkpoint())),
        one("prompt, hint with a non-ASCII project folder", prompt_payload(keep, cwd="<home:json>/work/Ünal"), NATIVE,
            combine(session_setup(SHORT, cache_age=30), prior_checkpoint(name="Ünal"))),
        # the lean resume (build_lean_resume_context and the resume_lean credit)
        one("prompt, resume: lean block, the avoided reload is too small to credit", prompt_payload(resume), NATIVE,
            combine(session_setup(SHORT, cache_age=30), prior_checkpoint(), target_transcript(tokens=20_000))),
        one("prompt, resume: lean block books the resume_lean credit", prompt_payload(resume), NATIVE,
            combine(session_setup(SHORT, cache_age=30, trends=True), prior_checkpoint(), target_transcript(tokens=200_000))),
        seq("prompt, resume twice in one session (one block, one credit)", [prompt_payload(resume), prompt_payload(resume)], NATIVE,
            combine(session_setup(SHORT, cache_age=30, trends=True), prior_checkpoint(), target_transcript(tokens=200_000))),
        one("prompt, resume names the session (confident footer)",
            prompt_payload("what happened in session aaaaaaaa-1111-2222-3333-444444444444"), NATIVE,
            combine(session_setup(SHORT, cache_age=30), prior_checkpoint(), target_transcript())),
        one("prompt, resume names a bare UUID (conditional footer)",
            prompt_payload("check aaaaaaaa-1111-2222-3333-444444444444 again"), NATIVE,
            combine(session_setup(SHORT, cache_age=30), prior_checkpoint(), target_transcript())),
        one("prompt, resume: a vague request about a day-old session finds nothing", prompt_payload("continue where we left off"),
            NATIVE, combine(session_setup(SHORT, cache_age=30), prior_checkpoint(age_min=60 * 24), target_transcript())),
        one("prompt, resume: a session of another project is not reopened", prompt_payload(resume, cwd="<home:json>/work/elsewhere"),
            NATIVE, combine(session_setup(SHORT, cache_age=30), prior_checkpoint(), target_transcript())),
        one("prompt, resume without a transcript of the target goes to Python (working-set credit)", prompt_payload(resume),
            "fast", combine(session_setup(SHORT, cache_age=30), prior_checkpoint())),
        # the cold-session guard
        one("prompt, cold guard: an old session with a small context passes", prompt_payload("hello again"), NATIVE,
            session_setup(small_old, cache_age=30)),
        one("prompt, cold guard: a cold session with a big context warns", prompt_payload("hello again"), NATIVE,
            session_setup(big, cache_age=30, trends=True)),
        seq("prompt, cold guard: the same idle gap is told once", [prompt_payload("hello again"), prompt_payload("and again")],
            NATIVE, session_setup(big, cache_age=30, trends=True)),
        one("prompt, cold guard: a 1h cache prices the re-read at the 1h write rate", prompt_payload("hello again"),
            NATIVE, session_setup(big_1h, cache_age=30, trends=True)),
        one("prompt, cold guard off", prompt_payload("hello again"), NATIVE, session_setup(big, cache_age=30),
            env={"TOKEN_OPTIMIZER_COLD_GUARD": "off"}),
        one("prompt, cold guard: a recent session with a big context passes", prompt_payload("hello again"), NATIVE,
            session_setup(recent_big, cache_age=30), live_only=True),
        # other switches and shapes
        one("prompt, verbosity steer on goes to Python", prompt_payload("run it"), "fast", session_setup(SHORT, cache_age=30),
            env={"TOKEN_OPTIMIZER_VERBOSITY_STEER": "1"}),
        one("prompt, not a local host goes to Python", prompt_payload("run it"), "fast", session_setup(SHORT, cache_age=30),
            env={"CLAUDE_CODE_CONTAINER_ID": "box-1"}),
        one("prompt, empty stdin", b"", "fast"),
        one("prompt, payload that is not an object", b"[1, 2]", "fast"),
    ]


def session_setup(lines, **kw):
    return lambda home: session(home, lines, **kw)


# ---- running ----------------------------------------------------------------------------------------

def clean_env():
    return {k: v for k, v in os.environ.items() if not k.startswith(("TOKEN_OPTIMIZER", "CLAUDE", "PYTHON"))}


IDLE_RE = re.compile(rb"idle \d+h \d+m")
RESUME_NAME_RE = re.compile(r"(once-resume-)[0-9a-f]{16}")
TOLD_AT_RE = re.compile(r'"told_at":[0-9.eE+-]+')


def norm_out(data):
    """The cold-session text names the idle time, which moves with the clock."""
    return IDLE_RE.sub(b"idle <h>h <m>m", data)


def norm_state(state, expected):
    """Values that differ by construction between two homes: the once-resume marker is named
    by a hash of the block text (which holds the home path), and the cold-guard marker holds
    a float timestamp (a hand-off to Python, which Go never replays, masks the whole marker)."""
    files = []
    for name, value in state["files"]:
        name = RESUME_NAME_RE.sub(r"\1<h>", name)
        if "cold-guard/" in name:
            if expected == "fast" or isinstance(value, int):
                # an int is the file's size, which moves with the digits of repr(time.time()) in told_at
                # (the marker's text itself is checked by TestUPSColdGuardWarn)
                value = "<marker>"
            elif isinstance(value, str):
                value = TOLD_AT_RE.sub('"told_at":"<t>"', value)
        files.append((name, value))
    return dict(state, files=files)


def masked_state(home, expected="prompt-native"):
    return norm_state(he.fx_mask_tree(he.dump_state(home), {"home": home}), expected)


def prompt_checks(toidx, base, root, clean, out, trace):
    failures = 0
    counter = [0]

    def env_for(setup, extra):
        counter[0] += 1
        home = base / f"prompt-home-{counter[0]}"
        (home / "snap").mkdir(parents=True)
        env = dict(clean, USERPROFILE=str(home), HOME=str(home), TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"),
                   CLAUDE_PLUGIN_ROOT=str(root), **(extra or {}))
        he.record(home, env)
        if setup:
            setup(home)
        return home, env

    def mask(data, home):
        # every spelling of the home path: plain, JSON-escaped, and the doubly escaped form of a
        # repr() inside JSON (the hint's Files line)
        for s, _suffix in he.fx_variants(home):
            data = data.replace(s.encode(), b"<home>")
        return norm_out(data)

    def both_seq(payloads, setup, extra, expected):
        results, taken, cut = [], "?", []
        for cmd in ([sys.executable, str(root / "hooks" / "run.py"), PROMPT],
                    [str(toidx), "hook", str(root / "hooks" / "run.py"), PROMPT]):
            home, env = env_for(setup, extra)
            codes, outs, errs = [], [], []
            for stdin in payloads:
                if trace.exists():
                    trace.unlink()
                code, stdout, _seen = he.run(cmd, env, out, he.expand_home(stdin, home), errs)
                codes.append(code)
                outs.append(mask(stdout, home))
                taken = trace.read_text().strip() if trace.exists() else "?"
            cut.append(any(he.timing_cut(e) for e in errs))
            results.append((codes, outs, masked_state(home, expected)))
        return results[0], results[1], taken, cut

    he.shared_work(base)
    slow = []
    for name, stdins, setup, expected, extra, _live in prompt_payloads():
        attempt = 0
        while True:
            attempt += 1
            a, b, taken, cut = both_seq(stdins, setup, extra, expected)
            same = a == b and taken == expected
            if same or attempt >= (5 if any(cut) else 2):
                break
        if not same and any(cut):
            slow.append(name)
            print(f"SLOW {name}: a runner budget notice in the last of {attempt} tries; not compared")
            continue
        failures += not same
        print(f"{'ok  ' if same else 'DIFF'} {name}: path={taken} stdout={sum(len(o) for o in a[1])}B")
        if not same:
            print("   expected path:", expected)
            he.show_state_diff(a, b)
    if len(slow) > 3:
        failures += 1
        print(f"DIFF prompt: {len(slow)} scenarios hit a runner budget: {slow}")
    return failures


# ---- fixtures -----------------------------------------------------------------------------------------

def record_fixtures(outdir):
    base = he.golden_prepare()
    root = prompt_root(base)
    clean = clean_env()
    clean.update(TOKEN_OPTIMIZER_NO_PROC_SCAN="1")
    work = he.shared_work(base)
    outdir.mkdir(parents=True, exist_ok=True)
    for old in outdir.glob("*.json"):
        old.unlink()
    slugs = set()
    for name, stdins, setup, expected, extra, live_only in prompt_payloads():
        if live_only:
            continue
        home = base / "home"
        roots = {"home": home, "work": work, "plugin": root}
        for attempt in range(1, 6):
            he.golden_rmchild(base, "home")
            (home / "snap").mkdir(parents=True)
            env = dict(clean, USERPROFILE=str(home), HOME=str(home), TOKEN_OPTIMIZER_SNAPSHOT_DIR=str(home / "snap"),
                       CLAUDE_PLUGIN_ROOT=str(root), **(extra or {}))
            if setup:
                setup(home)
            pre = he.fx_snapshot(home, roots, time.time())
            codes, outs, notices = [], [], []
            for stdin in stdins:
                proc = subprocess.run([sys.executable, str(root / "hooks" / "run.py"), PROMPT],
                                      input=he.expand_home(stdin, home), capture_output=True, env=env, timeout=120)
                codes.append(proc.returncode)
                outs.append(he.fx_bytes(norm_out(proc.stdout.replace(b"\r\n", b"\n")), roots))
                notices += he.budget_notices(proc.stderr)
            state = he.dump_state(home)
            he.golden_mask_columns(state, home)
            state = norm_state(he.fx_mask_tree(state, roots), expected)
            state["files"] = sorted(state["files"])
            state["db"] = dict(sorted(state["db"].items()))
            if not notices:
                break
            print(f"retry {name} (try {attempt}): " + " | ".join(notices))
        else:
            raise SystemExit(f"recording {name}: a runner budget notice in 5 tries")
        slug = re.sub(r"[^a-z0-9]+", "-", name.lower()).strip("-")
        while slug in slugs:
            slug += "-x"
        slugs.add(slug)
        fixture = {"name": name, "golden_base": 2, "expected_path": expected, "env": extra or {},
                   "payloads": [he.fx_bytes(he.expand_home(s, home), roots) for s in stdins], "pre": pre,
                   "codes": codes, "stdouts": outs, "state": state}
        text = json.dumps(fixture, indent=1, ensure_ascii=False)
        fixture["windows_only"] = sys.platform == "win32" and any(
            mark in text for mark in ("<work", "<home", "<plugin", "<measure>", "\\r\\n", "\\\\"))
        (outdir / f"{slug}.json").write_bytes((json.dumps(fixture, indent=1, ensure_ascii=False) + "\n").encode())
        print(f"recorded {slug}: path={expected}")
    for child in he.GOLDEN_CHILDREN:
        he.golden_rmchild(base, child)
    return 0


def check_fixtures(committed, fresh=None):
    if fresh is None:
        fresh = Path(tempfile.mkdtemp()).resolve() / "prompt"
        record_fixtures(fresh)
    names = sorted({p.name for p in committed.glob("*.json")} | {p.name for p in fresh.glob("*.json")})
    stale = []
    for n in names:
        a, b = committed / n, fresh / n
        if not a.exists() or not b.exists() or json.loads(a.read_bytes()) != json.loads(b.read_bytes()):
            stale.append(n)
    for n in stale:
        print(f"STALE {n}")
    print("fixtures up to date" if not stale else
          f"{len(stale)} stale fixture(s): regenerate with python native/tests/hook_equivalence_prompt.py --record {committed}")
    return 1 if stale else 0


def main():
    sys.stdout.reconfigure(line_buffering=True)
    if len(sys.argv) >= 3 and sys.argv[1] == "--record":
        return record_fixtures(Path(sys.argv[2]).resolve())
    if len(sys.argv) >= 3 and sys.argv[1] == "--check":
        return check_fixtures(Path(sys.argv[2]).resolve(), Path(sys.argv[3]).resolve() if len(sys.argv) > 3 else None)
    toidx = Path(sys.argv[1]).resolve()
    base = Path(tempfile.mkdtemp()).resolve()
    root = prompt_root(base)
    out = base / "probe.json"
    trace = base / "trace.txt"
    clean = clean_env()
    clean.update(TOKEN_OPTIMIZER_NO_PROC_SCAN="1", TOIDX_HOOK_TRACE=str(trace), PROBE_OUT=str(out))
    failures = prompt_checks(toidx, base, root, clean, out, trace)
    print("OK" if not failures else f"FAILED ({failures})")
    return 1 if failures else 0


if __name__ == "__main__":
    sys.exit(main())
