#!/usr/bin/env python3
"""Sum pi's own token and cost accounting from one unattended session file.

The unattended watcher runs pi in text mode, so the only lasting record of what
a task spent is the session jsonl: pi writes one ``usage`` object per assistant
message (input/output/cache/reasoning tokens and a ``cost`` block). This prints
a single JSON object the watcher posts with ``task_usage`` after pi exits.

Cost is only meaningful when the provider reported it. ``cost.totalFromProvider``
says whether it did; a zero or absent total is reported as ``null`` (unknown),
never as free. Token counts are always summed, so a provider with no cost data
still yields a useful token total and a per-model breakdown for later pricing.
"""

import json
import sys

# Token fields pi reports per assistant message. ``totalTokens`` is pi's own
# sum; the individual fields are what get summed for an independent total.
TOKEN_FIELDS = ("input", "output", "cacheRead", "cacheWrite", "reasoning", "totalTokens")


def _int(value):
    if isinstance(value, bool) or not isinstance(value, (int, float)):
        return 0
    if value != value or value in (float("inf"), float("-inf")):
        return 0
    return int(value) if value >= 0 else 0


def _empty():
    totals = {field: 0 for field in TOKEN_FIELDS}
    totals.update({"messages": 0, "costUsd": None, "costReported": False})
    return totals


def _add(totals, usage):
    for field in TOKEN_FIELDS:
        totals[field] += _int(usage.get(field))
    cost = usage.get("cost") if isinstance(usage.get("cost"), dict) else {}
    total = cost.get("total")
    from_provider = bool(cost.get("totalFromProvider"))
    totals["messages"] += 1
    if not isinstance(total, (int, float)) or isinstance(total, bool) or total != total:
        total = 0.0
    if total < 0:
        total = 0.0
    totals["_cost"] = totals.get("_cost", 0.0) + float(total)
    # "Reported" requires every priced message to carry a provider total; a
    # partial or estimated sum must not be presented as exact.
    totals["_all_reported"] = totals.get("_all_reported", True) and from_provider


def _finish(totals):
    cost = totals.pop("_cost", 0.0)
    reported = totals.pop("_all_reported", True)
    totals["costUsd"] = round(cost, 10) if cost > 0 else None
    totals["costReported"] = bool(cost > 0 and reported and totals["messages"])
    return totals


def summarize_lines(lines):
    """Fold an iterable of session-jsonl lines into one usage summary."""
    totals = _empty()
    by_model = {}
    for raw in lines:
        raw = raw.strip()
        if not raw:
            continue
        try:
            entry = json.loads(raw)
        except ValueError:
            continue
        if not isinstance(entry, dict):
            continue
        # Session entries nest the assistant message under "message"; some
        # tooling writes usage at the top level, so accept both.
        message = entry.get("message") if isinstance(entry.get("message"), dict) else entry
        usage = message.get("usage")
        if not isinstance(usage, dict):
            continue
        _add(totals, usage)
        provider = message.get("provider") if isinstance(message.get("provider"), str) else ""
        model = message.get("model") if isinstance(message.get("model"), str) else ""
        key = (provider, model)
        group = by_model.setdefault(key, _empty())
        _add(group, usage)

    result = _finish(totals)
    result["byModel"] = [
        dict(_finish(group), provider=key[0], model=key[1])
        for key, group in sorted(by_model.items())
    ]
    return result


def summarize(path):
    # "-" reads stdin so the watcher can pass just the lines written by this
    # attempt (a resumed task's session file already holds earlier attempts).
    if path == "-":
        return summarize_lines(sys.stdin)
    with open(path, "r", encoding="utf-8", errors="replace") as handle:
        return summarize_lines(handle)


def main(argv):
    if len(argv) != 2:
        print("usage: piso-task-usage.py <session.jsonl|->", file=sys.stderr)
        return 2
    try:
        summary = summarize(argv[1])
    except OSError as exc:
        print(f"piso-task-usage: {exc}", file=sys.stderr)
        return 1
    json.dump(summary, sys.stdout, separators=(",", ":"))
    sys.stdout.write("\n")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv))
