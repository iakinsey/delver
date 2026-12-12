import json
import os
from pathlib import Path
import tempfile
import unittest

from retention_guard import RetainedOutputGuard, RetentionViolation


def line(features):
    return json.dumps({"message": {"features": features}}, ensure_ascii=False).encode() + b"\n"


class RetentionGuardTests(unittest.TestCase):
    def setUp(self):
        self.temp = tempfile.TemporaryDirectory()
        self.addCleanup(self.temp.cleanup)
        self.root = Path(self.temp.name)
        self.path = self.root / "results.jsonl"
        self.guard = RetainedOutputGuard(self.root)

    def test_checks_every_append_without_rescanning_history(self):
        self.path.write_bytes(line({"title": "one"}) * 3)
        self.assertEqual(self.guard.full()["checked_records"], 3)
        self.assertEqual(self.guard.poll()["checked_bytes"], 0)
        with self.path.open("ab") as out:
            out.write(line({"title": "two"}) * 2)
        self.assertEqual(self.guard.poll()["checked_records"], 2)
        self.assertEqual(self.guard.full()["checked_records"], 5)

    def test_replacement_and_same_size_edits_cannot_bypass_checks(self):
        for replace in (False, True):
            with self.subTest(replace=replace):
                self.path.write_bytes(line({"data": "x"}))
                self.guard.full()
                stamp = self.path.stat().st_mtime_ns
                if replace:
                    replacement = self.root / "new"
                    replacement.write_bytes(line({"text": "x"}))
                    os.replace(replacement, self.path)
                else:
                    with self.path.open("r+b") as out:
                        out.write(line({"text": "x"}))
                    os.utime(self.path, ns=(stamp + 1000000, stamp + 1000000))
                with self.assertRaises(RetentionViolation):
                    self.guard.poll()

    def test_truncation_and_all_ngram_fields_are_rechecked(self):
        for name in ("text", "ngram", "ngrams"):
            with self.subTest(name=name):
                self.path.write_bytes(line({"title": "safe"}) * 10)
                self.guard.full()
                self.path.write_bytes(line({name: ["synthetic"]}))
                with self.assertRaises(RetentionViolation):
                    self.guard.poll()

    def test_partial_unicode_line_waits_for_newline(self):
        data = line({"title": "Löwe"})
        cut = data.index(b"\xc3") + 1
        self.path.write_bytes(data[:cut])
        self.assertEqual(self.guard.poll()["checked_records"], 0)
        with self.path.open("ab") as out:
            out.write(data[cut:])
        self.assertEqual(self.guard.poll()["checked_records"], 1)
        self.assertEqual(self.guard.poll()["checked_records"], 0)

    def test_closed_audit_rejects_incomplete_json_and_accepts_legacy_no_newline(self):
        self.path.write_bytes(b'{"features":')
        with self.assertRaises(ValueError):
            self.guard.full()
        self.path.write_bytes(line({"title": "safe"}).rstrip(b"\n"))
        self.assertEqual(self.guard.full()["checked_records"], 1)
        with self.path.open("ab") as out:
            out.write(b"\n" + line({"title": "second"}))
        self.assertEqual(self.guard.poll()["checked_records"], 2)

    def test_links_and_invalid_envelopes_fail_without_exporting_content(self):
        outside = self.root / "outside"
        outside.write_bytes(line({"text": "synthetic"}))
        self.path.symlink_to(outside)
        with self.assertRaises(RetentionViolation):
            self.guard.full()
        self.path.unlink()
        self.path.write_text('null\n')
        with self.assertRaises(RetentionViolation):
            self.guard.poll()


if __name__ == "__main__":
    unittest.main()
