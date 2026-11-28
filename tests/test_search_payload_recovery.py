"""A copied skill tree must render search results without imports from the checkout."""
import os
from pathlib import Path
import shutil
import subprocess
import sys

SCRIPTS = Path(__file__).resolve().parents[1] / 'skills/token-optimizer/scripts'

PROBE = '''import sys
from pathlib import Path
root=Path(sys.argv[1])
sys.path.insert(0,str(root))
import bash_compress
raw=''.join(f'a:{i}:needle hello\\n' for i in range(1,501))
out=bash_compress.compress('grep -rn needle .',raw)
assert 'up to 3 matches per file' in out, out[:200]
assert len(out)<len(raw)//2
import bash_search_results
assert Path(bash_search_results.__file__).parent==root
'''


def test_copied_skill_tree_can_render_search_without_checkout(tmp_path, monkeypatch):
    # The Claude Code plugin ships the complete skill tree, not an explicit
    # Python list: a copy of the canonical scripts dir must stand alone.
    monkeypatch.setenv('HOME', str(tmp_path))
    monkeypatch.setenv('USERPROFILE', str(tmp_path))
    monkeypatch.delenv('XDG_CONFIG_HOME', raising=False)
    root = tmp_path / 'payload'
    shutil.copytree(SCRIPTS, root, ignore=shutil.ignore_patterns('__pycache__'))
    env = {k: v for k, v in os.environ.items() if k != 'PYTHONPATH'}
    env['PYTHONNOUSERSITE'] = '1'
    proc = subprocess.run([sys.executable, '-I', '-c', PROBE, str(root)], cwd=tmp_path,
                          env=env, capture_output=True, text=True, timeout=30)
    assert proc.returncode == 0, proc.stderr
