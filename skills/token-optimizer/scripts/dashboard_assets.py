"""Inline renderer modules and fonts into the dashboard template.

The dashboard ships as one self-contained page (its CSP allows inline scripts
only), so renderer code kept in its own file under assets/ is inlined where the
template carries a ``/*@include name.js*/`` marker. A missing file leaves the
marker as a comment; the page then falls back to the layout that does not need
the module.

The ``/*@fonts*/`` marker in the template's CSS becomes @font-face rules for
the self-hosted fonts in assets/fonts (embedded as data: URIs, so the page
makes no font request, opened from disk or served by the daemon). They are the
google/fonts variable TTFs, subset to Latin and punctuation and saved as
woff2, JetBrains Mono limited to the 300-500 weights the page uses; licenses
are the OFL files beside them. A missing font file drops its rule and the page
falls back to the system font stack.
"""
import base64
import re

_INCLUDE = re.compile(r"/\*@include ([A-Za-z0-9_.-]+\.js)\*/")
_FONTS_MARKER = "/*@fonts*/"
# (family, file, weight range) for each self-hosted font.
_FONTS = (
    ("Space Grotesk", "SpaceGrotesk-wght.woff2", "300 700"),
    ("JetBrains Mono", "JetBrainsMono-wght.woff2", "300 500"),
)


def font_faces(assets_dir):
    """@font-face rules embedding the fonts under assets_dir/fonts, or ''."""
    rules = []
    for family, name, weights in _FONTS:
        try:
            data = (assets_dir / "fonts" / name).read_bytes()
        except OSError:
            continue
        b64 = base64.b64encode(data).decode("ascii")
        rules.append(
            "@font-face { font-family: '%s'; font-style: normal; font-weight: %s; "
            "font-display: swap; src: url(data:font/woff2;base64,%s) format('woff2'); }"
            % (family, weights, b64))
    return "\n".join(rules)


def inline(template, assets_dir):
    def _sub(m):
        try:
            src = (assets_dir / m.group(1)).read_text(encoding="utf-8")
        except OSError:
            return m.group(0)
        return src.replace("</script", "<\\/script")
    out = _INCLUDE.sub(_sub, template)
    if _FONTS_MARKER in out:
        out = out.replace(_FONTS_MARKER, font_faces(assets_dir), 1)
    return out
