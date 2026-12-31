#!/usr/bin/env python3
import json
import sys
from pathlib import Path

root = Path(__file__).resolve().parent.parent
req = json.loads((root / 'testdata/requirements.json').read_text())
manifest = json.loads((root / 'testdata/replay/manifest.json').read_text())
baseline = json.loads((root / 'testdata/replay/redshift_baseline.json').read_text())
req_ids = {r['id'] for r in req['requirements']}
scenario_ids = {s['id'] for s in manifest['scenarios']}
lines = ['# Pactum traceability matrix', '']
lines.append(f"- Requirements: {len(req['requirements'])}")
lines.append(f"- Replay scenarios: {len(manifest['scenarios'])} ({sum(1 for s in manifest['scenarios'] if s['priority']=='P0')} P0)")
counts = {}
for e in baseline['entries']:
    counts[e['status']] = counts.get(e['status'], 0) + 1
lines.append(f"- Redshift baseline: {len(baseline['entries'])} entries {counts}")
lines.append('')
lines.append('| Requirement | Title | Mapped tests | Replay refs |')
lines.append('|---|---|---|---|')
for r in req['requirements']:
    refs = [s['id'] for s in manifest['scenarios'] if r['id'] in s.get('refs', [])]
    lines.append(f"| {r['id']} | {r['title']} | {', '.join(r['tests'])} | {', '.join(refs) or '-'} |")
lines.append('')
lines.append('## Replay scenarios')
lines.append('')
for s in manifest['scenarios']:
    lines.append(f"- {s['id']} ({s['priority']}) refs={', '.join(s['refs'])}")
lines.append('')
lines.append('## Redshift-x baseline status')
lines.append('')
for status in sorted(counts):
    lines.append(f"- {status}: {counts[status]}")
errors = []
if counts.get('pending', 0):
    errors.append(f"baseline has {counts['pending']} pending entries")
for s in manifest['scenarios']:
    for ref in s['refs']:
        if ref not in req_ids:
            errors.append(f"scenario {s['id']} unknown req {ref}")
for e in baseline['entries']:
    if e['status'] == 'mapped':
        for sid in e.get('pactum_scenarios', []):
            if sid not in scenario_ids:
                errors.append(f"baseline {e['id']} unknown scenario {sid}")
(root / 'traceability-matrix.md').write_text('\n'.join(lines) + '\n')
print('\n'.join(lines[:7]))
if errors:
    print('\n'.join('ERROR: ' + e for e in errors), file=sys.stderr)
    sys.exit(1)
