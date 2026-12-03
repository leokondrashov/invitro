"""Prepare 4 KiB cache-reuse controls from retained vHive benchmark snapshots."""
import argparse
from collections import Counter
import csv
from hashlib import md5
import json
from pathlib import Path
import shutil

PAGE = 4096
DIGEST = 16
AES_LANGUAGES = ("go", "python")
TEMPLATE = "cold-page-probe-0"
REGIONS = ("base-shared", "pair-shared", "private")
MARKER = b"vHive lazy restore probe"


def digest(data):
    return md5(data).digest()


def aes_function(language):
    return f"aes-{language}-45000-45450"


def aes_revision(language):
    return f"cold-{aes_function(language)}-0"


def recipe(root, revision):
    data = (root / revision / "recipe_file").read_bytes()
    if not data or len(data) % DIGEST:
        raise ValueError(f"invalid recipe for {revision}")
    return [data[i:i + DIGEST] for i in range(0, len(data), DIGEST)]


def chunk(root, key):
    name = key.hex()
    return root / "_chunks" / name[:2] / name


def write_chunk(root, key, data):
    path = chunk(root, key)
    if not path.exists():
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_bytes(data)
    return path


def write_snapshot(source, revision, target, name, keys):
    out = target / name
    out.mkdir(parents=True, exist_ok=True)
    for filename in ("snap_file", "info_file"):
        shutil.copyfile(source / revision / filename, out / filename)
    (out / "recipe_file").write_bytes(b"".join(keys))


def stage(aes_source, probe_source, output, language="go"):
    revision = aes_revision(language)
    split = {}
    aes_keys = []
    for key in recipe(aes_source, revision):
        if key not in split:
            data = chunk(aes_source, key).read_bytes()
            if len(data) != 512 * 1024 or digest(data) != key:
                raise ValueError("expected unsalted 512 KiB AES chunks")
            pages = [data[i:i + PAGE] for i in range(0, len(data), PAGE)]
            split[key] = [digest(page) for page in pages]
            for page_key, page in zip(split[key], pages):
                write_chunk(output, page_key, page)
        aes_keys.extend(split[key])
    write_snapshot(aes_source, revision, output, revision, aes_keys)

    probe_keys = recipe(probe_source, TEMPLATE)
    aliases = json.loads((probe_source / "_chunks" / "chunk_aliases.json").read_text())
    for key in set(probe_keys):
        canonical = key.hex()
        while canonical in aliases:
            canonical = aliases[canonical]
        data = chunk(probe_source, bytes.fromhex(canonical)).read_bytes()
        if len(data) != PAGE or digest(digest(data) + TEMPLATE.encode()) != key:
            raise ValueError(f"invalid 4 KiB probe chunk {key.hex()}")
        write_chunk(output, key, data)
    write_snapshot(probe_source, TEMPLATE, output, TEMPLATE, probe_keys)


def stage_4k(source, output, language):
    """Unsalt an AES recipe while reusing its 4 KiB chunks in the store."""
    revision = aes_revision(language)
    aliases = json.loads((source / "_chunks" / "chunk_aliases.json").read_text())
    salt = revision.encode()
    original = recipe(source, revision)
    canonical = {}
    for key in set(original):
        alias = aliases.get(key.hex())
        if alias is None:
            if not chunk(source, key).is_file():
                raise ValueError(f"missing chunk or alias {key.hex()} for {revision}")
            canonical[key] = key
        else:
            content = bytes.fromhex(alias)
            if len(content) != DIGEST or digest(content + salt) != key:
                raise ValueError(f"invalid chunk alias {key.hex()} for {revision}")
            canonical[key] = content
    write_snapshot(source, revision, output, revision, (canonical[key] for key in original))


def working_set(staged, trace, output, language):
    """Map recorded backing-file page indices to the unsalted 4 KiB recipe."""
    keys = recipe(staged, aes_revision(language))
    pages = {}
    with trace.open(newline="", encoding="ascii") as source:
        rows = csv.reader(source)
        if next(rows, None) != ["pfn"]:
            raise ValueError(f"{trace}: expected pfn header")
        for row in rows:
            if len(row) != 1 or not row[0].isdecimal():
                raise ValueError(f"{trace}:{rows.line_num}: expected a page index")
            index = int(row[0])
            if index == (1 << 64) - 1:
                continue  # The UFFD tracer uses UINT64_MAX for a fault without a backing offset.
            if index >= len(keys):
                raise ValueError(f"{trace}:{rows.line_num}: page {index} is outside the recipe")
            pages[index] = keys[index].hex()
    if not pages:
        raise ValueError(f"{trace}: no faults with backing-file page indices")
    with output.open("w", newline="", encoding="ascii") as target:
        writer = csv.writer(target, delimiter="\t", lineterminator="\n")
        writer.writerow(("pfn", "content_md5"))
        writer.writerows(pages.items())


def controls(probe_source, staged, calibrations, output, language="go", eligible_output=None):
    revision = aes_revision(language)
    aes = recipe(staged, revision)
    probe = recipe(probe_source, TEMPLATE)
    base = set(recipe(probe_source, "base"))
    traces = [
        list(dict.fromkeys(bytes.fromhex(line) for line in path.read_text().splitlines()))
        for path in calibrations
    ]
    ranks = [{key: i for i, key in enumerate(trace)} for trace in traces]
    warm = set.intersection(*(set(trace) for trace in traces))
    marker = (MARKER * (PAGE // len(MARKER) + 1))[:PAGE]
    original = digest(digest(marker) + TEMPLATE.encode())
    if probe.count(original) != 1:
        raise ValueError("probe marker must occupy exactly one recipe slot")
    slot = probe.index(original)

    # Use only pages also found in the benchmark base snapshot. Aliasing masks
    # their differing cache visibility without changing the AES guest's bytes.
    # Prefer pages demanded early on every calibration restore.
    counts = Counter(aes)
    candidates = sorted(
        (key for key in warm & counts.keys()
         if counts[key] == 1 and (key in base or digest(key + b"base") in base)
         and key not in probe and key != digest(bytes(PAGE))),
        key=lambda key: (max(rank[key] for rank in ranks), key),
    )
    if len(candidates) < 2:
        raise ValueError(f"{revision} cached fewer than two nonzero base pages with unique AES slots")
    shared, pair_content = candidates[:2]
    pair_key = digest(f"cache-reuse-pair:{revision}:".encode() + pair_content)
    private_key = digest(f"cache-reuse-private:{revision}:".encode() + pair_content)
    if {pair_key, private_key} & (set(aes) | set(probe) | base):
        raise ValueError("synthetic cache keys collide with an existing key")

    pages = {}
    for key in (shared, pair_content):
        path = chunk(staged, key)
        if not path.exists():
            path = chunk(probe_source, key)
        pages[key] = path.read_bytes()
        if len(pages[key]) != PAGE or digest(pages[key]) != key:
            raise ValueError(f"invalid AES page {key.hex()} for {revision}")

    write_snapshot(staged, revision, output, revision, [pair_key if key == pair_content else key for key in aes])
    for alias in (pair_key, private_key):
        write_chunk(output, alias, pages[pair_content])

    plan = {}
    for region, key, content in zip(REGIONS, (shared, pair_key, private_key),
                                    (shared, pair_content, pair_content)):
        variant = f"{TEMPLATE}-{language}-{region}"
        variant_recipe = probe.copy()
        variant_recipe[slot] = key
        write_snapshot(probe_source, TEMPLATE, output, variant, variant_recipe)
        plan[region] = {
            "revision": variant,
            "chunk_key": key.hex(),
            "content_md5": content.hex(),
            "first_byte": pages[content][0],
            "probe_page_index": slot,
            "aes_page_indices_with_same_bytes": [i for i, item in enumerate(aes) if item == content],
            "expected_hit_after_aes": region != "private",
        }
    (output / "plan.json").write_text(json.dumps(plan, indent=2) + "\n")
    if eligible_output is not None:
        eligible_output.write_text("".join(f"{key.hex()}\n" for key in candidates))


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    commands = parser.add_subparsers(dest="command", required=True)
    prepare = commands.add_parser("stage")
    prepare.add_argument("aes_source", type=Path)
    prepare.add_argument("probe_source", type=Path)
    prepare.add_argument("output", type=Path)
    prepare_4k = commands.add_parser("stage-4k", help="Stage an AES recipe from a shared 4 KiB store")
    prepare_4k.add_argument("source", type=Path)
    prepare_4k.add_argument("output", type=Path)
    record = commands.add_parser("working-set", help="Map a recorded PFN trace to an unsalted 4 KiB recipe")
    record.add_argument("staged", type=Path)
    record.add_argument("trace", type=Path)
    record.add_argument("output", type=Path)
    select = commands.add_parser("controls")
    select.add_argument("probe_source", type=Path)
    select.add_argument("staged", type=Path)
    select.add_argument("output", type=Path)
    select.add_argument("calibrations", type=Path, nargs="+")
    for command in (prepare, prepare_4k, record, select):
        command.add_argument("--aes", choices=AES_LANGUAGES, default="go", help="AES implementation (default: go)")
    args = parser.parse_args()
    if args.command == "stage":
        stage(args.aes_source, args.probe_source, args.output, args.aes)
    elif args.command == "stage-4k":
        stage_4k(args.source, args.output, args.aes)
    elif args.command == "working-set":
        working_set(args.staged, args.trace, args.output, args.aes)
    else:
        controls(args.probe_source, args.staged, args.calibrations, args.output, args.aes)


if __name__ == "__main__":
    main()
