"""Container launch options shared by the Docker runtime and its tests."""

import json
import subprocess


def call(args, data=None, check=True, timeout=60):
    r = subprocess.run(['docker', *args], input=data, stdout=subprocess.PIPE,
                       stderr=subprocess.PIPE, timeout=timeout)
    if check and r.returncode:
        # Docker diagnostics only; Codex logs are never returned by its wrapper.
        raise RuntimeError(f'docker {args[0]} failed ({r.returncode}): ' + r.stderr.decode(errors='replace')[:2000])
    return r


def inspect(cid):
    return json.loads(call(['inspect', cid]).stdout)[0]


def restricted(args, network='none', user=None):
    result = [*args, '--network', network, '--read-only', '--cap-drop', 'ALL',
              '--security-opt', 'no-new-privileges', '--pids-limit', '128',
              '--memory', '512m', '--tmpfs', '/tmp:rw,nosuid,nodev,size=128m']
    if user:
        result += ['--user', user]
    return result
