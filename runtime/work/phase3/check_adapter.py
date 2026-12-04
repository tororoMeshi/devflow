"""Fixed structural/traceability check, never model-supplied code."""
import json
import pathlib
import sys

req = json.load(sys.stdin)
if req.get('schema_version') != 2 or req.get('check_id') not in ('requirements_structure', 'design_traceability'):
    sys.exit(2)
code = 1
try:
    p = pathlib.Path('out/requirements.md')
    if not p.is_symlink():
        requirements = p.read_text(encoding='utf-8')
        lines = [s for s in requirements.splitlines() if s.startswith('Acceptance: ')]
        good = requirements.startswith('# Requirements\n') and 'REQ-ALPHA-731' in requirements and len(requirements) > 100 and len(lines) == 1
        if req['check_id'] == 'design_traceability':
            p = pathlib.Path('out/design.md')
            if p.is_symlink():
                good = False
            else:
                design = p.read_text(encoding='utf-8')
                good = good and design.startswith('# Design\n') and 'REQ-ALPHA-731' in design and lines[0] in design.splitlines() and len(design) > 100
        code = 0 if good else 1
except (OSError, UnicodeError, IndexError):
    pass
json.dump(dict(schema_version=2, **{k:req[k] for k in ('flow_run_id','step_id','attempt_id','check_id')}, result={'exit_code':code}),sys.stdout)
sys.stdout.write('\n')
