#!/usr/bin/env python3
"""Turns `go test -json` on stdin into JUnit XML on stdout, for Specify's `Verify: test` links.

The gate (formal/specify gate) reads test results, it never runs tests: spec/check.sh pipes the
linked packages' run through this and writes reports/junit.xml, and a failed test's output goes
to stderr so the run's log still shows it. A test with no terminal event
(the binary crashed or timed out) is reported as failed, never left out.
"""
import json
import sys
from xml.sax.saxutils import escape, quoteattr

results = {}  # (package, test) -> [status, seconds, output]
for line in sys.stdin:
    try:
        ev = json.loads(line)
    except ValueError:
        continue
    test = ev.get("Test")
    if not test:
        continue
    rec = results.setdefault((ev.get("Package", ""), test), ["fail", 0.0, []])
    action = ev.get("Action")
    if action == "output":
        rec[2].append(ev.get("Output", ""))
    elif action in ("pass", "fail", "skip"):
        rec[0] = action
        rec[1] = ev.get("Elapsed", 0.0)

clean = lambda s: "".join(c for c in s if c in "\t\n" or " " <= c <= "퟿" or "" <= c <= "�")
failures = sum(1 for r in results.values() if r[0] == "fail")
skipped = sum(1 for r in results.values() if r[0] == "skip")
out = ['<?xml version="1.0" encoding="UTF-8"?>']
out.append('<testsuite name="go test" tests="%d" failures="%d" skipped="%d">' % (len(results), failures, skipped))
for (pkg, test), (status, seconds, output) in sorted(results.items()):
    head = "  <testcase classname=%s name=%s time=\"%.3f\"" % (quoteattr(pkg), quoteattr(test), seconds)
    if status == "pass":
        out.append(head + "/>")
        continue
    tail = escape(clean("".join(output)[-4000:]))
    tag = "skipped" if status == "skip" else "failure"
    out.append("%s>\n    <%s message=%s>%s</%s>\n  </testcase>" % (head, tag, quoteattr(status), tail, tag))
    if status == "fail":
        sys.stderr.write("--- FAIL: %s %s\n%s\n" % (pkg, test, "".join(output)[-4000:]))
out.append("</testsuite>")
print("\n".join(out))
sys.exit(1 if failures else 0)
