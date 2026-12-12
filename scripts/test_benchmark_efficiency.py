import importlib.util
import json
import pathlib
import subprocess
import sys
import tempfile
import unittest

spec = importlib.util.spec_from_file_location(
    "efficiency", pathlib.Path(__file__).with_name("benchmark-efficiency.py")
)
efficiency = importlib.util.module_from_spec(spec)
spec.loader.exec_module(efficiency)


class BenchmarkComparisonTest(unittest.TestCase):
    def test_distinct_layout_cases_keep_raw_names_and_pair_one_metric(self):
        import os

        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            for name, expression, ns in [("baseline", "LayoutA", 100), ("candidate", "LayoutB", 50)]:
                executable = root / name
                executable.write_text(
                    f"#!{sys.executable}\nimport sys\n"
                    f"assert sys.argv[sys.argv.index('-test.bench')+1]=={expression!r}\n"
                    f"print('Benchmark{expression} 1 {ns} ns/op')\n"
                )
                executable.chmod(0o700)
            config = {
                "root": str(root), "cpu": min(os.sched_getaffinity(0)), "procs": 1,
                "benchmark": "Unused", "baseline_benchmark": "LayoutA",
                "candidate_benchmark": "LayoutB", "case_name": "selection",
                "benchtime": "1x", "timeout": 10, "metric": "ns/op",
                "larger_is_better": False,
            }
            result = subprocess.run(
                [sys.executable, "-"],
                input=efficiency.MEASURE.replace("CONFIG", repr(json.dumps(config)), 1),
                text=True, capture_output=True,
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            report = json.loads((root / "results.json").read_text())
            self.assertEqual(report["summary"][0]["case"], "selection")
            self.assertEqual(report["summary"][0]["pairs_above_five_percent"], 5)
            self.assertEqual(report["samples"][0]["measurements"][0]["source_case"], "BenchmarkLayoutA")

    def test_throughput_direction_and_noise_use_selected_metric(self):
        with tempfile.TemporaryDirectory() as directory:
            root = pathlib.Path(directory)
            for name, ns, rate in [("baseline", 100, 10), ("candidate", 120, 20)]:
                executable = root / name
                executable.write_text(
                    f"#!{sys.executable}\n"
                    f"print('BenchmarkFixture 1 {ns} ns/op {rate} successes/s')\n"
                )
                executable.chmod(0o700)
            import os

            cpu = min(os.sched_getaffinity(0))
            config = {
                "root": str(root), "cpu": cpu, "procs": 1,
                "benchmark": "Fixture", "benchtime": "1x", "timeout": 10,
                "metric": "successes/s", "larger_is_better": True,
            }
            code = efficiency.MEASURE.replace("CONFIG", repr(json.dumps(config)), 1)
            result = subprocess.run(
                [sys.executable, "-"], input=code, text=True, capture_output=True
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            report = json.loads((root / "results.json").read_text())
            self.assertEqual(len(report["samples"]), 12)
            self.assertEqual(report["samples"][0]["repeat"], -2)
            self.assertEqual(report["samples"][-1]["repeat"], -1)
            summary = report["summary"][0]
            self.assertEqual(summary["candidate_faster_pairs"], 5)
            self.assertEqual(summary["pairs_above_five_percent"], 5)
            self.assertEqual(summary["paired_gains"], [1.0] * 5)
            self.assertEqual(summary["control_drift"], 0)

            config.update(metric="ns/op", larger_is_better=False)
            code = efficiency.MEASURE.replace("CONFIG", repr(json.dumps(config)), 1)
            result = subprocess.run(
                [sys.executable, "-"], input=code, text=True, capture_output=True
            )
            self.assertEqual(result.returncode, 0, result.stderr)
            summary = json.loads((root / "results.json").read_text())["summary"][0]
            self.assertEqual(summary["candidate_faster_pairs"], 0)
            self.assertEqual(summary["pairs_above_five_percent"], 0)


if __name__ == "__main__":
    unittest.main()
