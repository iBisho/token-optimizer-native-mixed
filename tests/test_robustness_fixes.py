"""Tests for medium-severity robustness fixes.

M-12: missing credential patterns (mysql -p, PGPASSWORD=, AWS secret key)
M-16: Bearer pattern re-matches its own placeholder (idempotency)
N-3: MySQL inline-password pattern is case-insensitive
"""
import os
import sys

SCRIPTS = os.path.join(
    os.path.dirname(os.path.dirname(os.path.abspath(__file__))),
    "skills", "token-optimizer", "scripts",
)
sys.path.insert(0, SCRIPTS)


# ---------------------------------------------------------------------------
# M-12: missing credential patterns
# ---------------------------------------------------------------------------
class TestMissingCredentialPatterns:
    def test_mysql_inline_password_redacted(self):
        from credential_patterns import redact_credentials
        out = redact_credentials("mysql -u root -pSECRET123 -h localhost")
        assert "SECRET123" not in out
        assert "[CREDENTIAL REDACTED:" in out

    def test_pgpassword_env_redacted(self):
        from credential_patterns import redact_credentials
        out = redact_credentials("PGPASSWORD=secret123 psql -h localhost")
        assert "secret123" not in out
        assert "[CREDENTIAL REDACTED:" in out

    def test_mysql_pwd_env_redacted(self):
        from credential_patterns import redact_credentials
        out = redact_credentials("MYSQL_PWD=hiddenpass mysql -u root")
        assert "hiddenpass" not in out
        assert "[CREDENTIAL REDACTED:" in out

    def test_aws_secret_key_redacted(self):
        from credential_patterns import redact_credentials
        # 40-char base64 secret key with context prefix
        secret = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789+/XY"
        assert len(secret) == 40
        out = redact_credentials(f"aws_secret={secret}")
        assert secret not in out
        assert "[CREDENTIAL REDACTED:" in out

    def test_aws_secret_key_with_equals_prefix(self):
        from credential_patterns import redact_credentials
        secret = "AbCdEfGhIjKlMnOpQrStUvWxYz0123456789+/XY"
        assert len(secret) == 40
        out = redact_credentials(f"SecretAccessKey: {secret}")
        assert secret not in out


# ---------------------------------------------------------------------------
# M-16: Bearer pattern idempotency — re-redacting must not nest placeholders
# ---------------------------------------------------------------------------
class TestBearerIdempotency:
    def test_bearer_placeholder_not_re_redacted(self):
        """M-16: redacting text containing a Bearer placeholder must not
        re-match the 'Bearer token' text inside the placeholder."""
        from credential_patterns import redact_credentials
        text = "token=[CREDENTIAL REDACTED: Bearer token]"
        out = redact_credentials(text)
        assert out == text, (
            f"placeholder was re-redacted: {out}"
        )

    def test_bearer_idempotent_on_real_credential(self):
        """M-16: redacting real Bearer text twice must not nest."""
        from credential_patterns import redact_credentials
        text = "Authorization: Bearer abc123def456ghi789jkl012mno345pqr789"
        once = redact_credentials(text)
        twice = redact_credentials(once)
        assert once == twice, (
            f"not idempotent:\n  once:  {once}\n  twice: {twice}"
        )
        assert twice.count("[CREDENTIAL REDACTED") == 1


class TestMysqlPatternCaseInsensitive:
    def test_capitalized_mysql_inline_password_redacted(self):
        """N-3: 'MySQL -pSECRET' (capitalized, as MySQL ships the client name)
        must be redacted too; the pattern was case-sensitive before."""
        from credential_patterns import redact_credentials
        out = redact_credentials("MySQL -pSECRET123 -h localhost")
        assert "SECRET123" not in out
        assert "[CREDENTIAL REDACTED:" in out
