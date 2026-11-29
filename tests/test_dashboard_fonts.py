"""The dashboard's fonts are self-hosted: no request leaves the machine for them."""
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[1]
ASSETS = ROOT / "skills" / "token-optimizer" / "assets"
sys.path.insert(0, str(ROOT / "skills" / "token-optimizer" / "scripts"))

import dashboard_assets  # noqa: E402


def test_font_files_are_woff2_with_their_licenses():
    for name in ("SpaceGrotesk-wght.woff2", "JetBrainsMono-wght.woff2"):
        data = (ASSETS / "fonts" / name).read_bytes()
        assert data[:4] == b"wOF2", name
        assert len(data) < 80_000, name  # subset; keep the inlined page small
    for name in ("OFL-SpaceGrotesk.txt", "OFL-JetBrainsMono.txt"):
        assert "SIL Open Font License" in (ASSETS / "fonts" / name).read_text(encoding="utf-8")


def test_template_inlines_fonts_and_names_no_font_host():
    tpl = (ASSETS / "dashboard.html").read_text(encoding="utf-8")
    assert "fonts.googleapis.com" not in tpl and "fonts.gstatic.com" not in tpl
    assert "/*@fonts*/" in tpl
    out = dashboard_assets.inline(tpl, ASSETS)
    assert "/*@fonts*/" not in out
    assert out.count("src: url(data:font/woff2;base64,") == 2
    assert "font-family: 'Space Grotesk'" in out and "font-family: 'JetBrains Mono'" in out
    assert "font-src data:" in out
    assert dashboard_assets.inline(out, ASSETS) == out


def test_missing_fonts_leave_the_system_stack(tmp_path):
    assert dashboard_assets.inline("a /*@fonts*/ b", tmp_path) == "a  b"
