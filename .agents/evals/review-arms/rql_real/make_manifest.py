#!/usr/bin/env python3
"""Build an R-real pilot manifest from a template and an explicit list of diff keys."""
import argparse
import hashlib
import json
import os
import tempfile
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
    # Inputs in the original manifest are relative to its own directory.
    # Rebase them for the new location, preserving absolute paths when given.
    template_dir = args.template.resolve().parent
    output_dir = args.output.resolve().parent
    if args.output.resolve() == args.template.resolve():
        raise ValueError('output must not overwrite the template')
    paths = manifest.get('input_paths', {})
    source_paths = {name: (template_dir / path).resolve() for name, path in paths.items()}
    indexed = {f"{row['repo']}/{row['id']}": dict(row, key=f"{row['repo']}/{row['id']}")
               for row in manifest.get('eligible_pool', [])}
    indexed.update({row['key']: row for row in manifest['diffs']})
    labels = {}
    snapshot_source = source_paths.get('labels_snapshot', template_dir / 'labels-snapshot.jsonl')
    eligible_source = source_paths.get('eligible_labels', template_dir / 'eligible-labels.jsonl')
    for source, expected_key, wrapped in ((snapshot_source, 'labels_snapshot_sha256', False),
                                          (eligible_source, 'eligible_labels_sha256', True)):
        if not source.is_file():
            continue
        data = source.read_bytes()
        expected = manifest.get('inputs', {}).get(expected_key)
        if expected is not None and pilot_run.digest(data) != expected:
            raise ValueError(f'{source}: frozen {expected_key} differs')
        for line in data.splitlines():
            row = json.loads(line)
            label = row['label'] if wrapped else row
            key = f"{label['repo']}/{label['id']}"
            if key in labels and labels[key] != label:
                raise ValueError(f'{key}: frozen label sources disagree')
            labels[key] = label
    corpus_paths = {'mjolnir': pilot_run.driver.SCRIPTS / 'corpus/corpus.jsonl',
                    'bifrost-dev': pilot_run.driver.SCRIPTS / 'corpus-bifrost/corpus.jsonl'}
    fixes = {}
    for repo, path in corpus_paths.items():
        if path.is_file():
            for line in path.read_text().splitlines():
                item = json.loads(line)
                fixes[f'{repo}/{item["id"]}'] = item['fix_commit']
    if missing := set(keys) - indexed.keys():
        raise ValueError(f'diff keys absent from template and eligible pool: {sorted(missing)}')
    if missing := set(keys) - labels.keys():
        raise ValueError(f'diff labels absent from both frozen sources: {sorted(missing)}')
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
    snapshot = ''.join(json.dumps(labels[key], sort_keys=True) + '\n' for key in sorted(keys))
    output_dir.mkdir(parents=True, exist_ok=True)
    snapshot_path = output_dir / 'labels-snapshot.jsonl'
    if snapshot_path.exists() and snapshot_path.read_text() != snapshot:
        raise ValueError(f'{snapshot_path}: refusing to overwrite a different label snapshot')
    manifest['inputs']['labels_snapshot_sha256'] = pilot_run.digest(snapshot.encode())
    manifest['input_paths'] = {name: os.path.relpath(path, output_dir) for name, path in source_paths.items()
                               if name != 'labels_snapshot'}
    manifest['input_paths']['labels_snapshot'] = snapshot_path.name
    payload = json.dumps(manifest, indent=2) + '\n'
    pilot_run.load_manifest(payload.encode())
    # Validate the same snapshot contract used by the judge before publication.
    import pilot_judge
    with tempfile.TemporaryDirectory(prefix='.manifest-', dir=output_dir) as temp:
        stage = Path(temp)
        (stage / snapshot_path.name).write_text(snapshot)
        pilot_judge.load_snapshot(stage / args.output.name, manifest)
        (stage / args.output.name).write_text(payload)
        if not snapshot_path.exists():
            os.replace(stage / snapshot_path.name, snapshot_path)
        os.replace(stage / args.output.name, args.output)



if __name__ == '__main__':
    main()
