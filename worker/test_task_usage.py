import importlib.util
import json
from pathlib import Path
import io
import sys
import tempfile
import unittest

spec = importlib.util.spec_from_file_location(
    "task_usage", Path(__file__).with_name("piso-task-usage.py")
)
task_usage = importlib.util.module_from_spec(spec)
spec.loader.exec_module(task_usage)


def message(usage, provider="piso-ai-ml-api", model="deepseek-v3"):
    return json.dumps({
        "type": "message",
        "message": {"role": "assistant", "provider": provider, "model": model, "usage": usage},
    })


class SummarizeTests(unittest.TestCase):
    def test_sums_tokens_across_messages(self):
        lines = [
            message({"input": 100, "output": 20, "cacheRead": 5, "cacheWrite": 0,
                     "reasoning": 3, "totalTokens": 120}),
            message({"input": 200, "output": 40, "cacheRead": 10, "totalTokens": 240}),
        ]
        got = task_usage.summarize_lines(lines)
        self.assertEqual(got["messages"], 2)
        self.assertEqual(got["input"], 300)
        self.assertEqual(got["output"], 60)
        self.assertEqual(got["cacheRead"], 15)
        self.assertEqual(got["totalTokens"], 360)
        self.assertIsNone(got["costUsd"], "no provider cost must read unknown, not free")
        self.assertFalse(got["costReported"])

    def test_provider_reported_cost_is_summed_and_flagged(self):
        lines = [
            message({"input": 1, "output": 1, "totalTokens": 2,
                     "cost": {"total": 0.01, "totalFromProvider": True}}),
            message({"input": 1, "output": 1, "totalTokens": 2,
                     "cost": {"total": 0.02, "totalFromProvider": True}}),
        ]
        got = task_usage.summarize_lines(lines)
        self.assertAlmostEqual(got["costUsd"], 0.03)
        self.assertTrue(got["costReported"])

    def test_partial_provider_cost_is_not_reported_as_exact(self):
        lines = [
            message({"input": 1, "output": 1, "cost": {"total": 0.01, "totalFromProvider": True}}),
            message({"input": 1, "output": 1, "cost": {"total": 0.5, "totalFromProvider": False}}),
        ]
        got = task_usage.summarize_lines(lines)
        self.assertAlmostEqual(got["costUsd"], 0.51)
        self.assertFalse(got["costReported"], "a mixed estimate is not an exact cost")

    def test_by_model_breakdown(self):
        lines = [
            message({"input": 10, "output": 1, "totalTokens": 11}, model="a"),
            message({"input": 20, "output": 2, "totalTokens": 22}, model="b"),
            message({"input": 30, "output": 3, "totalTokens": 33}, model="a"),
        ]
        got = task_usage.summarize_lines(lines)
        models = {row["model"]: row for row in got["byModel"]}
        self.assertEqual(models["a"]["input"], 40)
        self.assertEqual(models["a"]["messages"], 2)
        self.assertEqual(models["b"]["input"], 20)
        self.assertEqual(got["input"], 60, "totals equal the sum of the breakdown")

    def test_missing_and_malformed_entries_are_ignored(self):
        lines = [
            "",
            "not json",
            json.dumps({"type": "message", "message": {"role": "user"}}),
            json.dumps({"type": "message", "message": {"usage": "nope"}}),
            json.dumps([1, 2, 3]),
            message({"input": -5, "output": "x", "cacheRead": None,
                     "cost": {"total": "free"}}),
        ]
        got = task_usage.summarize_lines(lines)
        self.assertEqual(got["messages"], 1)
        self.assertEqual(got["input"], 0)
        self.assertEqual(got["output"], 0)
        self.assertIsNone(got["costUsd"])

    def test_reads_a_real_file(self):
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "task.jsonl"
            path.write_text(message({"input": 7, "output": 3, "totalTokens": 10}) + "\n")
            got = task_usage.summarize(str(path))
            self.assertEqual(got["totalTokens"], 10)

    def test_stdin_reads_only_the_lines_given(self):
        # A resumed task feeds the watcher just the lines this attempt wrote.
        saved = sys.stdin
        sys.stdin = io.StringIO(message({"input": 5, "output": 1, "totalTokens": 6}) + "\n")
        try:
            got = task_usage.summarize("-")
        finally:
            sys.stdin = saved
        self.assertEqual(got["messages"], 1)
        self.assertEqual(got["input"], 5)

    def test_cli_errors_on_missing_file(self):
        self.assertEqual(task_usage.main(["piso-task-usage.py", "/nope.jsonl"]), 1)
        self.assertEqual(task_usage.main(["piso-task-usage.py"]), 2)


if __name__ == "__main__":
    unittest.main()
