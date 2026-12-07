#!/usr/bin/env python3
"""Build an R-real pilot manifest from a template and an explicit list of diff keys."""
import argparse
import hashlib
import json
from pathlib import Path
import sys

sys.path.insert(0, str(Path(__file__).resolve().parent.parent))
import pilot_run


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('--template', type=Path, required=True)
    parser.add_argument('--diff-list', type=Path, required=True, help='JSON array of diff keys')
    parser.add_argument('--binary', type=Path, required=True)
    parser.add_argument('--version', required=True)
    parser.add_argument('--catalog', type=Path, required=True)
    parser.add_argument('--output', type=Path, required=True)
    args = parser.parse_args()
    manifest = json.loads(args.template.read_text())
    keys = json.loads(args.diff_list.read_text())
    if not isinstance(keys, list) or not keys or len(set(keys)) != len(keys):
        raise ValueError('diff list must be a nonempty array of distinct keys')
    indexed = {row['key']: row for row in manifest['diffs']}
    corpus_paths = {'mjolnir': pilot_run.driver.SCRIPTS / 'corpus/corpus.jsonl',
                    'bifrost-dev': pilot_run.driver.SCRIPTS / 'corpus-bifrost/corpus.jsonl'}
    fixes = {}
    for repo, path in corpus_paths.items():
        if path.is_file():
            for line in path.read_text().splitlines():
                item = json.loads(line)
                fixes[f'{repo}/{item["id"]}'] = item['fix_commit']
    if set(keys) - indexed.keys():
        raise ValueError('diff list contains a key absent from the template')
    manifest['diffs'] = []
    manifest['jobs'] = []
    for key in keys:
        row = dict(indexed[key], replicates={'G-real': 1, 'R-real': 1})
        row['fix'] = row.get('fix') or fixes.get(key)
        if not row.get('fix'):
            raise ValueError(f'{key} needs its fix commit in the template')
        manifest['diffs'].append(row)
        for arm in ('N', 'G-real', 'R-real'):
            for kind, slot in ([('reviewer', 1), ('reviewer', 2)] + ([('writer', None)] if arm != 'N' else [])):
                suffix = 'writer' if slot is None else f'reviewer-{slot}'
                manifest['jobs'].append(dict(job=f'{key}/{arm}/r1/{suffix}', diff=key,
                                             arm=arm, replicate=1, kind=kind, slot=slot))
    manifest['inputs'].update(
        bifrost_version=args.version,
        bifrost_binary_sha256=hashlib.sha256(args.binary.read_bytes()).hexdigest(),
        bifrost_catalog_sha256=pilot_run.bifrost_catalog_hash(args.catalog),
        bifrost_addendum_sha256=pilot_run.digest((pilot_run.PILOT / 'writer-bifrost.md').read_bytes()),
        greal_addendum_sha256=pilot_run.digest((pilot_run.PILOT / 'writer-greal.md').read_bytes()),
    )
    payload = json.dumps(manifest, indent=2) + '\n'
    pilot_run.load_manifest(payload.encode())
    args.output.write_text(payload)


if __name__ == '__main__':
    main()
