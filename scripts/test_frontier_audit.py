"""Run with python3 -m unittest discover -s scripts -p 'test_*.py'."""
import gzip
import json
import pathlib
import subprocess
import sys
import tempfile
import unittest

SCRIPT = pathlib.Path(__file__).with_name('analyze-frontier-audit.py')

class AuditTest(unittest.TestCase):
    def run_audit(self, rows):
        with tempfile.TemporaryDirectory() as d:
            root = pathlib.Path(d)
            with gzip.open(root / 'audit.gz', 'wt') as f:
                for row in rows:
                    f.write(json.dumps(row) + '\n')
            result = subprocess.run([sys.executable, str(SCRIPT), str(root / 'audit.gz'), '--database', str(root / 'group.sqlite'), '--output', str(root / 'counts.json')], capture_output=True, text=True)
            output = json.loads((root / 'counts.json').read_text()) if (root / 'counts.json').exists() else None
            return result, output

    def test_counts_keep_provenance_and_receipts_distinct(self):
        row = dict(kind='staged', uri_hash='a'*64, payload_hash='b'*64, origin_hash='c'*64, receipt_hash='d'*64, depth=2, hops=1, attempt=0, normal=True, candidate_state='pending', better_path=False)
        rows = [dict(kind='header', format=1, read_timestamp=12), row, dict(row, receipt_hash='e'*64), dict(row, origin_hash='f'*64, payload_hash='0'*64, depth=1, better_path=True), dict(kind='summary', complete=True, read_timestamp=12, staged_records=3, logical_sha256='1'*64, namespaces={})]
        r, out = self.run_audit(rows)
        self.assertEqual(r.returncode, 0, r.stderr)
        for name, count in dict(staged_records=3, unique_canonical_urls=1, duplicate_url_records=2, exact_duplicate_payload_records=1, cross_origin_url_groups=1, different_traversal_url_groups=1, distinct_receipts=2, better_path_records=1).items():
            self.assertEqual(out[name], count, name)

    def test_incomplete_or_wrong_snapshot_cannot_pass(self):
        header = dict(kind='header', format=1, read_timestamp=12)
        for rows in [[header], [header,dict(kind='summary', complete=True, read_timestamp=13, staged_records=0)], [header,dict(kind='summary', complete=False, read_timestamp=12, staged_records=0)]]:
            result, output = self.run_audit(rows)
            self.assertNotEqual(result.returncode, 0)
            self.assertIsNone(output)

if __name__ == '__main__':
    unittest.main()
