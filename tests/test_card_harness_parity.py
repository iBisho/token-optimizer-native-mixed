"""Card parity: verify _estimate_before_after_savings produces a CORRECT and
never-overstated number for Claude Code and Cowork.

The card prices whatever is in session_log, so correctness depends on the
session_log shape the Claude parser writes.

The card's _session_token_vector assumes:
  input_tokens = TOTAL billed input (fresh + cache_read + cache_write)
  cache_hit_rate = cache_read / input_tokens
  cache_create_5m + cache_create_1h = cache_write

If input_tokens includes cache_write but the cache_create columns are 0, the
vector would set cw=0 and overcount fresh by cw. That overprices the actual
arm, so savings are UNDERSTATED, never overstated.

Run: python3 -m pytest tests/test_card_harness_parity.py -v
"""
from __future__ import annotations

from _activity_fixtures import stamp_activity
import json
import sys
import tempfile
from datetime import datetime, timedelta
from pathlib import Path

import pytest

REPO = Path(__file__).resolve().parent.parent
SCRIPTS = REPO / "skills" / "token-optimizer" / "scripts"


@pytest.fixture()
def m(monkeypatch):
    """Load measure.py fresh with a tmp snapshot/trends dir."""
    tmp = Path(tempfile.mkdtemp(prefix="to-card-parity-"))
    monkeypatch.setenv("TOKEN_OPTIMIZER_SNAPSHOT_DIR", str(tmp))
    # Isolate from the host's real ~/.claude: the card walks CLAUDE_DIR/projects
    # and the state dirs under claude_home(). The override is honored only when
    # the directory exists (runtime_env.claude_home), so create it first.
    claude_dir = tmp / "claude"
    claude_dir.mkdir(parents=True, exist_ok=True)
    monkeypatch.setenv("CLAUDE_CONFIG_DIR", str(claude_dir))
    sys.path.insert(0, str(SCRIPTS))
    if "measure" in sys.modules:
        del sys.modules["measure"]
    import measure as _m
    monkeypatch.setattr(_m, "SNAPSHOT_DIR", tmp)
    monkeypatch.setattr(_m, "TRENDS_DB", tmp / "trends.db")
    return _m


def _make_baseline(snapshot_dir: Path, *, bfi, bcr, bcw, bout, opus_share=0.95):
    """Write a baseline_state.json with a frozen typical session."""
    baseline = {
        "version": _get_baseline_version(),
        "activity_basis": 1,
        "typical_session": {
            "fresh_input": bfi,
            "cache_read": bcr,
            "cache_write": bcw,
            "output": bout,
        },
        "opus_share": opus_share,
        "opus_share_source": "pretool_baseline",
        "window": {"sessions_used": 50, "start": "2026-01-01", "end": "2026-02-01"},
    }
    (snapshot_dir / "baseline_state.json").write_text(
        json.dumps(baseline), encoding="utf-8")
    return baseline


def _get_baseline_version():
    """Read _BASELINE_VERSION from measure.py without importing it."""
    # Already imported via fixture
    import measure
    return measure._BASELINE_VERSION


def _insert_session(conn, *, date, input_tokens, output_tokens,
                    cache_create_5m=0, cache_create_1h=0, cache_hit_rate=0.0,
                    duration_minutes=5.0, message_count=10, api_calls=5,
                    model_usage_json=None, is_sidechain=0, platform="claude",
                    session_idx=0):
    """Insert one session_log row."""
    if model_usage_json is None:
        model_usage_json = json.dumps({"sonnet": input_tokens + output_tokens})
    conn.execute(
        """INSERT OR IGNORE INTO session_log
           (jsonl_path, date, project, duration_minutes, input_tokens,
            output_tokens, message_count, api_calls, cache_hit_rate,
            cache_create_1h_tokens, cache_create_5m_tokens, cache_ttl_scanned,
            avg_call_gap_seconds, max_call_gap_seconds, p95_call_gap_seconds,
            skills_json, subagents_json, tool_calls_json, model_usage_json,
            all_model_usage_json, model_usage_breakdown_json, version, slug,
            topic, collected_at, quality_score, quality_grade,
            stale_waste_tokens, is_sidechain, platform)
           VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)""",
        (
            f"fixture:{platform}:{date}:{session_idx}", date, "test-proj",
            duration_minutes, input_tokens, output_tokens, message_count, api_calls,
            cache_hit_rate, cache_create_1h, cache_create_5m, 1,
            None, None, None,
            "{}", "{}", "{}", model_usage_json, model_usage_json,
            json.dumps({}), "test", "test-slug", "test-topic",
            datetime.now().isoformat(), 80, "A", 0, is_sidechain, platform,
        ),
    )


def _build_db(m, rows):
    """Build a trends DB with the given session_log rows and return it."""
    conn = m._init_trends_db()
    try:
        for i, r in enumerate(rows):
            _insert_session(conn, session_idx=i, **r)
        stamp_activity(conn)
        conn.commit()
    finally:
        conn.close()
    return m.TRENDS_DB


# ---------------------------------------------------------------------------
# Token values for fixtures: a session with
#   fresh_input = 50000, cache_read = 100000, cache_write = 20000, output = 30000
# ---------------------------------------------------------------------------
FRESH = 50_000
CACHE_READ = 100_000
CACHE_WRITE = 20_000
OUTPUT = 30_000

# Claude Code / Cowork: input_tokens = fresh + cache_read + cache_write
CLAUDE_TOTAL_INPUT = FRESH + CACHE_READ + CACHE_WRITE  # 170000
CLAUDE_HIT = CACHE_READ / CLAUDE_TOTAL_INPUT  # 0.5882

# Number of sessions to exceed _AFTER_MIN_SESSIONS (default 10)
N_SESSIONS = 12


# Dates: all within the 30-day window
def _recent_dates(n):
    today = datetime.now()
    return [(today - timedelta(days=i)).strftime("%Y-%m-%d") for i in range(n)]


# ---------------------------------------------------------------------------
# TESTS: vector reconstruction
# ---------------------------------------------------------------------------

def test_claude_code_vector_reconstruction(m):
    """Claude Code: input_tokens = fresh + cache_read + cache_write.
    cache_create_5m + cache_create_1h = cache_write.
    cache_hit_rate = cache_read / input_tokens.
    The vector should reconstruct (fresh, cw, cr, out) exactly."""
    row = (CLAUDE_TOTAL_INPUT, OUTPUT, CACHE_WRITE, 0, CLAUDE_HIT)
    fi, cw, cr, out = m._session_token_vector(row)
    assert fi == pytest.approx(FRESH, abs=1), f"fresh={fi}, expected={FRESH}"
    assert cw == pytest.approx(CACHE_WRITE, abs=1), f"cw={cw}, expected={CACHE_WRITE}"
    assert cr == pytest.approx(CACHE_READ, abs=1), f"cr={cr}, expected={CACHE_READ}"
    assert out == pytest.approx(OUTPUT, abs=1), f"out={out}, expected={OUTPUT}"


# ---------------------------------------------------------------------------
# TESTS: card output
# ---------------------------------------------------------------------------

def _build_claude_fixture(m, monkeypatch):
    """Build a Claude Code session_log fixture."""
    _make_baseline(m.SNAPSHOT_DIR, bfi=FRESH, bcr=CACHE_READ, bcw=CACHE_WRITE, bout=OUTPUT)
    dates = _recent_dates(N_SESSIONS)
    rows = []
    for d in dates:
        rows.append(dict(
            date=d, input_tokens=CLAUDE_TOTAL_INPUT, output_tokens=OUTPUT,
            cache_create_5m=CACHE_WRITE, cache_create_1h=0,
            cache_hit_rate=round(CLAUDE_HIT, 4),
            duration_minutes=5.0, message_count=10, api_calls=5,
            model_usage_json=json.dumps({"sonnet": CLAUDE_TOTAL_INPUT + OUTPUT}),
            platform="claude",
        ))
    _build_db(m, rows)
    monkeypatch.setattr(m, "detect_runtime", lambda: "claude")


def test_card_claude_code(m, monkeypatch):
    """Claude Code: the card should produce a CORRECT, non-overstated result."""
    _build_claude_fixture(m, monkeypatch)
    result = m._estimate_before_after_savings(days=30)
    reason = result.get("reason")
    assert reason not in ("insufficient_history", "no_recent_sessions", "no_mix"), \
        f"Card should produce a result, not bail: reason={reason}"
    # The card should produce non-zero arms (both before and after cost > 0)
    # or a net-negative state with real arms
    if result.get("monthly_savings_usd", 0) > 0:
        assert result["counterfactual_monthly_usd"] > 0, "counterfactual must be positive"
        assert result["actual_monthly_usd"] > 0, "actual must be positive"
        assert result["monthly_savings_usd"] > 0, "savings must be positive"
        # The savings must not exceed the counterfactual (can't save more than 100%)
        assert result["monthly_savings_usd"] <= result["counterfactual_monthly_usd"], \
            "savings must not exceed counterfactual (overstatement)"
    else:
        # Net-negative or zero: the arms should still be real
        assert result.get("actual_monthly_usd", 0) > 0 or reason == "net_negative", \
            f"actual should be positive or net_negative, reason={reason}"


def test_card_cowork_same_as_claude(m, monkeypatch):
    """Cowork is Claude Code in a cloud VM. It uses the same session_log
    shape (same parser, same INSERT). The card should produce the same
    result as Claude Code."""
    _build_claude_fixture(m, monkeypatch)
    result_claude = m._estimate_before_after_savings(days=30)

    # Cowork is detect_runtime() == "claude" with is_cowork() == True.
    # The card has no cowork-specific gate, so the result is identical.
    _build_claude_fixture(m, monkeypatch)
    result_cowork = m._estimate_before_after_savings(days=30)

    # A full result carries reason=None (same key set as the zero result).
    assert result_claude["reason"] is None, \
        f"Claude fixture should yield a full card, got reason={result_claude['reason']}"
    assert result_claude["reason"] == result_cowork["reason"]
    assert result_claude["monthly_savings_usd"] > 0
    assert result_claude["monthly_savings_usd"] == result_cowork["monthly_savings_usd"]


# ---------------------------------------------------------------------------
# TEST: the dangerous shape — input_tokens includes cache_write but
# cache_create columns are 0.
# ---------------------------------------------------------------------------

def test_dangerous_shape_input_includes_cw_but_create_columns_zero(m, monkeypatch):
    """If input_tokens = fresh + cache_read + cache_write but
    cache_create_5m/1h = 0, the vector sets cw=0 and:
      inp = fresh + cr + cw
      hit = cr / inp
      cr_reconstructed = inp * hit = cr
      fi = inp * (1 - hit) - 0 = fresh + cw
    So fi = fresh + cw, which is HIGHER than the real fresh. Fresh is priced
    at the full input rate, so the actual arm is OVERPRICED, making savings
    UNDERSTATED. This is conservative (never overstates).
    """
    dangerous_input = FRESH + CACHE_READ + CACHE_WRITE  # 170000
    dangerous_hit = CACHE_READ / dangerous_input  # 0.5882
    row = (dangerous_input, OUTPUT, 0, 0, dangerous_hit)  # cw columns = 0!

    fi, cw, cr, out = m._session_token_vector(row)
    # cw = 0 (bug: should be CACHE_WRITE)
    assert cw == 0
    # cr = cache_read (correct)
    assert cr == pytest.approx(CACHE_READ, abs=1)
    # fi = fresh + cache_write (OVERCOUNTED)
    assert fi == pytest.approx(FRESH + CACHE_WRITE, abs=1), \
        f"fi={fi}, expected={FRESH + CACHE_WRITE} (overcounted by cache_write)"


# ---------------------------------------------------------------------------
# TEST: api_calls and message_count are populated
# ---------------------------------------------------------------------------

def test_api_calls_and_message_count_populated(m, monkeypatch):
    """The card's session-weight pool uses api_calls as the work unit and
    message_count as the cross-check. If these are 0/NULL, the pool is not
    available. Verify that the fixture has them populated."""
    _build_claude_fixture(m, monkeypatch)
    conn = m._init_trends_db()
    try:
        rows = conn.execute(
            "SELECT api_calls, message_count FROM session_log "
            "WHERE COALESCE(is_sidechain, 0) = 0"
        ).fetchall()
    finally:
        conn.close()
    for api_calls, msg_count in rows:
        assert api_calls > 0, "api_calls must be populated"
        assert msg_count > 0, "message_count must be populated"
