package main

// redact.go: credential_patterns.redact_credentials(text, command=...) for the
// built-in patterns (skills/token-optimizer/scripts/credential_patterns.py and
// credential_url_patterns.py), byte for byte.
//
// Same steps as Python, in the same order:
//  1. pre-existing "[CREDENTIAL REDACTED: ...]" placeholders are swapped for a
//     sentinel, each interior cleaned with every pattern (label substitution);
//  2. each CREDENTIAL_PATTERNS entry runs (keep-group aware), skipped when its
//     _PATTERN_ANCHORS are absent from the lowered text;
//  3. command=True: scrub_command_syntax;
//  4. _redact_assignments (generic NAME=value / NAME: value);
//  5. the placeholders are put back.
//
// Go-only shortcuts that cannot change the result: a pattern that opens with a
// case-sensitive literal is skipped when none of its literal openings occurs
// in the text (substitutions only remove text and insert placeholders whose
// labels hold none of those literals), and the []rune copy is only made when
// a substitution actually runs.
//
// redactCredentials returns ok=false when this port cannot promise Python's
// exact output for the input: invalid UTF-8 (Python never sees such a str),
// U+0130 (str.lower() turns it into two characters, which changes Python's
// anchor gates and switches _redact_assignments to its regex path), any
// character pyUnicodeRisky flags (Unicode-version-dependent \w / \b / \d /
// isalpha classification), or an internal error. It does not consult custom
// patterns: callers hand off whenever customRedactionInPlay() is true.

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/dlclark/regexp2"
)

type rdPattern struct {
	label   string
	src     string
	flags   int
	anchors []string // _PATTERN_ANCHORS (checked on the lowered text)
	lits    []string // Go prefilter: one must occur (case-sensitive) or the pattern cannot match
	re      *regexp2.Regexp
	keep    bool
}

const (
	rdPlaceholderOpen = "[CREDENTIAL REDACTED: "
	rdAssignPH        = "[CREDENTIAL REDACTED: Secret assignment]"
	rdArg             = `(?:\"[^\"]*\"|'[^']*'|[^\s\"']+)`
)

// rdBuiltins is CREDENTIAL_PATTERNS in order (URL_CREDENTIAL_PATTERNS spliced
// in after "PEM private key"). Sources are the Python raw strings verbatim.
var rdBuiltins = []rdPattern{
	{label: "AWS access key", src: `AKIA[0-9A-Z]{16}`, lits: []string{"AKIA"}},
	{label: "Anthropic key", src: `sk-ant-[a-zA-Z0-9_\-]{20,}`, lits: []string{"sk-ant-"}},
	{label: "OpenAI/Anthropic key", src: `sk-[a-zA-Z0-9_\-]{20,}`, lits: []string{"sk-"}},
	{label: "GitHub PAT classic", src: `ghp_[a-zA-Z0-9]{36}`, lits: []string{"ghp_"}},
	{label: "GitHub OAuth token", src: `gho_[a-zA-Z0-9]{36}`, lits: []string{"gho_"}},
	{label: "GitHub user-to-server token", src: `ghu_[a-zA-Z0-9]{36}`, lits: []string{"ghu_"}},
	{label: "GitHub server token", src: `ghs_[a-zA-Z0-9]{36}`, lits: []string{"ghs_"}},
	{label: "GitHub refresh token", src: `ghr_[a-zA-Z0-9]{36}`, lits: []string{"ghr_"}},
	{label: "GitHub fine-grained PAT", src: `github_pat_[a-zA-Z0-9_]{20,}`, lits: []string{"github_pat_"}},
	{label: "npm token", src: `npm_[a-zA-Z0-9]{36}`, lits: []string{"npm_"}},
	{label: "Slack token", src: `xox[bpa]-[0-9A-Za-z\-]{20,}`, lits: []string{"xoxb-", "xoxp-", "xoxa-"}},
	{label: "Slack app-level token", src: `xapp-\d-[A-Z0-9]+-\d+-[0-9a-f]+`, lits: []string{"xapp-"}},
	{label: "Slack webhook URL", src: `https://hooks\.slack\.com/services/[A-Za-z0-9/_-]+`, lits: []string{"https://hooks.slack.com/services/"}},
	{label: "Slack bot token", src: `xoxb-[0-9]+-[a-zA-Z0-9]+`, lits: []string{"xoxb-"}},
	{label: "Slack user token", src: `xoxp-[0-9]+-[a-zA-Z0-9]+`, lits: []string{"xoxp-"}},
	{label: "Slack app token", src: `xoxa-[0-9]+-[a-zA-Z0-9]+`, lits: []string{"xoxa-"}},
	{label: "Stripe live key", src: `sk_live_[a-zA-Z0-9]{24,}`, lits: []string{"sk_live_"}},
	{label: "Stripe test key", src: `sk_test_[a-zA-Z0-9]{24,}`, lits: []string{"sk_test_"}},
	{label: "Stripe restricted key", src: `rk_live_[a-zA-Z0-9]{24,}`, lits: []string{"rk_live_"}},
	{label: "HuggingFace token", src: `hf_[a-zA-Z0-9]{34}`, lits: []string{"hf_"}},
	{label: "GitLab token", src: `gl(?:pat|dt|rt|cbt|ptt|ft|imt|agent|soat)-[a-zA-Z0-9_.\-]{20,}`,
		lits: []string{"glpat-", "gldt-", "glrt-", "glcbt-", "glptt-", "glft-", "glimt-", "glagent-", "glsoat-"}},
	{label: "Bearer token", src: `\b(?i:bearer)\s+` +
		`(?=[A-Za-z0-9._~+/=-]*(?:[0-9._~+/=-]|[A-Za-z][A-Z])|[A-Za-z]{24})` +
		`[A-Za-z0-9._~+/=-]{16,}\b`, anchors: []string{"bearer"}},
	{label: "Google API key", src: `AIza[0-9A-Za-z_\-]{35}`, lits: []string{"AIza"}},
	{label: "Google OAuth token", src: `ya29\.[0-9A-Za-z_\-]{20,}`, lits: []string{"ya29."}},
	{label: "JWT", src: `eyJ(?:(?!eyJ)[A-Za-z0-9_\-]){10,}` +
		`\.[A-Za-z0-9_\-]{10,}\.[A-Za-z0-9_\-]{10,}`, lits: []string{"eyJ"}},
	{label: "PEM private key", src: `-----BEGIN [A-Z ]*PRIVATE KEY-----[\s\S]*?(?:-----END [A-Z ]*PRIVATE KEY-----|\Z)`,
		lits: []string{"-----BEGIN "}},
	// credential_url_patterns.URL_CREDENTIAL_PATTERNS
	{label: "Database URI", src: `(?:postgres|postgresql|mysql|mongodb|mongodb\+srv|redis)://[^:\s/]+:[^@\s]+@`,
		flags: reI, anchors: []string{"://"}},
	{label: "HTTP basic auth URL", src: `https?://[^:\s/@]+:[^@\s]+@`, flags: reI, anchors: []string{"://"}},
	{label: "HTTP token userinfo URL", src: `https?://[^:\s/@]{8,}@`, flags: reI, anchors: []string{"://"}},
	{label: "URL auth param", src: `(?P<keep>[?&#;](?:authorization|access[_-]?token|refresh[_-]?token|client[_-]?secret` +
		`|session[_-]?token|id[_-]?token|api[_-]?key|sessionid|session|password|passwd|signature` +
		`|secret|bearer|token|auth|sig|pwd|key|jwt)=)(?!\[CREDENTIAL REDACTED:)[^&#;\s\"'<>]+`,
		flags: reI, anchors: []string{"="}},
	// back in credential_patterns
	{label: "MySQL password flag", src: `(?P<keep>\bmysql\s+.*?(?<!\S)(?-i:-p)\s*)(?!-)(?!\[CREDENTIAL REDACTED:)` +
		`(?:\"[^\"\n]*\"|'[^'\n]*'|[^\s\"']+)`, flags: reI, anchors: []string{"mysql"}},
	{label: "Database env password", src: `(?P<keep>\b(?:PGPASSWORD|MYSQL_PWD|REDIS_PASSWORD|MONGO_PASSWORD|DB_PASSWORD` +
		`|DATABASE_PASSWORD|PGPASSWD)=(?P<oq>[\"\'])?)(?!\[CREDENTIAL REDACTED:)` +
		`(?(oq)(?:(?!(?P=oq))[^\n])+|[^\s\"'\n]+)`, flags: reI,
		anchors: []string{"password=", "pwd=", "passwd=", "password='", "password=\"", "pwd='", "pwd=\"", "passwd='", "passwd=\""}},
	{label: "AWS secret key", src: `(?P<keep>\b(?:aws_secret_access_key|aws_secret|secret_access_key|SecretAccessKey)[\"\'\s:=]+)` +
		`(?!\[CREDENTIAL REDACTED:)[A-Za-z0-9/+=]{40}`, flags: reI,
		anchors: []string{"aws_secret", "secret_access_key", "secretaccesskey"}},
	{label: "CLI password flag (long)", src: `(?P<keep>(?:--password|--passwd|--passcode|--auth-token)(?![\w-])(?:\s*=\s*|\s+))` +
		`(?!-)(?!\[CREDENTIAL REDACTED:)` +
		`(?:\"[^\"\n]*\"|'[^'\n]*'|[^\s\"']+)`, flags: reI,
		anchors: []string{"--password", "--passwd", "--passcode", "--auth-token"}},
	{label: "CLI password flag (short)", src: `(?P<keep>sshpass\b.*?(?<!\S)(?-i:-p)\s*` +
		`|redis-cli\b.*?(?<!\S)(?-i:-a)\s+` +
		`|mariadb\b.*?(?<!\S)(?-i:-p)\s*)` +
		`(?!-)(?!\[CREDENTIAL REDACTED:)` +
		`(?:\"[^\"\n]*\"|'[^'\n]*'|[^\s\"']+)`, flags: reI,
		anchors: []string{"sshpass", "mariadb", "redis-cli"}},
}

// _CREDENTIAL_PREFIXES and _URL_AUTH_PARAM_NAMES.
var rdCredentialPrefixes = []string{
	"AKIA", "sk-", "ghp_", "gho_", "ghu_", "ghs_", "ghr_", "github_pat_",
	"npm_", "xoxb-", "xoxp-", "xoxa-", "xapp-", "sk_live_", "sk_test_", "rk_live_", "hf_",
	"glpat-", "gldt-", "glrt-", "glcbt-", "glptt-", "glft-", "glimt-", "glagent-", "glsoat-",
	"Bearer", "bearer", "AIza", "ya29.", "eyJ",
	"-----BEGIN",
	"postgres://", "postgresql://", "mysql://", "mongodb://",
	"mongodb+srv://", "redis://",
	"http://", "https://",
	"mysql ",
	"PGPASSWORD=", "MYSQL_PWD=", "REDIS_PASSWORD=", "MONGO_PASSWORD=",
	"DB_PASSWORD=", "DATABASE_PASSWORD=", "PGPASSWD=",
	"aws_secret", "secret_access_key", "SecretAccessKey",
}

var rdURLAuthParamNames = []string{
	"authorization=", "access_token=", "access-token=", "refresh_token=",
	"refresh-token=", "client_secret=", "client-secret=", "session_token=",
	"session-token=", "id_token=", "id-token=", "api_key=", "api-key=",
	"sessionid=", "session=", "password=", "passwd=", "signature=",
	"secret=", "bearer=", "token=", "auth=", "sig=", "pwd=", "key=",
	"jwt=",
}

var rdAssignKeywords = []string{"key", "token", "secret", "password", "passwd", "pwd", "credential"}

var rdAssignQualifiers = []string{
	"api", "access", "auth", "secret", "private", "public", "client", "session",
	"refresh", "bearer", "app", "db", "user", "admin", "root", "master", "signing",
	"encryption", "license", "ssh", "gpg", "jwt", "oauth", "service", "webhook",
}

type rdEngine struct {
	pats          []rdPattern
	placeholder   *regexp2.Regexp
	assign        *regexp2.Regexp
	locatorSuffix *regexp2.Regexp
	userFlag      *regexp2.Regexp
	secretFlag    *regexp2.Regexp
	urlUserinfo   *regexp2.Regexp
	bareUserinfo  *regexp2.Regexp
	pipedEcho     *regexp2.Regexp
	netUseBefore  *regexp2.Regexp
	netUseAfter   *regexp2.Regexp
	winUser       *regexp2.Regexp
	winPass       *regexp2.Regexp
	uidGid        *regexp2.Regexp
}

var (
	rdOnce   sync.Once
	rdEng    *rdEngine
	rdEngErr error
)

func rdEngineGet() (*rdEngine, error) {
	rdOnce.Do(func() { rdEng, rdEngErr = rdBuild() })
	return rdEng, rdEngErr
}

func rdBuild() (*rdEngine, error) {
	e := &rdEngine{}
	var firstErr error
	c := func(src string, flags int) *regexp2.Regexp {
		re, err := pyCompile(src, flags)
		if err != nil && firstErr == nil {
			firstErr = fmt.Errorf("%q: %w", src, err)
		}
		return re
	}
	for _, p := range rdBuiltins {
		p.re = c(p.src, p.flags)
		p.keep = strings.Contains(p.src, "(?P<keep>")
		e.pats = append(e.pats, p)
	}
	e.placeholder = c(`\[CREDENTIAL REDACTED: [^\]]{1,256}\]`, 0)
	e.assign = c(`(?P<head>(?:KEY|TOKEN|SECRET|PASSWORD|PASSWD|PWD|CREDENTIAL)(?:e?s)?(?![A-Za-z])`+
		`(?=(?P<tail>[A-Za-z0-9_.-]{0,80}))(?P=tail)[\"']?[ \t]*[=:][ \t]*(?=(?P<oq>[\"']?))(?P=oq))`+
		`(?![=>:])(?!(?<=\")\"|(?<=')')(?!\"\"|'')`+
		`(?!\x00)(?!\[(?:CREDENTIAL )?REDACTED)`+
		`(?!-?\d{1,6}(?:[.,]\d+)?[kKmM%]?[\"']?(?![\w$]))`+
		`(?!(?:true|false|yes|no|on|off|null|none|nil|undefined)[\"']?(?![\w$]))`+
		`(?!(?:string|number|boolean|bool|str|int|float|any|unknown|object|void)(?![\w$]))`+
		`(?![A-Za-z_][\w.]*[(\[])(?!\$[{(])(?!\$[A-Z_][A-Z0-9_]*(?![\w$]))`+
		`(?:(?<=\")[^\"\n]+(?=\")|(?<=')[^'\n]+(?=')|\S+)`, reI)
	e.locatorSuffix = c(`[_.\-]*(?:path|file|dir|url|uri|name|id|count|limit|max|min|size|length|len|`+
		`ttl|expiry|expires|type|field|header|endpoint|regex|budget|label)s?`, reI)
	e.userFlag = c(`(?<![\w-])(-u|-U|--user|--proxy-user)(\s+|=)?(`+rdArg+`)`, 0)
	e.secretFlag = c(`(?<![\w-])(--(?:password|passwd|pass|pwd|passphrase|secret|client-secret|token|auth-token|`+
		`access-token|api-key|apikey|api_key))(\s+|=)(?!-)(`+rdArg+`)`, reI)
	e.urlUserinfo = c(`(://)[^\s/\"':@]+:[^\s/\"']*@`, 0)
	e.bareUserinfo = c(`(?<![\w/@.:+\\-])[\w.+-]+:[^\s/\\@\"':]+@(?!sha\d+:)(?=[A-Za-z0-9])`, 0)
	e.pipedEcho = c(`(?<![\w/.-])(echo|printf)(\s+(?:-[A-Za-z]+\s+)*)`+
		`((?:\"[^\"]*\"|'[^']*'|[^|;&\n\"'])+?)(\s*)\|(?!\|)`, 0)
	e.netUseBefore = c(`(\bnet\s+use\s+(?:[A-Za-z]:\s+|\*\s+)?\\\\\S+\s+)(?![/*-])(\S+)(?=\s|$)`, reI)
	e.netUseAfter = c(`(\bnet\s+use\b[^|;&\n]*?/user:\S+\s+)(?![/*-])(\S+)`, reI)
	e.winUser = c(`(/user:)\S+`, reI)
	e.winPass = c(`(/(?:pass|password|passwd|pwd):)\S+`, reI)
	e.uidGid = c(`\d+:\d+`, 0)
	if firstErr != nil {
		return nil, firstErr
	}
	return e, nil
}

// rdText holds the working text as a string until a substitution needs runes.
type rdText struct {
	s  string
	rs []rune
}

func (t *rdText) runes() []rune {
	if t.rs == nil {
		t.rs = []rune(t.s)
	}
	return t.rs
}

func (t *rdText) set(rs []rune) {
	if t.rs != nil && len(rs) == len(t.rs) && (len(rs) == 0 || &rs[0] == &t.rs[0]) {
		return // unchanged
	}
	t.rs = rs
	t.s = ""
}

func (t *rdText) str() string {
	if t.rs != nil && t.s == "" {
		t.s = string(t.rs)
	}
	return t.s
}

// redactCredentials is credential_patterns.redact_credentials(text, command=command)
// with no custom patterns. ok=false: hand the input to Python.
func redactCredentials(text string, command bool) (string, bool) {
	if !utf8.ValidString(text) || strings.ContainsRune(text, 0x130) || pyUnicodeRisky(text) {
		return "", false
	}
	e, err := rdEngineGet()
	if err != nil {
		return "", false
	}
	out, err := e.redact(text, command)
	if err != nil {
		return "", false
	}
	return out, true
}

func rdPyLower(s string) string { return strings.ToLower(s) }

// rdMayContainCredentials is _text_may_contain_credentials.
func rdMayContainCredentials(text string) bool {
	for _, p := range rdCredentialPrefixes {
		if strings.Contains(text, p) {
			return true
		}
	}
	lower := rdPyLower(text)
	for _, n := range rdURLAuthParamNames {
		if strings.Contains(lower, n) {
			return true
		}
	}
	return false
}

// rdSentinelNonce picks the 16 hex digits of the sentinel so that they occur
// nowhere in text (Python draws them at random and retries on a collision;
// any absent nonce yields the same output).
func rdSentinelNonce(text string) string {
	for i := uint64(0); ; i++ {
		n := fmt.Sprintf("%016x", i)
		if !strings.Contains(text, n) {
			return n
		}
	}
}

func (e *rdEngine) redact(text string, command bool) (string, error) {
	cur := &rdText{s: text}
	sentinel := "\x00\x01REDACTED" + rdSentinelNonce(text) + "\x00\x01"
	var placeholders []string
	var ferr error
	if strings.Contains(text, "[CREDENTIAL REDACTED:") {
		rs, err := pyreSubRunes(e.placeholder, cur.runes(), func(m *regexp2.Match) string {
			ph, err := e.cleanInterior(m.String())
			if err != nil && ferr == nil {
				ferr = err
			}
			placeholders = append(placeholders, ph)
			return sentinel
		}, 0)
		if err != nil {
			return "", err
		}
		if ferr != nil {
			return "", ferr
		}
		cur.set(rs)
	}
	base := cur.str()
	lowered := rdPyLower(base)
	for i := range e.pats {
		p := &e.pats[i]
		if len(p.anchors) > 0 && !rdContainsAny(lowered, p.anchors) {
			continue
		}
		if len(p.lits) > 0 && !rdContainsAny(base, p.lits) {
			continue
		}
		rs, err := rdSubWithPlaceholder(p, cur.runes())
		if err != nil {
			return "", err
		}
		cur.set(rs)
	}
	if command {
		rs, err := e.scrubCommand(cur.runes())
		if err != nil {
			return "", err
		}
		cur.set(rs)
	}
	if cur.rs == nil {
		// Nothing changed: the keyword gate can use the lowered text as is.
		if rdContainsAny(lowered, rdAssignKeywords) {
			rs, err := e.assignments(cur.runes())
			if err != nil {
				return "", err
			}
			cur.set(rs)
		}
	} else {
		rs, err := e.assignments(cur.runes())
		if err != nil {
			return "", err
		}
		cur.set(rs)
	}
	out := cur.str()
	if len(placeholders) == 0 {
		return out, nil
	}
	// Python: for ph in placeholders: text = text.replace(sentinel, ph, 1).
	// The nonce occurs nowhere else, so every occurrence is one this call
	// inserted, they never overlap, and sequential first-occurrence replacement
	// fills them left to right.
	parts := strings.Split(out, sentinel)
	var b strings.Builder
	b.Grow(len(out) + 64*len(placeholders))
	b.WriteString(parts[0])
	for i := 1; i < len(parts); i++ {
		if i-1 < len(placeholders) {
			b.WriteString(placeholders[i-1])
		} else {
			b.WriteString(sentinel)
		}
		b.WriteString(parts[i])
	}
	return b.String(), nil
}

func rdContainsAny(s string, subs []string) bool {
	for _, x := range subs {
		if strings.Contains(s, x) {
			return true
		}
	}
	return false
}

// cleanInterior is redact_credentials._clean_interior.
func (e *rdEngine) cleanInterior(ph string) (string, error) {
	interior := ph[len(rdPlaceholderOpen) : len(ph)-1]
	if rdMayContainCredentials(interior) {
		rs := []rune(interior)
		for i := range e.pats {
			p := &e.pats[i]
			label := p.label
			out, err := pyreSubRunes(p.re, rs, func(m *regexp2.Match) string {
				if m.Length == 0 {
					return m.String()
				}
				return label
			}, 0)
			if err != nil {
				return "", err
			}
			rs = out
		}
		interior = string(rs)
	}
	return rdPlaceholderOpen + interior + "]", nil
}

// rdSubWithPlaceholder is _sub_with_placeholder.
func rdSubWithPlaceholder(p *rdPattern, rs []rune) ([]rune, error) {
	placeholder := rdPlaceholderOpen + p.label + "]"
	if !p.keep {
		return pyreSubRunes(p.re, rs, func(m *regexp2.Match) string {
			if m.Length == 0 {
				return m.String()
			}
			return placeholder
		}, 0)
	}
	return pyreSubRunes(p.re, rs, func(m *regexp2.Match) string {
		ms, me := m.Index, m.Index+m.Length
		g := m.GroupByName("keep")
		if g == nil || len(g.Captures) == 0 {
			if ms == me {
				return m.String()
			}
			return placeholder
		}
		ks, ke := g.Index, g.Index+g.Length
		if ks == ms && ke == me {
			return m.String()
		}
		var b strings.Builder
		if ks > ms {
			b.WriteString(placeholder)
		}
		b.WriteString(g.String())
		if ke < me {
			b.WriteString(placeholder)
		}
		return b.String()
	}, 0)
}

func rdGroupStr(m *regexp2.Match, n int) string {
	s, _, _, _ := pyreGroup(m, n)
	return s
}

// scrubCommand is scrub_command_syntax(text) with _REDACT_MARKS.
func (e *rdEngine) scrubCommand(rs []rune) ([]rune, error) {
	const (
		creds  = "[CREDENTIAL REDACTED: user:password]"
		arg    = "[CREDENTIAL REDACTED: piped value]"
		secret = "[CREDENTIAL REDACTED: command secret]"
		usr    = "[CREDENTIAL REDACTED: Windows user]"
	)
	var err, innerErr error
	step := func(re *regexp2.Regexp, repl func(m *regexp2.Match) string) {
		if err != nil || innerErr != nil {
			return
		}
		rs, err = pyreSubRunes(re, rs, repl, 0)
	}
	step(e.urlUserinfo, func(m *regexp2.Match) string { return rdGroupStr(m, 1) + creds + "@" })
	step(e.pipedEcho, func(m *regexp2.Match) string {
		return rdGroupStr(m, 1) + rdGroupStr(m, 2) + arg + rdGroupStr(m, 4) + "|"
	})
	step(e.userFlag, func(m *regexp2.Match) string {
		value := strings.Trim(rdGroupStr(m, 3), "\"'")
		if !strings.Contains(value, ":") {
			return m.String()
		}
		if fm, ferr := pyreFullmatchRunes(e.uidGid, []rune(value)); ferr != nil {
			innerErr = ferr
		} else if fm != nil {
			return m.String()
		}
		return rdGroupStr(m, 1) + rdGroupStr(m, 2) + creds
	})
	step(e.secretFlag, func(m *regexp2.Match) string { return rdGroupStr(m, 1) + rdGroupStr(m, 2) + secret })
	step(e.netUseBefore, func(m *regexp2.Match) string { return rdGroupStr(m, 1) + secret })
	step(e.netUseAfter, func(m *regexp2.Match) string { return rdGroupStr(m, 1) + secret })
	step(e.winPass, func(m *regexp2.Match) string { return rdGroupStr(m, 1) + secret })
	step(e.winUser, func(m *regexp2.Match) string { return rdGroupStr(m, 1) + usr })
	step(e.bareUserinfo, func(m *regexp2.Match) string { return creds + "@" })
	if err == nil {
		err = innerErr
	}
	return rs, err
}

func rdLowerRunes(rs []rune) []rune {
	out := make([]rune, len(rs))
	for i, r := range rs {
		out[i] = unicode.ToLower(r)
	}
	return out
}

// rdFind is str.find(needle, from) for an ASCII needle on runes.
func rdFind(hay []rune, needle string, from int) int {
	n := len(needle)
	if from < 0 {
		from = 0
	}
	first := rune(needle[0])
	for i := from; i+n <= len(hay); i++ {
		if hay[i] != first {
			continue
		}
		j := 1
		for j < n && hay[i+j] == rune(needle[j]) {
			j++
		}
		if j == n {
			return i
		}
	}
	return -1
}

// rdIsPyLower is str.islower() of one character (Lowercase property).
func rdIsPyLower(r rune) bool {
	return unicode.Is(unicode.Lower, r) || unicode.Is(unicode.Other_Lowercase, r)
}

// assignments is _redact_assignments (its str.find path: the caller has
// ruled out U+0130, the only character whose lowercase changes the length).
func (e *rdEngine) assignments(text []rune) ([]rune, error) {
	low := rdLowerRunes(text)
	nxt := make([]int, len(rdAssignKeywords))
	found := false
	for i, kw := range rdAssignKeywords {
		nxt[i] = rdFind(low, kw, 0)
		if nxt[i] != -1 {
			found = true
		}
	}
	if !found {
		return text, nil
	}
	var out []rune
	copied, pos, n := 0, 0, len(text)
	for pos < n {
		best := -1
		for i, kw := range rdAssignKeywords {
			at := nxt[i]
			if at != -1 && at < pos {
				at = rdFind(low, kw, pos)
				nxt[i] = at
			}
			if at != -1 && (best == -1 || at < best) {
				best = at
			}
		}
		if best == -1 {
			break
		}
		start := best
		pos = start + 1
		m, err := pyreMatchAt(e.assign, text, start)
		if err != nil {
			return text, err
		}
		if m == nil {
			continue
		}
		head, _, headEnd, _ := pyreGroup(m, 1)
		tail, _, _, _ := pyreGroup(m, 2)
		fm, err := pyreFullmatchRunes(e.locatorSuffix, []rune(tail))
		if err != nil {
			return text, err
		}
		if fm != nil {
			continue
		}
		if start+3 <= n && string(low[start:start+3]) == "key" {
			if !rdKeyBeforeColonOK(text, start, head) {
				continue
			}
			if start > 0 && unicode.IsLetter(text[start-1]) && text[start] != 'K' && !rdEndsWithQualifier(low[:start]) {
				continue
			}
		}
		out = append(out, text[copied:headEnd]...)
		out = append(out, []rune(rdAssignPH)...)
		copied = m.Index + m.Length
		pos = copied
	}
	if out == nil {
		return text, nil
	}
	return append(out, text[copied:]...), nil
}

// rdKeyBeforeColonOK is _assign_key_before_colon_ok.
func rdKeyBeforeColonOK(text []rune, start int, head string) bool {
	eq, co := strings.IndexByte(head, '='), strings.IndexByte(head, ':')
	sep := -1
	for _, i := range []int{eq, co} {
		if i != -1 && (sep == -1 || i < sep) {
			sep = i
		}
	}
	if sep == -1 || head[sep] != ':' {
		return true
	}
	if start == 0 {
		return false
	}
	prev := text[start-1]
	return prev == '_' || prev == '-' || (text[start] == 'K' && rdIsPyLower(prev))
}

// rdEndsWithQualifier is text[:start].lower().endswith(_ASSIGN_QUALIFIERS)
// given the lowered runes (lowering is per character here).
func rdEndsWithQualifier(low []rune) bool {
	for _, q := range rdAssignQualifiers {
		if len(low) >= len(q) && rdFind(low[len(low)-len(q):], q, 0) == 0 {
			return true
		}
	}
	return false
}

// ---- custom pattern state ------------------------------------------------------

const rdCustomEnv = "TOKEN_OPTIMIZER_REDACT_PATTERNS_FILE"

// customRedactionInPlay reports whether credential_patterns could load any
// custom pattern state (a configured file, a broken configuration, or the
// default redact-patterns.json): TOKEN_OPTIMIZER_REDACT_PATTERNS_FILE in the
// environment, the settings.json "env" block naming it, or anything at
// <claude home>/token-optimizer/redact-patterns.json. Conservative: every
// home Python might resolve is checked, and any doubt answers true.
func customRedactionInPlay() bool {
	if strings.TrimSpace(os.Getenv(rdCustomEnv)) != "" {
		return true
	}
	dirs, sure := rdClaudeHomeCandidates()
	if !sure {
		return true
	}
	for _, d := range dirs {
		if rdSettingsMayName(filepath.Join(d, "settings.json")) {
			return true
		}
		if rdPathMayExist(filepath.Join(d, "token-optimizer", "redact-patterns.json")) {
			return true
		}
	}
	return false
}

// rdClaudeHomeCandidates lists every directory runtime_env.claude_home()
// could return (CLAUDE_CONFIG_DIR, then <home>/.claude for each home
// Path.home() or _safe_home() might pick).
func rdClaudeHomeCandidates() ([]string, bool) {
	var homes []string
	addHome := func(h string) {
		if h != "" {
			homes = append(homes, h)
		}
	}
	if runtime.GOOS == "windows" {
		if v, ok := os.LookupEnv("USERPROFILE"); ok {
			if v == "" {
				v = "."
			}
			addHome(v)
		}
		addHome(os.Getenv("HOMEDRIVE") + os.Getenv("HOMEPATH"))
		addHome(os.Getenv("HOME"))
	} else {
		v, ok := os.LookupEnv("HOME")
		if !ok {
			return nil, false // Python would ask pwd; not followed here
		}
		if v == "" {
			v = "/"
		}
		addHome(v)
		addHome(os.Getenv("USERPROFILE"))
	}
	addHome(os.Getenv("TEMP"))
	addHome(os.Getenv("TMP"))
	if len(homes) == 0 {
		homes = append(homes, "/tmp")
	}
	var dirs []string
	raw := os.Getenv("CLAUDE_CONFIG_DIR")
	for _, r := range raw {
		if r >= 0x1C && r <= 0x1F {
			return nil, false // Python strips these, Go's TrimSpace does not
		}
	}
	if cfg := strings.TrimSpace(raw); cfg != "" {
		if strings.HasPrefix(cfg, "~") {
			rest := cfg[1:]
			if rest != "" && rest[0] != '/' && rest[0] != '\\' {
				return nil, false // ~user
			}
			for _, h := range homes {
				dirs = append(dirs, h+rest)
			}
		} else {
			dirs = append(dirs, cfg)
		}
	}
	for _, h := range homes {
		dirs = append(dirs, filepath.Join(h, ".claude"))
	}
	return dirs, true
}

// rdSettingsMayName: settings_env_value could return a non-empty value for
// TOKEN_OPTIMIZER_REDACT_PATTERNS_FILE from this file.
func rdSettingsMayName(p string) bool {
	st, err := os.Stat(p)
	if err != nil {
		return !os.IsNotExist(err)
	}
	if !st.Mode().IsRegular() || st.Size() > 1_048_576 {
		return false // Python reads only a regular file up to 1 MB
	}
	data, err := os.ReadFile(p)
	if err != nil {
		return true
	}
	s := string(data)
	return strings.Contains(s, rdCustomEnv) || strings.Contains(s, `\u`)
}

func rdPathMayExist(p string) bool {
	_, err := os.Lstat(p)
	return err == nil || !os.IsNotExist(err)
}

// writeRedactStatusNoConfig mirrors the one side effect of the first
// credential_patterns._custom_state() call in a process when no custom
// pattern file is configured: _persist_custom_status writes
// <claude home>/token-optimizer/redact-patterns-status.json (source = the
// default pattern path, active, nothing loaded). It returns false, writing
// nothing, when it cannot be sure of the exact path and content Python would
// produce (custom state in play, CLAUDE_CONFIG_DIR set, an unusual home);
// write errors are swallowed as in Python.
func writeRedactStatusNoConfig(now time.Time) bool {
	if customRedactionInPlay() || strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")) != "" {
		return false
	}
	var home string
	if runtime.GOOS == "windows" {
		home = os.Getenv("USERPROFILE")
		if strings.ContainsRune(home, '/') {
			return false
		}
	} else {
		home = os.Getenv("HOME")
	}
	if home == "" || !filepath.IsAbs(home) || filepath.Clean(home) != home {
		return false
	}
	dir := filepath.Join(home, ".claude", "token-optimizer")
	src := filepath.Join(dir, "redact-patterns.json")
	var b strings.Builder
	b.WriteString("{\n  \"source\": ")
	b.WriteString(rdPyJSONString(src))
	b.WriteString(",\n  \"sha256\": null,\n  \"active\": true,\n  \"failure\": null,\n")
	b.WriteString("  \"patterns_loaded\": 0,\n  \"entries_rejected\": 0,\n  \"duplicates_skipped\": 0,\n")
	b.WriteString("  \"errors\": [],\n  \"updated_at\": ")
	b.WriteString(rdPyJSONString(rdPyISOUTC(now)))
	b.WriteString("\n}")
	if err := os.MkdirAll(dir, 0o777); err != nil {
		return true
	}
	tmp := filepath.Join(dir, "redact-patterns-status.json.tmp")
	if err := os.WriteFile(tmp, []byte(b.String()), 0o666); err != nil {
		return true
	}
	_ = os.Rename(tmp, filepath.Join(dir, "redact-patterns-status.json"))
	return true
}

// rdPyISOUTC is datetime.now(timezone.utc).isoformat().
func rdPyISOUTC(t time.Time) string {
	t = t.UTC()
	s := t.Format("2006-01-02T15:04:05")
	if us := t.Nanosecond() / 1000; us != 0 {
		s += fmt.Sprintf(".%06d", us)
	}
	return s + "+00:00"
}

// rdPyJSONString is json.dumps(s) (ensure_ascii=True).
func rdPyJSONString(s string) string {
	var b strings.Builder
	b.WriteByte('"')
	for _, r := range s {
		switch {
		case r == '"':
			b.WriteString(`\"`)
		case r == '\\':
			b.WriteString(`\\`)
		case r == '\n':
			b.WriteString(`\n`)
		case r == '\r':
			b.WriteString(`\r`)
		case r == '\t':
			b.WriteString(`\t`)
		case r == '\b':
			b.WriteString(`\b`)
		case r == '\f':
			b.WriteString(`\f`)
		case r < 0x20 || (r >= 0x7F && r <= 0xFFFF):
			fmt.Fprintf(&b, `\u%04x`, r)
		case r > 0xFFFF:
			r -= 0x10000
			fmt.Fprintf(&b, `\u%04x\u%04x`, 0xD800+(r>>10), 0xDC00+(r&0x3FF))
		default:
			b.WriteRune(r)
		}
	}
	b.WriteByte('"')
	return b.String()
}
