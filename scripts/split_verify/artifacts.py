"""Build each real Token Optimizer artifact from one commit and install it
into a synthetic home the way its host does.

Every installer here is the product's own code (packaging/npm/build.py,
install-cloud.sh) run as a subprocess. The two plain-copy installs (Claude
Code plugin cache, Cowork plugin) mirror what the host does: copy the plugin
source into a versioned cache directory.
"""
from __future__ import annotations

import json
import os
import shutil
import subprocess
import sys
from pathlib import Path

import common as c

MARKETPLACE = 'alexgreensh-token-optimizer'
CLAUDE_EVENTS = ('SessionStart', 'UserPromptSubmit', 'PostToolUse', 'PreCompact')


class ArtifactUnavailable(Exception):
    """The host tool this artifact needs is absent: CANNOT-MEASURE, not FAIL."""


def claude_cache(home, plugin, version):
    return home / '.claude/plugins/cache' / MARKETPLACE / plugin / version


def install_claude_plugin(tree, home, version=None):
    """Claude Code copies the marketplace source ('./') into its cache."""
    target = claude_cache(home, 'token-optimizer', version or c.plugin_version(tree))
    c.copy_tree(tree, target)
    return {'root': target, 'config': target / 'hooks/hooks.json', 'events': CLAUDE_EVENTS,
            'runtime': 'claude', 'host': 'claude', 'mode': 'plugin-cache copy'}


def install_cowork(tree, home):
    source = Path(tree) / 'cowork/token-optimizer'
    target = claude_cache(home, 'token-optimizer-cowork', c.plugin_version(source))
    c.copy_tree(source, target)
    return {'root': target, 'config': target / 'hooks/hooks.json', 'events': CLAUDE_EVENTS,
            'runtime': 'claude', 'host': 'cowork', 'mode': 'committed cowork plugin copy'}


def build_npm_tarball(sha, work, restamp_to=None):
    """The subject commit's own packaging/npm/build.py and `npm pack`, from a
    real checkout so build.py's tracked-file filter sees that commit."""
    npm = shutil.which('npm')
    if not npm:
        raise ArtifactUnavailable('npm is not on PATH')
    checkout = work / 'npm-checkout'
    c.git('worktree', 'add', '--detach', '--force', str(checkout), sha)
    try:
        if restamp_to:
            c.golden.restamp(checkout, restamp_to)
        stage = work / 'npm-stage'
        subprocess.run([sys.executable, str(checkout / 'packaging/npm/build.py'), '--out', str(stage)],
                       cwd=checkout, check=True, capture_output=True)
        env = {**os.environ, 'npm_config_cache': str(work / 'npm-cache')}
        packed = subprocess.run([npm, 'pack', '--json', '--offline', '--ignore-scripts',
                                 '--pack-destination', str(work)], cwd=stage / 'package', env=env,
                                check=True, capture_output=True, text=True)
        tarball = work / json.loads(packed.stdout)[0]['filename']
    finally:
        subprocess.run(['git', 'worktree', 'remove', '--force', str(checkout)], cwd=c.ROOT,
                       capture_output=True)
    extracted = c.case_dir(work).parent / 'npm-extracted'  # outside any git work tree
    c.extract(tarball, extracted)
    return tarball, extracted / 'package'


def install_npm(package, home, env, cwd):
    """install-cloud.sh is the package's only installer. It targets Linux VMs
    and needs `python3`; elsewhere the extracted package is the plugin root."""
    python3 = shutil.which('python3', path=env.get('PATH'))
    if os.name == 'nt' or not python3:
        return {'root': package, 'config': package / 'hooks/hooks.json', 'events': CLAUDE_EVENTS,
                'runtime': 'claude', 'host': 'claude',
                'mode': 'extracted npm package as plugin root (install-cloud.sh is Linux-VM only)'}
    result = c.run([c.bash(), str(package / 'install-cloud.sh')], env, cwd, timeout=300)
    cache = home / '.cache/token-optimizer-cloud'
    roots = sorted(p for p in cache.iterdir() if (p / 'hooks/run.py').is_file()) if cache.is_dir() else []
    log = (cache / 'install.log').read_text(encoding='utf-8', errors='replace') if (cache / 'install.log').is_file() else ''
    if result['exit'] != 0 or len(roots) != 1 or 'exit 0' not in log:
        raise RuntimeError('install-cloud.sh failed: ' + log[-1500:])
    return {'root': roots[0], 'config': home / '.claude/settings.json', 'events': CLAUDE_EVENTS,
            'runtime': 'claude', 'host': 'claude', 'mode': 'install-cloud.sh (cloud_kit)',
            'extra_env': {'TOKEN_OPTIMIZER_CLOUD_KIT': 'force'}, 'install_log_tail': log[-400:]}
