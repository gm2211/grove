"""Convert top-level Go test events to TAP without copying test output into reports."""
import json
import sys

count = 0
print("TAP version 13")
for line in sys.stdin:
    event = json.loads(line)
    test = event.get("Test", "")
    action = event["Action"]
    if not test or "/" in test:
        continue
    if action == "fail":
        print(f"{event['Package']}/{test} failed", file=sys.stderr)
    if action in ("pass", "fail"):
        count += 1
        result = "ok" if action == "pass" else "not ok"
        print(f"{result} {count} - {event['Package']}/{test}")
print(f"1..{count}")
