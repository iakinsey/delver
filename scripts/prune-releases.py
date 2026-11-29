#!/usr/bin/env python3
"""List obsolete binary releases; delete only with --apply.

Requires explicit active and rollback paths. Operates only on immediate
SHA256-named directories; it never follows links or scans project data.
"""
import argparse
import pathlib
import re
import shutil


def candidates(root, active, rollback):
    if root.is_symlink() or not root.is_dir():
        raise ValueError('Release root must be a real directory')
    keep = {active.resolve(strict=True), rollback.resolve(strict=True)}
    for path in keep:
        if path.parent != root.resolve() or not path.is_dir():
            raise ValueError('Active and rollback must be immediate release directories')
    return sorted(path for path in root.iterdir()
                  if re.fullmatch(r'[a-f0-9]{64}', path.name)
                  and path.is_dir() and not path.is_symlink()
                  and path.resolve() not in keep)


def main():
    p = argparse.ArgumentParser(description=__doc__)
    p.add_argument('--root', type=pathlib.Path, required=True)
    p.add_argument('--active', type=pathlib.Path, required=True)
    p.add_argument('--rollback', type=pathlib.Path, required=True)
    p.add_argument('--apply', action='store_true')
    a = p.parse_args()
    for path in candidates(a.root, a.active, a.rollback):
        print(('remove ' if a.apply else 'candidate ') + str(path))
        if a.apply:
            shutil.rmtree(path)


if __name__ == '__main__':
    main()
