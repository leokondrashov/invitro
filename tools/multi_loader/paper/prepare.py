#!/usr/bin/env python3
"""Prepare the SnapShare trace and single-worker studies for Multi-Loader."""

import argparse
from collections import defaultdict
import json
from pathlib import Path
import re
import shlex
import subprocess
import tarfile
from urllib.request import urlopen


REGISTRY = 'docker-registry.registry.svc.cluster.local:5000'
HOOKS = 'tools/multi_loader/paper/hooks.sh'
MODES = {
    'chunks': (128, 'full', False),
    'pages': (4, 'full', False),
    'sabre': (4, 'full', True),
    'snapshare': (4, 'partial', True),
    'snapshare-minus': (4, 'no-image-sharing', True),
    'full-dedup': (4, 'full-dedup', False),
}


def read_json(path):
    return json.loads(Path(path).read_text())


def registry_json(path):
    with urlopen(f'http://{REGISTRY}/v2/{path}', timeout=10) as response:
        return json.load(response)


def workloads(revisions):
    images = {
        f'{REGISTRY}/{repo}:{tag}'
        for repo in registry_json('_catalog?n=1000')['repositories']
        if repo.startswith('vswarm-local/')
        for tag in registry_json(f'{repo}/tags/list')['tags']
        if not tag.endswith('-stargz')  # same runtime artifact in the relay's image format
    }
    profiles = defaultdict(list)
    with tarfile.open('workloads/container/vSwarm_deploy_metadata.tar.gz') as archive:
        info = json.load(archive.extractfile('yamls/deploy_info.json'))
        for key, entry in info.items():
            path = entry['YamlLocation'].removeprefix('workloads/container/')
            if '/runtime-variants/' in path:
                template = archive.extractfile(path).read().decode()
                image = re.search(r'^\s*\S?\s*image:\s*(\S+)', template, re.MULTILINE)[1]
                profiles[image].append(key)
    raw = {}
    for revision in sorted(revisions):
        raw.setdefault(revision.rsplit('-', 1)[0], revision)
    if not images or images - profiles.keys():
        raise ValueError(f'Unmapped registry images: {sorted(images - profiles.keys())}')
    for image in sorted(images):
        # Keep the legacy input size where a matching trace fixture exists.
        key = min(profiles[image], key=lambda k: (k not in raw, not k.endswith(('-45000-45450', '-5')), k))
        yield key, image, raw.get(key, '-')


def trace_revisions(output, base_config):
    path = output / 'trace-revisions.txt'
    if not path.exists():
        result = subprocess.run(
            ['go', 'run', './cmd/loader.go', f'--config={base_config}', '--dryRun=true'],
            stdout=subprocess.PIPE, stderr=subprocess.STDOUT, text=True,
        )
        (output / 'trace-profiles-dry-run.log').write_text(result.stdout)
        result.check_returncode()
        names = sorted(re.findall(r'^\t([a-z0-9-]+)-[0-9]+$', result.stdout, re.MULTILINE))
        if len(set(names)) != 700:
            raise ValueError('Loader dry run did not report 700 distinct trace functions')
        path.write_text(''.join(f'{name}\n' for name in names))
    revisions = path.read_text().splitlines()
    if len(revisions) != 700 or len(set(revisions)) != 700:
        raise ValueError('Expected exactly 700 trace snapshot revisions')
    return revisions


def prepare(output):
    def hook(action, *args):
        return shlex.join(['bash', HOOKS, str(output), action, *(str(arg) for arg in args)])

    def write(name, template, studies):
        config = {**template, 'Studies': studies, 'PreScript': '', 'PostScript': ''}
        (output / f'{name}.json').write_text(json.dumps(config, indent=2) + '\n')

    output.mkdir(parents=True, exist_ok=True)
    big = read_json('config_big_eval_same_cost.json')
    template = big['Studies'][0]
    revisions = trace_revisions(output, big['BaseConfigPath'])
    if not (output / 'baseline.json').exists():
        write('baseline', big, [{**template, 'OutputDir': str(output), 'Verbosity': 'info',
                                'PreStudyScript': hook('activator', 'trace-container')}])
    cases = list(workloads(revisions))
    (output / 'micro-workloads.tsv').write_text(''.join('\t'.join(case) + '\n' for case in cases))
    (output / 'micro-revisions.txt').write_text(''.join(f'cold-{key}-0\n' for key, _, _ in cases))
    (output / 'registry-images.txt').write_text(''.join(f'{image}\n' for _, image, _ in cases))

    for mode, (chunk, _, _) in MODES.items():
        sizes = (4,) if mode in ('chunks', 'pages') else (4, 0, 1, 2, 8)
        studies = []
        for gib in sizes:
            label = f'trace-{mode}-{gib}gib'
            studies.append({
                'Name': label, 'Config': template['Config'], 'Verbosity': 'info',
                'OutputDir': str(output / label),
                'PreScript': hook('start', 'trace', mode, 10, gib * 1024 * 1024 // chunk),
                'PostScript': hook('collect', 'trace') + ' "$OUT_DIR"',
            })
        studies[-1]['PostStudyScript'] = hook('retire', 'trace', mode)
        write(f'trace-{mode}', big, studies)

    network = read_json('config_eval_real_multi_network_bw.json')
    chunks = read_json('config_eval_real_multi_chunks.json')
    micro_template = network['Studies'][0]['Config']

    def micro_studies(label, profiles, **overrides):
        return [{
            'Name': f'{label}-{key}', 'OutputDir': str(output / label), 'Verbosity': 'info',
            'Config': {**micro_template, 'RpsFunction': key, 'ReuseDeployedFunctions': True,
                       'GRPCFunctionTimeoutSeconds': 45, **overrides},
        } for key in profiles]

    missing = [key for key, _, revision in cases if revision == '-']
    if missing:
        write('micro-capture', network, micro_studies('micro-capture', missing, RpsTarget=0.2,
              RpsCooldownSeconds=5, ExperimentDuration=2))
    profiles = [key for key, _, _ in cases]
    pilot = next(key for key, _, revision in cases if revision != '-')
    (output / 'micro-pilot-revisions.txt').write_text(f'cold-{pilot}-0\n')
    write('micro-pilot', network, micro_studies('micro-pilot', [pilot], RpsCooldownSeconds=1))
    write('micro-container', network, micro_studies('micro-container', profiles))
    write('micro-snapshare-local', chunks,
          micro_studies('micro-snapshare-local', profiles, RpsCooldownSeconds=1))
    for mode in MODES:
        for rate in (10, 5, 2, 1):
            label = f'micro-{mode}-{rate}gbps'
            studies = micro_studies(label, profiles, RpsCooldownSeconds=1)
            write(label, network, studies)
    for chunk in (8, 16, 32, 64, 256):
        label = f'micro-chunks{chunk}-10gbps'
        write(label, chunks, micro_studies(label, profiles, RpsCooldownSeconds=1))


if __name__ == '__main__':
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('output', type=Path)
    prepare(parser.parse_args().output.resolve())
