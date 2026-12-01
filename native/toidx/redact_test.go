package main

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/dlclark/regexp2"
)

// Vectors are copied from the Python suite (tests/test_credential_patterns.py,
// test_credential_patterns_url_hardening.py, test_redaction_vectors.py (read
// from its JSON fixture), test_redaction_assignment_rule.py,
// test_placeholder_interior_redaction.py, test_cli_password_redaction.py,
// test_command_text_redaction.py, test_credential_redaction_gating.py,
// test_redaction_speed.py, test_redaction_before_truncation.py,
// test_archive_cap_redaction.py, test_redaction_boundary_guards.py). Python
// asserts mostly "secret absent / context present"; those are kept as is.
// Exact outputs marked "derived" were worked out by hand from CPython re
// semantics and credential_patterns.py (no Python was run).

func rdMust(t *testing.T, text string, command bool) string {
	t.Helper()
	out, ok := redactCredentials(text, command)
	if !ok {
		t.Fatalf("redactCredentials(%q, %v): ok=false", text, command)
	}
	return out
}

func rdAbsent(t *testing.T, text string, command bool, secrets ...string) string {
	t.Helper()
	out := rdMust(t, text, command)
	for _, s := range secrets {
		if strings.Contains(out, s) {
			t.Errorf("redact(%q): %q survived: %q", text, s, out)
		}
	}
	return out
}

func TestRedactSharedVectors(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "tests", "fixtures", "redaction_vectors.json"))
	if err != nil {
		t.Fatalf("read fixture: %v", err)
	}
	var doc struct {
		Vectors []struct {
			Name    string   `json:"name"`
			Input   []string `json:"input"`
			Absent  []string `json:"absent"`
			Present []string `json:"present"`
		} `json:"vectors"`
	}
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatalf("parse fixture: %v", err)
	}
	if len(doc.Vectors) == 0 {
		t.Fatal("no vectors")
	}
	for _, v := range doc.Vectors {
		out := rdMust(t, strings.Join(v.Input, ""), false)
		for _, n := range v.Absent {
			if strings.Contains(out, n) {
				t.Errorf("%s: %q survived: %q", v.Name, n, out)
			}
		}
		for _, n := range v.Present {
			if !strings.Contains(out, n) {
				t.Errorf("%s: %q was wrongly removed: %q", v.Name, n, out)
			}
		}
	}
}

func TestRedactURLAuthParams(t *testing.T) {
	const (
		tok    = "FAKE_URL_TOKEN_123"
		apiKey = "FAKE_API_KEY_456"
		access = "FAKE_ACCESS_789"
		auth   = "FAKE_AUTH_000"
		ph     = "[CREDENTIAL REDACTED: URL auth param]"
	)
	for _, c := range []struct{ raw, secret string }{
		{"GET https://example.com/alerts?token=" + tok + " HTTP/1.1", tok},
		{"curl https://api.example.com/v1/data?api_key=" + apiKey, apiKey},
		{"https://x.example.com/p?access_token=" + access + "&next=1", access},
		{"https://x.example.com/p?auth=" + auth, auth},
		{"https://x.example.com/p?api-key=" + apiKey, apiKey},
		{"wss://x.example.com/stream?key=" + tok, tok},
	} {
		out := rdAbsent(t, c.raw, false, c.secret)
		if !strings.Contains(out, ph) {
			t.Errorf("%q: no URL auth param placeholder: %q", c.raw, out)
		}
	}
	if got := rdMust(t, "https://example.com/a?token="+tok, false); got != "https://example.com/a?token="+ph {
		t.Errorf("param name not preserved: %q", got)
	}
	out := rdAbsent(t, "https://example.com/a?access_token="+access+"&page=2&sort=asc", false, access)
	if !strings.Contains(out, "&page=2&sort=asc") {
		t.Errorf("following params swallowed: %q", out)
	}
	for _, name := range []string{"password", "passwd", "pwd", "secret", "client_secret", "client-secret",
		"refresh_token", "id_token", "session", "sessionid", "sig", "signature", "authorization", "bearer", "jwt",
		"session_token", "session-token"} {
		out := rdAbsent(t, "https://x.com/a?"+name+"=FAKE_SECRET_VALUE_123&next=2", false, "FAKE_SECRET_VALUE_123")
		if !strings.Contains(out, ph) || !strings.Contains(out, "&next=2") || !strings.Contains(out, "?"+name+"=") {
			t.Errorf("%s: %q", name, out)
		}
	}
	exact := map[string]string{
		"https://x.com/l?password=Sup3r[Secret]!&u=bob": "https://x.com/l?password=" + ph + "&u=bob",
		// derived
		"https://x.com/cb#access_token=FAKE_FRAG_SECRET&token_type=bearer": "https://x.com/cb#access_token=" + ph + "&token_type=bearer",
		"https://x.com/a?token=FAKE_SECRET#section-anchor":                 "https://x.com/a?token=" + ph + "#section-anchor",
		"https://x.com/a?foo=1;password=SEKRETVAL":                         "https://x.com/a?foo=1;password=" + ph,
		"https://x.com/a?token=Bearer FAKETOKEN123456789012345678901234":   "https://x.com/a?token=[CREDENTIAL REDACTED: Bearer token]",
	}
	for in, want := range exact {
		if got := rdMust(t, in, false); got != want {
			t.Errorf("redact(%q)\n got %q\nwant %q", in, got, want)
		}
	}
	for _, benign := range []string{
		"https://example.com/list?page=2&sort=asc",
		"https://example.com/items?monkey=1&donkey=2",
		"https://example.com/search?q=token+auth&lang=en",
		"https://example.com/x?tokenizer=fast",
		"https://x.com/s?page=SOMEVALUE", "https://x.com/s?monkey=SOMEVALUE", "https://x.com/s?tokenizer=SOMEVALUE",
		"https://x.com/s?keyboard=SOMEVALUE", "https://x.com/s?sessions_count=SOMEVALUE",
	} {
		if got := rdMust(t, benign, false); got != benign {
			t.Errorf("benign %q changed: %q", benign, got)
		}
	}
}

func TestRedactExistingPatternsAndGitLab(t *testing.T) {
	exact := map[string]string{ // derived
		"AKIA" + strings.Repeat("A", 16):            "[CREDENTIAL REDACTED: AWS access key]",
		"gho_" + strings.Repeat("b", 36):            "[CREDENTIAL REDACTED: GitHub OAuth token]",
		"Authorization: Bearer abc.def_ghi-123456":  "Authorization: [CREDENTIAL REDACTED: Bearer token]",
		"postgres://user:s3cret@db.example.com/app": "[CREDENTIAL REDACTED: Database URI]db.example.com/app",
	}
	for in, want := range exact {
		if got := rdMust(t, in, false); got != want {
			t.Errorf("redact(%q) = %q, want %q", in, got, want)
		}
	}
	body := "AbCdEfGhIjKlMnOpQrSt"
	for _, prefix := range []string{"glpat", "gldt", "glrt", "glcbt", "glptt", "glft", "glimt", "glagent", "glsoat"} {
		out := rdAbsent(t, "echo "+prefix+"-"+body+" | docker login --password-stdin registry.example.com", false, body)
		if !strings.Contains(out, "[CREDENTIAL REDACTED: GitLab token]") {
			t.Errorf("%s: %q", prefix, out)
		}
	}
	rdAbsent(t, "PRIVATE-TOKEN: glpat-"+body+".01.abcdef123 end", false, "abcdef123", body)
	for _, benign := range []string{"glpat-", "glpat-short", "the glpat- prefix", "gl-pat-" + body, "glob-" + body} {
		if got := rdMust(t, benign, false); got != benign {
			t.Errorf("benign %q changed: %q", benign, got)
		}
	}
	if !rdMayContainCredentials("x glpat-" + body) {
		t.Error("prefilter missed glpat-")
	}
}

func TestRedactAssignmentRule(t *testing.T) {
	for _, c := range []struct{ text, secret, keeps string }{
		{"PASSWORD=hunter2FAKE ./deploy.sh", "hunter2FAKE", "PASSWORD="},
		{"db_passwd: FAKEpw99Zz", "FAKEpw99Zz", "db_passwd: "},
		{"API_KEY = \"FAKEspacedQuoted7\"", "FAKEspacedQuoted7", "API_KEY = \""},
		{"client-secret=FAKEclientSecret1,", "FAKEclientSecret1", "client-secret="},
		{"export STRIPE_SECRET_KEY=FAKEstripeSecretVal9", "FAKEstripeSecretVal9", "STRIPE_SECRET_KEY="},
		{"{'auth_token': 'FAKEdictTokenVal3'}", "FAKEdictTokenVal3", "'auth_token': '"},
		{"apikey=FAKErunTogether88", "FAKErunTogether88", "apikey="},
		{"MY_CREDENTIAL=FAKEcredVal66", "FAKEcredVal66", "MY_CREDENTIAL="},
		{"PASSWORD=12345678", "12345678", "PASSWORD="},
		{"f(api_key=api_key)", "api_key)", ""},
		{"PWD=/Users/someone/project", "/Users/someone", ""},
		{"token: <your-token>", "<your-token>", ""},
	} {
		out := rdAbsent(t, c.text, false, c.secret)
		if !strings.Contains(out, c.keeps) {
			t.Errorf("%q: %q lost: %q", c.text, c.keeps, out)
		}
	}
	for _, text := range []string{
		"the token count is 500", "token_count = len(x)", "max_tokens=4096", "tokens: 1200", "key: 5", "key: true",
		"headers = {'x': token}", "if token == expected:", "const tokenizer = new Tokenizer()",
		"KEY_FILE=/etc/app/key.pem", "SECRET_NAME=prod-db", "password: $DB_PASS", "password: ${DB_PASS}",
		"apiKey: string;", "api_key: Optional[str] = None", "password = os.environ['X']", "key = get_key()",
		"https://x.com/s?monkey=SOMEVALUE", "token_type=bearer", `max_tokens="4096"`, `ok="true" password="false"`,
	} {
		if got := rdMust(t, text, false); got != text {
			t.Errorf("kept %q changed: %q", text, got)
		}
	}
	exact := map[string]string{ // derived
		"PASSWORD=hunter2FAKE ./deploy.sh":     "PASSWORD=[CREDENTIAL REDACTED: Secret assignment] ./deploy.sh",
		"API_KEY = \"FAKEspacedQuoted7\"":      "API_KEY = \"[CREDENTIAL REDACTED: Secret assignment]\"",
		"{'auth_token': 'FAKEdictTokenVal3'}":  "{'auth_token': '[CREDENTIAL REDACTED: Secret assignment]'}",
		"password: FAKEpwLine1\nhost: example": "password: [CREDENTIAL REDACTED: Secret assignment]\nhost: example",
		"a [CREDENTIAL REDACTED: JWT] b token=FAKEsecretValue9 c [CREDENTIAL REDACTED: Bearer token] d": "a [CREDENTIAL REDACTED: JWT] b token=[CREDENTIAL REDACTED: Secret assignment] c [CREDENTIAL REDACTED: Bearer token] d",
	}
	for in, want := range exact {
		if got := rdMust(t, in, false); got != want {
			t.Errorf("redact(%q)\n got %q\nwant %q", in, got, want)
		}
	}
	text := "PASSWORD=hunter2FAKE\nx: \"token\": \"FAKEv\""
	once := rdMust(t, text, false)
	if twice := rdMust(t, once, false); twice != once {
		t.Errorf("not idempotent: %q -> %q", once, twice)
	}
	out := rdAbsent(t, "password: FAKEpwLine1\nhost: example\nname: x", false, "FAKEpwLine1")
	if !strings.Contains(out, "host: example\nname: x") {
		t.Errorf("value crossed a line: %q", out)
	}
	for _, blob := range []string{strings.Repeat("key", 70000), strings.Repeat("api_key_", 30000),
		strings.Repeat("token=", 40000), strings.Repeat("password:", 25000)} {
		t0 := time.Now()
		rdMust(t, blob, false)
		if d := time.Since(t0); d > 5*time.Second {
			t.Errorf("keyword-dense %q...: %v", blob[:12], d)
		}
	}
}

func TestRedactPlaceholderInterior(t *testing.T) {
	ghp := "ghp_" + strings.Repeat("B", 36)
	jwt := "eyJ" + strings.Repeat("D", 15) + "." + strings.Repeat("E", 15) + "." + strings.Repeat("F", 15)
	skant := "sk-ant-" + strings.Repeat("C", 30)
	for _, s := range []string{ghp, jwt, skant} {
		rdAbsent(t, "[CREDENTIAL REDACTED: "+s+"]", false, s)
	}
	out := rdAbsent(t, "pre [CREDENTIAL REDACTED: label "+ghp+" tail] post", false, ghp)
	if want := "pre [CREDENTIAL REDACTED: label GitHub PAT classic tail] post"; out != want { // derived
		t.Errorf("got %q, want %q", out, want)
	}
	for _, label := range []string{"Bearer token", "AWS access key", "JWT", "GitHub PAT classic", "URL auth param", "MySQL password flag"} {
		text := "x [CREDENTIAL REDACTED: " + label + "] y"
		if got := rdMust(t, text, false); got != text {
			t.Errorf("legit placeholder %q changed: %q", label, got)
		}
	}
	once := rdMust(t, "[CREDENTIAL REDACTED: "+ghp+"]", false)
	if once != "[CREDENTIAL REDACTED: GitHub PAT classic]" { // derived
		t.Errorf("spoofed placeholder -> %q", once)
	}
	if twice := rdMust(t, once, false); twice != once {
		t.Errorf("not idempotent: %q", twice)
	}
	rdAbsent(t, "[CREDENTIAL REDACTED: label] then "+ghp, false, ghp)
	if got := rdMust(t, "a [CREDENTIAL REDACTED: Stripe live key] b", false); got != "a [CREDENTIAL REDACTED: Stripe live key] b" {
		t.Errorf("closed placeholder changed: %q", got)
	}
	secret := "ghp_Q7r8T9u0V1w2X3y4Z5a6B7c8D9e0F1g2H3i4"
	rdAbsent(t, "[CREDENTIAL REDACTED: "+strings.Repeat("x", 300)+secret+"]", false, "Q7r8T9u0V1w2")
}

func TestRedactCLIPasswordFlags(t *testing.T) {
	for _, c := range []struct{ cmd, secret string }{
		{`psql --password="s3 cret" -h db`, "s3 cret"},
		{"tool --password='qq' x", "qq"},
		{"tool --password=plain", "plain"},
		{"tool --password plain2", "plain2"},
		{"tool --PASSWD=upper", "upper"},
		{"cli --auth-token=abc.def", "abc.def"},
		{"cli --passcode 123456", "123456"},
		{`mysql -u root -p"quo ted" -e 1`, "quo ted"},
		{"MySQL -pSeCr -e 1", "SeCr"},
		{"mysql -u root -pS3 -P 3306", "S3"},
		{"mariadb -pmm -e 1", "mm"},
		{"sshpass -p hunter ssh box", "hunter"},
		{"sshpass -p 'h u' ssh box", "h u"},
		{"redis-cli -a pw ping", "pw"},
		{"redis-cli -h host -a 'p w' ping", "p w"},
		{`mysql --password="long form" -e 1`, "long form"},
		{"mysql --password='lf2' -e 1", "lf2"},
		{"mysql -u root --password lf3 -e 1", "lf3"},
		{"mariadb --password=lf4", "lf4"},
	} {
		out := rdAbsent(t, c.cmd, false, c.secret)
		if !strings.Contains(out, "[CREDENTIAL REDACTED:") {
			t.Errorf("%q: no placeholder: %q", c.cmd, out)
		}
	}
	for _, cmd := range []string{
		"mysql -u root -P 3306 -e 1", "docker login --password-stdin", "tool --password-file /x/y",
		"mysql -u root -p -e 1", "sshpass -p", "grep -p pattern file", "curl -a x", "redis-cli -a",
		"tool --password", "mysql --password-stdin", "mysql --password-file /x/y", "mariadb --password-stdin",
		"sshpass --passcode-x",
	} {
		if got := rdMust(t, cmd, false); got != cmd {
			t.Errorf("unchanged %q changed: %q", cmd, got)
		}
	}
	out := rdMust(t, "mysql -u root -pS3 -P 3306 -e 1", false)
	if !strings.Contains(out, "-P 3306") || strings.Contains(out, "S3") {
		t.Errorf("port flag: %q", out)
	}
	once := rdMust(t, `psql --password="s3 cret" -h db`, false)
	if twice := rdMust(t, once, false); twice != once {
		t.Errorf("not idempotent: %q -> %q", once, twice)
	}
	exact := map[string]string{ // derived
		"tool --password=plain":              "tool --password=[CREDENTIAL REDACTED: CLI password flag (long)]",
		"MySQL -pSeCr -e 1":                  "MySQL -p[CREDENTIAL REDACTED: MySQL password flag] -e 1",
		"mysql -u root -pSup3rS3cretFAKE db": "mysql -u root -p[CREDENTIAL REDACTED: MySQL password flag] db",
	}
	for in, want := range exact {
		if got := rdMust(t, in, false); got != want {
			t.Errorf("redact(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestRedactCommandText(t *testing.T) {
	cases := []struct{ cmd, secret string }{
		{"curl -u deploy:CurlPwFAKE9 https://example.com/x", "CurlPwFAKE9"},
		{"export DB_PASSWORD='correct horse FAKE' && ./migrate", "horse FAKE"},
		{"PASSWORD=hunter2FAKE ./deploy.sh", "hunter2FAKE"},
		{"API_KEY=FAKEenvApiKeyQw7Lm3 make deploy", "FAKEenvApiKeyQw7Lm3"},
		{"git clone deploy:GitFAKEpw9@git.example.com:team/repo", "GitFAKEpw9"},
		{"mysql -u root -pSup3rS3cretFAKE db", "Sup3rS3cretFAKE"},
		{"echo PipedFAKEsecret77 | docker login --password-stdin", "PipedFAKEsecret77"},
		{"tool --token FlagFAKEtoken5 run", "FlagFAKEtoken5"},
		{"echo start; " + strings.Repeat("x", 470) + " API_KEY=STRADDLEfakeKeyValue12345 end", "STRADDLEfake"},
	}
	for _, c := range cases {
		rdAbsent(t, c.cmd, true, c.secret)
	}
	out := rdMust(t, "curl -u deploy:CurlPwFAKE9 https://example.com/x", true)
	if !strings.HasPrefix(out, "curl -u ") || !strings.HasSuffix(out, " https://example.com/x") ||
		strings.Contains(out, "CurlPwFAKE9") || strings.Contains(out, "deploy") {
		t.Errorf("command structure: %q", out)
	}
	plain := "usage: echo hi | wc -l  (see -u user:pass docs)"
	if got := rdMust(t, plain, false); got != plain {
		t.Errorf("non-command text rewritten: %q", got)
	}
	exact := map[string]string{ // derived
		"curl -u deploy:CurlPwFAKE9 https://example.com/x":       "curl -u [CREDENTIAL REDACTED: user:password] https://example.com/x",
		"echo PipedFAKEsecret77 | docker login --password-stdin": "echo [CREDENTIAL REDACTED: piped value] | docker login --password-stdin",
		"tool --token FlagFAKEtoken5 run":                        "tool --token [CREDENTIAL REDACTED: command secret] run",
		"export DB_PASSWORD='correct horse FAKE' && ./migrate":   "export DB_PASSWORD='[CREDENTIAL REDACTED: Database env password]' && ./migrate",
		"git clone deploy:GitFAKEpw9@git.example.com:team/repo":  "git clone [CREDENTIAL REDACTED: user:password]@git.example.com:team/repo",
		"docker run -u 1000:1000 img":                            "docker run -u 1000:1000 img",
		"net use \\\\srv\\share Secr3t /user:bob":                "net use \\\\srv\\share [CREDENTIAL REDACTED: command secret] /user:[CREDENTIAL REDACTED: Windows user]",
		"cmdkey /pass:Hunter2":                                   "cmdkey /pass:[CREDENTIAL REDACTED: command secret]",
		"docker pull img:tag@sha256:abcdef":                      "docker pull img:tag@sha256:abcdef",
	}
	for in, want := range exact {
		if got := rdMust(t, in, true); got != want {
			t.Errorf("redact(%q, command)\n got %q\nwant %q", in, got, want)
		}
	}
}

// rdUngated is test_credential_redaction_gating._ungated: every pattern,
// template substitution, no anchors, no placeholder protection.
func rdUngated(t *testing.T, text string) string {
	t.Helper()
	e, err := rdEngineGet()
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range e.pats {
		ph := "[CREDENTIAL REDACTED: " + p.label + "]"
		keep := p.keep
		text = pySub(p.re, text, func(m *regexp2.Match) string {
			if keep {
				if g := m.GroupByName("keep"); g != nil && len(g.Captures) > 0 {
					return g.String() + ph
				}
				return ph
			}
			return ph
		}, 0)
	}
	return text
}

var rdGatingSecrets = func() []string {
	letters := "ABCDEFGHIJKLMNOPQRSTUVWXYZ"
	alnum := letters + "0123456789"
	return []string{
		"AKIA" + "IOSFODNN7EXAMPLE",
		"sk-" + alnum, "sk-ant-" + alnum, "ghp_" + alnum, "gho_" + alnum, "ghs_" + alnum, "ghr_" + alnum,
		"github_pat_" + strings.Repeat("A", 82), "npm_" + alnum,
		"xoxb-" + "123456789012-" + letters[:24], "xoxp-" + "123456789012-" + letters[:24], "xoxa-" + "123456789012-" + letters[:24],
		"sk_live_" + letters, "rk_live_" + letters, "hf_" + strings.Repeat("a", 34),
		"glpat-" + alnum, "glrt-" + alnum,
		"Authorization: Bearer " + "abcdefghijklmnopqrstuvwxyz",
		"AIza" + "SyA-" + alnum[:35], "ya29." + alnum,
		"eyJ" + "hbGciOiJIUzI1NiJ9." + "eyJzdWIiOiIxMjM0In0." + "abcdefghijklmnopqrstuvwxyz",
		"-----BEGIN " + "RSA PRIVATE KEY-----",
		"postgres://" + "user:s3cr3t@db.example.com:5432/app",
		"https://" + "alice:hunter2@example.com/path",
		"curl https://api.example.com/v1?" + "access_token=abcdef0123456789abcdef",
		"mysql -u root -p" + "S3cretPass -e 'select 1'",
		"PGPASSWORD=" + "hunter22 psql -h db",
		"aws_secret_access_key = " + "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY",
		`"SecretAccessKey": "` + "wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY" + `"`,
		"psql --password=" + "hunter23 -h db",
		"some-tool --auth-token " + "tok3nvalue --verbose",
		"sshpass -p " + "hunter24 ssh box",
		"redis-cli -a " + "hunter25 ping",
	}
}()

func rdRealisticLines(n int) []string {
	tmpl := []func(i, j int) string{
		func(i, j int) string { return fmt.Sprintf("Compiling src/module_%d.c", i) },
		func(i, j int) string { return fmt.Sprintf("   -> Installing package-%d 1.%d.0", i, j) },
		func(i, j int) string { return fmt.Sprintf("GET /api/users/%d 200 %dms", i, j) },
		func(i, j int) string {
			return fmt.Sprintf("-rw-r--r--  1 alex staff  %d Sep  2 12:%02d file_%d.py", j, i, i)
		},
		func(i, j int) string { return fmt.Sprintf("npm WARN deprecated lib-%d@%d.0.0", i, j) },
		func(i, j int) string { return fmt.Sprintf("PASSED tests/test_thing_%d.py::test_case_%d", i, j) },
		func(i, j int) string { return fmt.Sprintf("[INFO] worker-%d processed batch %d in %dms", i, j, j) },
		func(i, j int) string { return fmt.Sprintf("modified:   src/app/component_%d.tsx", i) },
		func(i, j int) string {
			return fmt.Sprintf("https://registry.npmjs.org/package-%d/-/package-%d-1.%d.tgz", i, i, j)
		},
		func(i, j int) string { return fmt.Sprintf("export PATH=/usr/local/bin:$PATH  # item %d", i) },
	}
	out := make([]string, n)
	for k := 0; k < n; k++ {
		out[k] = tmpl[(k*7+3)%len(tmpl)](k%97, k%53)
	}
	return out
}

func TestRedactGatingMatchesUngated(t *testing.T) {
	for _, secret := range rdGatingSecrets {
		line := "prefix text " + secret + " suffix"
		gated := rdMust(t, line, false)
		if strings.Contains(gated, secret) {
			t.Errorf("secret survived: %q", gated)
		}
		if ref := rdUngated(t, line); gated != ref {
			t.Errorf("gated != ungated for %q\n gated %q\n   ref %q", secret, gated, ref)
		}
	}
	lines := rdRealisticLines(2000)
	for k, s := range rdGatingSecrets {
		at := (k * 71) % len(lines)
		lines = append(lines[:at], append([]string{s}, lines[at:]...)...)
	}
	text := strings.Join(lines, "\n")
	if got, ref := rdMust(t, text, false), rdUngated(t, text); got != ref {
		t.Errorf("gated != ungated on realistic text")
	}
	out := rdMust(t, "aws_secret_access_key = wJalrXUtnFEMI/K7MDENG/bPxRfiCYEXAMPLEKEY", false)
	if strings.Contains(out, "wJalrXUtnFEMI") || !strings.Contains(out, "AWS secret key") {
		t.Errorf("aws secret spelling: %q", out)
	}
	once := rdMust(t, "Authorization: Bearer abcdefghijklmnop", false)
	if twice := rdMust(t, once, false); twice != once {
		t.Errorf("not idempotent: %q", twice)
	}
}

func TestRedactAdversarialSpeed(t *testing.T) {
	const size = 200 * 1024
	fill := func(unit string) string { return strings.Repeat(unit, size/len(unit)+1)[:size] }
	cases := map[string]string{
		"jwt-header-run":               fill("eyJ"),
		"jwt-header-dash-run":          fill("eyJ-"),
		"jwt-short-gaps":               fill("eyJ" + strings.Repeat("A", 20)),
		"jwt-dotted-no-third":          fill("eyJ" + strings.Repeat("A", 10) + "." + strings.Repeat("B", 12) + ".C "),
		"jwt-header-then-dots":         "eyJ" + strings.Repeat("A", 9) + "." + fill("eyJ"),
		"unclosed-placeholder":         fill("[CREDENTIAL REDACTED: ") + fill("[CREDENTIAL REDACTED: "),
		"unclosed-placeholder-in-text": "x " + strings.Repeat(fill("[CREDENTIAL REDACTED: a "), 2),
		"bearer-run":                   fill("Bearer "),
		"keyword-run":                  fill("key"),
		"assignment-run":               fill("api_key="),
	}
	for name, text := range cases {
		t0 := time.Now()
		rdMust(t, text, false)
		if d := time.Since(t0); d > 5*time.Second {
			t.Errorf("%s: %v", name, d)
		}
	}
	seg := "AbCdEfGhIjKlMn"
	jwt := "eyJ" + seg + "." + seg + "." + seg
	for _, text := range []string{"auth " + jwt + " end", "MEDX-123456-" + jwt, "x" + jwt, "Authorization: Bearer " + jwt,
		`"t":"` + jwt + `"`, "jwt=" + jwt, "x\n" + jwt} {
		rdAbsent(t, text, false, seg)
	}
}

func TestRedactStraddlingAndLargeInput(t *testing.T) {
	token := "ghp_Q7r8T9u0V1w2X3y4Z5a6B7c8D9e0F1g2H3i4"
	dbURI := "postgres://svc:Sup3rS3cretPw!@db.internal/app"
	pem := "-----BEGIN PRIVATE KEY-----\nMIIEvQIBADANBgkqhkiG9w0BAQEFAASCBKcwggSjAgEAAoIBAQC7Zk3Lm9Xq\n-----END PRIVATE KEY-----"
	for _, c := range []struct {
		secret string
		frags  []string
	}{
		{token, []string{"Q7r8T9u0", "ghp_"}},
		{dbURI, []string{"Sup3rS3cretPw"}},
		{pem, []string{"MIIEvQIBADANBg", "BKcwggSjAgEA"}},
	} {
		rdAbsent(t, strings.Repeat("a", 482)+c.secret+" tail", false, c.frags...)
		rdAbsent(t, "we decided to use "+strings.Repeat("a", 120)+c.secret+" for auth.\n", false, c.frags...)
	}
	// test_archive_cap_redaction: a token right at the 5 MB cap, then text after.
	const capBytes = 5_242_880
	body := strings.Repeat("a", capBytes-18) + token + " tail\n" + strings.Repeat("b", 1000)
	t0 := time.Now()
	out := rdAbsent(t, body, false, "Q7r8T9u0", "ghp_")
	t.Logf("5 MB with one token: %v", time.Since(t0))
	if len(out) != len(body)-len(token)+len("[CREDENTIAL REDACTED: GitHub PAT classic]") {
		t.Errorf("unexpected output length %d", len(out))
	}
	// 5 MB of realistic, URL-heavy, clean output: every gate fires, nothing changes.
	var b strings.Builder
	for _, l := range rdRealisticLines(120000) {
		b.WriteString(l)
		b.WriteString(" token budget\n")
	}
	clean := b.String()
	t0 = time.Now()
	if got := rdMust(t, clean, false); got != clean {
		t.Errorf("clean realistic text changed")
	}
	d := time.Since(t0)
	t.Logf("%d bytes of realistic clean text: %v", len(clean), d)
	if d > 20*time.Second {
		t.Errorf("too slow: %v", d)
	}
}

func TestRedactHandOffCases(t *testing.T) {
	for _, s := range []string{"a\xffb token=x", "İ token=abc", "Ɤ key=abc", "\U00010400 password=x"} {
		if _, ok := redactCredentials(s, false); ok {
			t.Errorf("redactCredentials(%q) ok=true, want a hand-off", s)
		}
	}
	if out, ok := redactCredentials("Привет, 世界 é token=FAKEtokVal9", false); !ok || strings.Contains(out, "FAKEtokVal9") {
		t.Errorf("ordinary non-ASCII text: %q %v", out, ok)
	}
	if out, ok := redactCredentials("", false); !ok || out != "" {
		t.Errorf("empty: %q %v", out, ok)
	}
}

func rdIsolateHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	for _, k := range []string{"HOME", "USERPROFILE", "TEMP", "TMP"} {
		t.Setenv(k, home)
	}
	for _, k := range []string{"HOMEDRIVE", "HOMEPATH", "CLAUDE_CONFIG_DIR", rdCustomEnv} {
		t.Setenv(k, "")
	}
	return home
}

func TestCustomRedactionInPlay(t *testing.T) {
	home := rdIsolateHome(t)
	if customRedactionInPlay() {
		t.Fatal("nothing configured, got true")
	}
	t.Setenv(rdCustomEnv, "/x/patterns.json")
	if !customRedactionInPlay() {
		t.Error("env var set, got false")
	}
	t.Setenv(rdCustomEnv, "  ")
	if customRedactionInPlay() {
		t.Error("blank env var, got true")
	}
	claude := filepath.Join(home, ".claude")
	if err := os.MkdirAll(filepath.Join(claude, "token-optimizer"), 0o755); err != nil {
		t.Fatal(err)
	}
	settings := filepath.Join(claude, "settings.json")
	if err := os.WriteFile(settings, []byte(`{"env": {"OTHER": "1"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if customRedactionInPlay() {
		t.Error("unrelated settings, got true")
	}
	if err := os.WriteFile(settings, []byte(`{"env": {"`+rdCustomEnv+`": "/p.json"}}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !customRedactionInPlay() {
		t.Error("settings env names the file, got false")
	}
	if err := os.Remove(settings); err != nil {
		t.Fatal(err)
	}
	pf := filepath.Join(claude, "token-optimizer", "redact-patterns.json")
	if err := os.WriteFile(pf, []byte(`{"patterns": []}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if customRedactionInPlay() {
		t.Error("default pattern file with an empty list loads natively, got true")
	}
	if err := os.WriteFile(pf, []byte(`{"patterns": ["MYCO-[0-9]{8}"]}`), 0o644); err != nil {
		t.Fatal(err)
	}
	if !customRedactionInPlay() {
		t.Error("a pattern whose probe verdicts are not cached yet must hand off, got false")
	}
	if err := os.WriteFile(pf, []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	if !customRedactionInPlay() {
		t.Error("a pattern file without a patterns list is a failed load, got false")
	}
	other, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	rdIsolateHome(t)
	if err := os.MkdirAll(filepath.Join(other, "token-optimizer"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "token-optimizer", "redact-patterns.json"), []byte("{}"), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", other)
	if !customRedactionInPlay() {
		t.Error("CLAUDE_CONFIG_DIR pattern file exists and is broken, got false")
	}
}

func TestWriteRedactStatusNoConfig(t *testing.T) {
	home := rdIsolateHome(t)
	now := time.Date(2026, 11, 29, 10, 20, 30, 123456789, time.UTC)
	if !writeRedactStatus(now) {
		t.Fatal("writeRedactStatus = false")
	}
	dir := filepath.Join(home, ".claude", "token-optimizer")
	got, err := os.ReadFile(filepath.Join(dir, "redact-patterns-status.json"))
	if err != nil {
		t.Fatal(err)
	}
	src := strings.ReplaceAll(filepath.Join(dir, "redact-patterns.json"), `\`, `\\`)
	want := "{\n  \"source\": \"" + src + "\",\n  \"sha256\": null,\n  \"active\": true,\n  \"failure\": null,\n" +
		"  \"patterns_loaded\": 0,\n  \"entries_rejected\": 0,\n  \"duplicates_skipped\": 0,\n" +
		"  \"errors\": [],\n  \"updated_at\": \"2026-11-29T10:20:30.123456+00:00\"\n}"
	if runtime.GOOS == "windows" {
		want = strings.ReplaceAll(want, "\n", "\r\n") // Path.write_text is text mode
	}
	if string(got) != want {
		t.Errorf("status file\n got %q\nwant %q", got, want)
	}
	if rdPyISOUTC(time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)) != "2026-01-02T03:04:05+00:00" {
		t.Error("isoformat without microseconds")
	}
	// json.dumps (ensure_ascii=True): non-ASCII and DEL escaped. Escapes are
	// spelled out so no tool can turn them into characters.
	bs := `\`
	wantJSON := `"` + bs + "u00e9" + bs + "ud83d" + bs + "ude00" + `\"\\\n` + bs + "u0001" + bs + "u007f" + `/"`
	if got := rdPyJSONString("\xc3\xa9\xf0\x9f\x98\x80\"\\\n\x01\x7f/"); got != wantJSON {
		t.Errorf("json.dumps = %s", got)
	}
	// CLAUDE_CONFIG_DIR: the status file goes to <dir>/token-optimizer.
	cfg, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", cfg)
	if !writeRedactStatus(now) {
		t.Fatal("CLAUDE_CONFIG_DIR set to a plain directory: writeRedactStatus = false")
	}
	if _, err := os.Stat(filepath.Join(cfg, "token-optimizer", "redact-patterns-status.json")); err != nil {
		t.Errorf("status file under CLAUDE_CONFIG_DIR: %v", err)
	}
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(cfg, "missing"))
	if writeRedactStatus(now) {
		t.Error("CLAUDE_CONFIG_DIR naming a missing directory: Python warns on stderr, want false")
	}
}
