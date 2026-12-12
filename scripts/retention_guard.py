"""JSONL retention checks for validation observers.

Check existing files before and after a timed run. During the run, inspect new
records and reset the cursor when the application's append/atomic-rewrite file
protocol changes generations. No page data is included in returned evidence.
"""

import json
import os
from pathlib import Path
import stat
import time


class RetentionViolation(RuntimeError):
    pass


class RetainedOutputGuard:
    def __init__(self, root):
        self.root = Path(root)
        self.positions = {}

    def _files(self):
        return sorted(self.root.rglob("*.jsonl"))

    @staticmethod
    def _validate(line):
        record = json.loads(line)
        if not isinstance(record, dict):
            raise RetentionViolation("unexpected result envelope")
        payload = record.get("message", record)
        if not isinstance(payload, dict):
            raise RetentionViolation("unexpected result envelope")
        features = payload.get("features", {})
        if not isinstance(features, dict):
            raise RetentionViolation("unexpected features representation")
        if any(name in features for name in ("text", "ngram", "ngrams")):
            raise RetentionViolation("retained text or n-gram output")

    def _check(self, full):
        started, cpu = time.monotonic(), time.process_time()
        files = self._files()
        evidence = dict(files=len(files), file_bytes=0, checked_records=0,
                        checked_bytes=0, rewound_files=0, unterminated_tails=0)
        for path in files:
            try:
                before = path.lstat()
            except FileNotFoundError:
                if full:
                    raise RetentionViolation("results changed during full audit")
                continue
            if not stat.S_ISREG(before.st_mode):
                raise RetentionViolation("result must be a regular file")
            identity = (before.st_dev, before.st_ino)
            size = before.st_size
            evidence["file_bytes"] += size
            previous = self.positions.get(path)
            offset = 0
            if not full and previous and previous[0] == identity:
                if previous[1:3] == (size, before.st_mtime_ns):
                    evidence["unterminated_tails"] += previous[3] < size
                    continue
                if size > previous[1] and size >= previous[3]:
                    offset = previous[3]
            if previous and offset == 0:
                evidence["rewound_files"] += 1
            flags = os.O_RDONLY | getattr(os, "O_NOFOLLOW", 0)
            try:
                descriptor = os.open(path, flags)
            except FileNotFoundError:
                if full:
                    raise RetentionViolation("results changed during full audit")
                continue
            with os.fdopen(descriptor, "rb") as stream:
                opened = os.fstat(stream.fileno())
                if (opened.st_dev, opened.st_ino) != identity:
                    raise RetentionViolation("result generation changed during open")
                stream.seek(offset)
                while stream.tell() < size:
                    line_start = stream.tell()
                    line = stream.readline(size - line_start)
                    if not line:
                        break
                    terminated = line.endswith(b"\n")
                    if not terminated and not full:
                        break
                    self._validate(line)
                    evidence["checked_records"] += 1
                    evidence["checked_bytes"] += len(line)
                    # Re-read a valid legacy final line if its newline is later
                    # appended. A partial UTF-8/JSON line is never acknowledged.
                    offset = stream.tell() if terminated else line_start
                self.positions[path] = (identity, size, before.st_mtime_ns, offset)
                evidence["unterminated_tails"] += offset < size
        for path in self.positions.keys() - set(files):
            del self.positions[path]
        if full:
            if self._files() != files:
                raise RetentionViolation("results changed during full audit")
            for path in files:
                current = path.lstat()
                saved = self.positions[path]
                if ((current.st_dev, current.st_ino), current.st_size,
                        current.st_mtime_ns) != saved[:3]:
                    raise RetentionViolation("results changed during full audit")
        evidence.update(mode="full" if full else "incremental",
                        wall_seconds=time.monotonic() - started,
                        cpu_seconds=time.process_time() - cpu)
        return evidence

    def full(self):
        return self._check(True)

    def poll(self):
        return self._check(False)
