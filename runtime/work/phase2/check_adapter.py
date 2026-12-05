import json
import pathlib
import sys

request = json.load(sys.stdin)
if request.get('schema_version') != 2 or request.get('check_id') != 'markdown_structure':
    sys.exit(2)
code = 1
try:
    p = pathlib.Path('out/codex-result.md')
    if not p.is_symlink():
        text = p.read_text(encoding='utf-8')
        if text.startswith('# Contract Codex Test\n') and '\n## Result\n' in text and len(text) > 80:
            code = 0
except (OSError, UnicodeError):
    pass
json.dump(dict(schema_version=2, **{k: request[k] for k in
    ('flow_run_id', 'step_id', 'attempt_id', 'check_id')}, result={'exit_code': code}), sys.stdout)
sys.stdout.write('\n')
