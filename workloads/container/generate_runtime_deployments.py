#!/usr/bin/env python3
"""Extend Loader's vSwarm archive and optionally diversify an existing mapper."""

import argparse
from collections import Counter, defaultdict
from copy import deepcopy
from io import BytesIO
import gzip
import json
from pathlib import Path
import tarfile

import yaml


CONTAINER = Path(__file__).resolve().parent
ARCHIVE = CONTAINER / 'vSwarm_deploy_metadata.tar.gz'
DEPLOY_INFO = 'yamls/deploy_info.json'
RUNTIME_DIR = 'yamls/runtime-variants/'
REGISTRY = 'docker-registry.registry.svc.cluster.local:5000'
DEFAULT_TAGS = {
    'python': 'python3.15',
    'nodejs': 'nodejs26',
    'go': 'go1.27',
    'java': 'java21',
    'dotnet': 'dotnet10',
}
SHORT_NAMES = {
    'fibonacci': 'fib',
    'image-rotate': 'rotate',
    'python': 'py',
    'nodejs': 'js',
    'productcatalogservice': 'catalog',
    'recommendationservice': 'recommend',
}
SHOP_DEPENDENCIES = {
    'productcatalogservice': ('catalog', 'go1.27'),
    'shippingservice': ('shipping', 'go1.27'),
    'cartservice': ('cart', 'dotnet10'),
    'currencyservice': ('currency', 'nodejs22'),
    'emailservice': ('email', 'python3.12'),
    'paymentservice': ('payment', 'nodejs22'),
}


def json_bytes(data):
    return (json.dumps(data, indent=4) + '\n').encode()


def short_tag(tag):
    return tag.replace('python', 'py').replace('nodejs', 'js').replace('.', '')


def variant_name(workload, tag, profile):
    if workload.startswith('onlineshop-'):
        service = workload.removeprefix('onlineshop-')
        short = SHORT_NAMES.get(service, service.removesuffix('service'))
        return f'shop-{short}-{short_tag(tag)}'
    family, language = workload.rsplit('-', 1)
    short = SHORT_NAMES.get(family, family)
    # The tag already includes the language.
    suffix = profile.removeprefix(f'{family}-{language}')
    return f'{short}-{short_tag(tag)}{suffix}'


def repo_path(path):
    return 'workloads/container/' + path


def pod_container(service):
    containers = service['spec']['template']['spec']['containers']
    if len(containers) != 1:
        raise ValueError('Loader runtime templates must have one workload container')
    return containers[0]


def render_variant(template, image):
    # The archived shipping template has a YAML mapping where the selector
    # expects the singlenode string. Knative supplies PORT from containerPort.
    service = yaml.safe_load(template.replace('- singlenode:\n', '- singlenode\n'))
    container = pod_container(service)
    container['image'] = image
    if 'env' in container:
        container['env'] = [env for env in container['env'] if env['name'] != 'PORT']
    return yaml.safe_dump(service, sort_keys=False)


def runtime_image(row, registry):
    return f"{registry}/{row['source'].split('/', 1)[1]}"


def default_image(workload, rows, registry):
    language = next(iter(rows.values()))['language']
    tag = 'python3.14' if workload == 'onlineshop-recommendationservice' else DEFAULT_TAGS[language]
    return runtime_image(rows[tag] if tag in rows else rows[sorted(rows)[-1]], registry)


def shop_dependencies(read_member, baseline, images, registry, checkout):
    """Deploy shared gRPC dependencies as ordinary Kubernetes services."""
    docs = {}
    for service, (alias, tag) in SHOP_DEPENDENCIES.items():
        if service != 'productcatalogservice' and not checkout:
            continue
        workload = 'onlineshop-' + service
        row = images.get(workload, {}).get(tag)
        if row is None:
            raise ValueError(f'Composed online shop workloads require the {workload}:{tag} manifest entry')
        entry = baseline[service]
        container = deepcopy(pod_container(yaml.safe_load(read_member(entry['YamlLocation']))))
        port = entry['InvocationParams']['EndpointPort']
        name = 'runtime-shop-' + alias
        metadata = {'name': name, 'namespace': 'default'}
        labels = {'app': name}
        container.update(
            image=runtime_image(row, registry), imagePullPolicy='IfNotPresent',
            ports=[{'name': 'grpc', 'containerPort': port}],
            env=[{'name': 'PORT', 'value': str(port)},
                 *(env for env in container.get('env', []) if env['name'] != 'PORT')],
            resources={'requests': {'cpu': '50m', 'memory': '64Mi'}},
            readinessProbe={'tcpSocket': {'port': 'grpc'}, 'periodSeconds': 2},
        )
        docs[service] = [
            {'apiVersion': 'apps/v1', 'kind': 'Deployment', 'metadata': metadata, 'spec': {
                'selector': {'matchLabels': labels},
                'template': {'metadata': {'labels': labels}, 'spec': {'containers': [container]}},
            }},
            {'apiVersion': 'v1', 'kind': 'Service', 'metadata': metadata, 'spec': {
                'selector': labels, 'ports': [{'name': 'grpc', 'port': 80, 'targetPort': 'grpc'}],
            }},
        ]
    return docs


def composed_shop_templates(read_member, baseline):
    template = read_member(baseline['emailservice']['YamlLocation'])
    parsed = yaml.safe_load(template)
    deployments = {}
    for service, port, dependencies in (
        ('recommendationservice', 8080, {'PRODUCT_CATALOG': 'catalog'}),
        ('checkoutservice', 5050, {
            'SHIPPING': 'shipping', 'PRODUCT_CATALOG': 'catalog', 'CART': 'cart',
            'CURRENCY': 'currency', 'EMAIL': 'email', 'PAYMENT': 'payment',
        }),
    ):
        document = deepcopy(parsed)
        container = pod_container(document)
        container['ports'][0]['containerPort'] = port
        container['env'].extend(
            {'name': f'{key}_SERVICE_ADDR', 'value': f'runtime-shop-{alias}.default.svc.cluster.local:80'}
            for key, alias in dependencies.items()
        )
        entry = {'PredeploymentPath': [repo_path(RUNTIME_DIR + 'shop-catalog.yaml')],
                 'InvocationParams': {'FunctionName': service, 'Generator': 'unique', 'Value': '12345',
                                      'Method': '', 'LowerBound': 1, 'UpperBound': 10, 'EndpointPort': port}}
        if service == 'checkoutservice':
            entry['PredeploymentPath'] = [
                *baseline['cartservice']['PredeploymentPath'], *entry['PredeploymentPath'],
                repo_path(RUNTIME_DIR + 'shop-checkout-dependencies.yaml'),
            ]
        deployments[service] = (entry, yaml.safe_dump(document, sort_keys=False))
    return deployments


def generate(archive, images, registry):
    def read_member(path):
        return archive.extractfile(path.removeprefix('workloads/container/')).read().decode()

    baseline = {
        key: entry for key, entry in json.loads(read_member(DEPLOY_INFO)).items()
        if not entry['YamlLocation'].startswith(repo_path(RUNTIME_DIR))
    }
    deploy_info = dict(baseline)
    profiles = defaultdict(list)
    for key, entry in baseline.items():
        function = entry.get('InvocationParams', {}).get('FunctionName')
        work = 'onlineshop-' + function if function and '/online-shop/' in entry['YamlLocation'] else function
        if work in images:
            profiles[work].append((key, entry, read_member(entry['YamlLocation'])))

    generated = {}
    checkout = 'onlineshop-checkoutservice' in images
    if 'onlineshop-recommendationservice' in images or checkout:
        dependencies = shop_dependencies(read_member, baseline, images, registry, checkout)
        catalog = dependencies.pop('productcatalogservice')
        generated[RUNTIME_DIR + 'shop-catalog.yaml'] = yaml.safe_dump_all(catalog, sort_keys=False).encode()
        if checkout:
            generated[RUNTIME_DIR + 'shop-checkout-dependencies.yaml'] = yaml.safe_dump_all(
                [doc for pair in dependencies.values() for doc in pair], sort_keys=False).encode()
        for service, (entry, template) in composed_shop_templates(read_member, baseline).items():
            profiles['onlineshop-' + service].append((service, entry, template))

    by_profile = {}
    variant_to_profile = {}
    for work, rows in sorted(images.items()):
        if not profiles[work]:
            raise ValueError(f'No Loader deployment profiles for {work}')
        for profile, entry, template in profiles[work]:
            if profile in baseline:
                member = entry['YamlLocation'].removeprefix('workloads/container/')
                generated[member] = render_variant(template, default_image(work, rows, registry)).encode()
            for tag, row in sorted(rows.items()):
                name = variant_name(work, tag, profile)
                member = RUNTIME_DIR + f'kn-{name}.yaml'
                if name in deploy_info:
                    raise ValueError(f'Duplicate deployment key: {name}')
                deploy_info[name] = dict(entry, YamlLocation=repo_path(member))
                generated[member] = render_variant(template, runtime_image(row, registry)).encode()
                by_profile.setdefault(profile, (work, []))[1].append(name)
                variant_to_profile[name] = profile

    generated[DEPLOY_INFO] = json_bytes(dict(sorted(deploy_info.items())))
    return generated, by_profile, variant_to_profile


def archive_with_variants(source, generated):
    # Keep the original member data and metadata. Regeneration replaces our
    # previous entries only, and the generated members have stable metadata.
    stream = BytesIO()
    with gzip.GzipFile(fileobj=stream, mode='wb', mtime=0) as compressed:
        with tarfile.open(fileobj=compressed, mode='w') as target:
            for member in source.getmembers():
                if member.name in generated or member.name.rstrip('/') == RUNTIME_DIR.rstrip('/') or member.name.startswith(RUNTIME_DIR):
                    continue
                target.addfile(member, source.extractfile(member) if member.isfile() else None)
            for path, data in sorted(generated.items()):
                member = tarfile.TarInfo(path)
                member.size = len(data)
                target.addfile(member, BytesIO(data))
    return stream.getvalue()


def remap(path, by_profile, variant_to_profile):
    mapping = json.loads(path.read_text())
    counts = Counter()
    for function_id in sorted(mapping):
        entry = mapping[function_id]
        key = entry['proxy-function']
        profile = variant_to_profile.get(key, key)
        if profile in by_profile:
            work, variants = by_profile[profile]
            entry['proxy-function'] = variants[counts[work] % len(variants)]
            counts[work] += 1
    return json_bytes(mapping)


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument('manifests', type=Path, nargs='+', help='vSwarm runtime build manifest.json files')
    parser.add_argument('--archive', type=Path, default=ARCHIVE)
    parser.add_argument('--registry', default=REGISTRY, help='destination registry host and optional port')
    parser.add_argument('--mapper', type=Path, help='existing mapper_output.json to update in place')
    args = parser.parse_args()
    images = defaultdict(dict)
    for path in args.manifests:
        for row in json.loads(path.read_text()):
            if row['status'] != 'ok' or not row['verification']['toc_verified']:
                parser.error(f'{row["name"]} {row["runtime"]} has no verified eStargz image')
            name, tag = row['source'].rsplit('/', 1)[-1].split(':')
            images[name][tag] = row
    with tarfile.open(args.archive, 'r:gz') as archive:
        generated, by_profile, variant_to_profile = generate(archive, images, args.registry)
        result = archive_with_variants(archive, generated)
    mapper = remap(args.mapper, by_profile, variant_to_profile) if args.mapper else None
    temporary = args.archive.with_suffix('.tmp')
    temporary.write_bytes(result)
    temporary.replace(args.archive)
    if args.mapper:
        args.mapper.write_bytes(mapper)
    print(f'Generated {len(variant_to_profile)} Loader profiles for {sum(map(len, images.values()))} runtime images')


if __name__ == '__main__':
    main()
