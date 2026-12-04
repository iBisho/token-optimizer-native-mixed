package main

// ss_codemap.go: the SessionStart "codemap cleanup" and "codemap hint" steps
// (hooks/sessionstart_runner.py _sub_codemap_cleanup / _sub_codemap_hint ->
// codemap_hint.cleanup_old_indexes_daily / session_text) in Go.
//
// cleanup_old_indexes_daily imports fcntl inside its try; on Windows that
// raises ImportError, which it swallows: the step does nothing at all (no
// output, no stderr, no file). Elsewhere it hands off.
//
// session_text reuses the SubagentStart port (ch_hint.go: chHintEnabled,
// chProjectRoot, chIndexComplete, chHintText, chCleanHints) and adds what that
// port hands off: warm_index's detached `codemap.py refresh` build when the
// index is missing or incomplete and no fresh .building lock exists.

import (
	"crypto/sha256"
	"encoding/hex"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"time"
)

// ssCodemapPins: the Python these steps mirror beyond ssOwnPins (to be merged
// into ssPins).
var ssCodemapPins = []struct{ rel, blob string }{
	{"skills/token-optimizer/scripts/codemap_hint.py", "f27c986377169c8d3926080f0334466df1bde0c0"},
	{"skills/token-optimizer/scripts/codemap_index.py", "06a3aac783ce3b06b0bc2ea99e9cf59ffe1b5b4a"},
	{"skills/token-optimizer/scripts/structure_map.py", "08487422d10b583c2bc05b2334df5b19c168a5d8"},
	{"skills/token-optimizer/scripts/plugin_env.py", "2c58ced1fb7dff76e3010dfde2fb95cf579912d4"},
	{"skills/token-optimizer/scripts/spawn_utils.py", "bbc79acb807ceabdd42e8e4d87ba10a3c409e592"},
}

// ssCodemapSpawn starts the detached index build (spawn_detached); tests
// replace it.
var ssCodemapSpawn = stSpawnDetached

func init() {
	ssStepCodemapCleanup = ssCodemapCleanup
	ssStepCodemapHint = ssCodemapHint
}

// ssCodemapCleanup is codemap_hint.cleanup_old_indexes_daily().
func ssCodemapCleanup(c *ssCtx) {
	if runtime.GOOS != "windows" {
		ptQFail("codemap_cleanup_posix") // fcntl imports there: the real cleanup runs
	}
	// Windows: `import fcntl` raises ImportError inside the try -> pass.
}

// ssCodemapHint is _sub_codemap_hint: print the hint when there is one.
func ssCodemapHint(c *ssCtx) {
	if text := ssCodemapSessionText(c); text != "" {
		c.Print(text)
	}
}

// ssCodemapSessionText is codemap_hint.session_text(hook_input). Whatever the
// ch_hint helpers refuse hands off with their reason.
func ssCodemapSessionText(c *ssCtx) string {
	saved := ptWhy
	ptWhy = ""
	defer func() { ptWhy = saved }()
	fail := func(reason string) {
		ptHandOff(reason)
		ptQFail("codemap_" + ptHandOffReason("plan"))
	}

	enabled, ok := chHintEnabled()
	if !ok {
		fail("flags")
	}
	if !enabled {
		return ""
	}
	cwd, exact := pyStrOrEmpty(c.in, "cwd")
	if !exact {
		fail("payload")
	}
	root, found, ok := chProjectRoot(cwd)
	if !ok {
		fail("cwd")
	}
	if !found {
		return ""
	}
	snap, ok := ptSnapshotDir()
	if !ok {
		fail("snap_dir")
	}
	sum := sha256.Sum256([]byte(root))
	dbDir := filepath.Join(snap, "codemap")
	db := filepath.Join(dbDir, hex.EncodeToString(sum[:])[:16]+"-bounded-v1.db")

	// warm_index(root)
	complete, ok := chIndexComplete(db)
	if !ok {
		fail("index")
	}
	if !complete {
		if !ssCodemapWarm(c, root, db) {
			return ""
		}
		// session_text re-reads the index without the schema test.
		done, ok := ssCodemapCompleteAny(db)
		if !ok {
			fail("index_after_warm")
		}
		if !done {
			return ""
		}
	}

	sid, exact := pyStrOrEmpty(c.in, "session_id")
	if !exact {
		fail("payload")
	}
	if sid == "" {
		return ""
	}
	agentID, exact := pyStrOrEmpty(c.in, "agent_id")
	if !exact {
		fail("payload")
	}
	if agentID != "" {
		sid += ":" + agentID
	}
	hint, ok := chHintText(db, c.interp)
	if !ok {
		fail("hint_text")
	}
	// The marker below makes the hint once-only: a hand-off after it would
	// lose the hint, so the later routing-default step is planned first (its
	// plan only reads files this step does not touch).
	ssRoutingPlanFor(c)

	chCleanHints(dbDir, c.now)
	sh := sha256.Sum256([]byte(sid))
	marker := filepath.Join(dbDir, "hint-"+hex.EncodeToString(sh[:]))
	f, err := os.OpenFile(marker, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o666)
	if err != nil {
		return "" // FileExistsError (any OSError is caught too): no hint
	}
	_ = f.Close()
	return hint
}

// ssCodemapWarm is the rest of warm_index(root) once the index is known not
// to be complete: a fresh .building lock means a build is running (False);
// otherwise write the lock and start the detached build (its result). Every
// failure is False (warm_index catches Exception).
func ssCodemapWarm(c *ssCtx, root, db string) bool {
	lock := strings.TrimSuffix(db, ".db") + ".building"
	if st, err := os.Stat(lock); err == nil {
		if time.Since(st.ModTime()).Seconds() < chLockFreshS {
			return false
		}
	} else if !os.IsNotExist(err) {
		return false // Path.exists() raises
	}
	dir, ok := ptResolveExisting(filepath.Join(c.plan.root, "skills", "token-optimizer", "scripts"))
	if !ok || c.interp == "" {
		ptQFail("codemap_script_path")
	}
	if os.MkdirAll(filepath.Dir(lock), 0o777) != nil {
		return false
	}
	if os.WriteFile(lock, []byte(strconv.Itoa(os.Getpid())), 0o666) != nil {
		return false
	}
	argv := []string{c.interp, filepath.Join(dir, "codemap.py"), "refresh", "--root", root,
		"--budget", "120", "--quiet", "--background"}
	var env []string
	if c.plan.env != nil {
		env = setEnv(append([]string(nil), c.plan.env...), "TOKEN_OPTIMIZER_RUNTIME", "claude")
	}
	cwd, _ := os.Getwd()
	return ssCodemapSpawn(argv, env, cwd)
}

// ssCodemapCompleteAny is session_text's own check after warm_index:
// SELECT v FROM meta WHERE k='complete' through a read-only connection. A
// missing index cannot be opened read-only: "" (not complete). ok=false: the
// port is not sure.
func ssCodemapCompleteAny(db string) (complete, ok bool) {
	if _, err := os.Stat(db); err != nil {
		return false, os.IsNotExist(err)
	}
	conn, opened := pyConnectRO(db, time.Second)
	if !opened {
		return false, false
	}
	defer conn.close()
	row, err := conn.queryRow("SELECT v FROM meta WHERE k='complete'")
	if err != nil {
		return false, false
	}
	if row == nil {
		return false, true
	}
	v, _ := row[0].(string)
	return v == "1", true
}
