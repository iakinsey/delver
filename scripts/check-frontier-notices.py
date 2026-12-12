#!/usr/bin/env python3
"""Check exact linked module versions and supplied upstream license notices.

This verifies notice completeness against the local Go module cache. It does
not assign a license to Delver or download/relicense dependency source.
"""
import json
import argparse
import pathlib
import subprocess
import sys

ROOT = pathlib.Path(__file__).resolve().parent.parent
NOTICE = ROOT / "originfrontier/THIRD_PARTY_NOTICES.txt"


def objects(raw):
    decoder = json.JSONDecoder()
    while raw.strip():
        raw = raw.lstrip()
        value, end = decoder.raw_decode(raw)
        yield value
        raw = raw[end:]


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--module", default=".", help="repository-relative module directory")
    parser.add_argument("--notices", default=str(NOTICE), help="notice file to verify")
    args = parser.parse_args()
    module_root = (ROOT / args.module).resolve()
    linked = subprocess.check_output(
        ["go", "list", "-deps", "-json", "."], cwd=module_root, text=True
    )
    notice = pathlib.Path(args.notices).read_text()
    modules = {}
    for package in objects(linked):
        module = package.get("Module")
        if module and not module["Path"].startswith("github.com/iakinsey/delver"):
            modules[module["Path"]] = module
    errors = []
    for name, module in sorted(modules.items()):
        version = module.get("Version", "")
        if not version or f"{name} {version}" not in notice:
            errors.append(f"missing exact dependency version: {name} {version}")
        directory = pathlib.Path(module["Dir"])
        files = [p for p in directory.iterdir()
                 if p.is_file() and p.name.upper().split(".")[0]
                 in {"LICENSE", "LICENCE", "COPYING", "NOTICE"}]
        if not files:
            errors.append(f"no root upstream license/notice found: {name} {version}")
        for path in files:
            text = path.read_text(errors="strict").strip()
            if text and text not in notice:
                errors.append(f"missing upstream notice: {name} {version}/{path.name}")
    print(json.dumps({"linked_modules": len(modules), "errors": errors}, indent=2))
    return bool(errors)


if __name__ == "__main__":
    sys.exit(main())
