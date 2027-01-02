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


def clean(s):
    return "".join(c for c in s if c in "\t\n" or " " <= c <= "퟿" or "" <= c <= "�")


failures = sum(1 for r in results.values() if r[0] == "fail")
skipped = sum(1 for r in results.values() if r[0] == "skip")
out = ['<?xml version="1.0" encoding="UTF-8"?>']
out.append(f'<testsuite name="go test" tests="{len(results)}" failures="{failures}" skipped="{skipped}">')
for (pkg, test), (status, seconds, output) in sorted(results.items()):
    head = f'  <testcase classname={quoteattr(pkg)} name={quoteattr(test)} time="{seconds:.3f}"'
    if status == "pass":
        out.append(head + "/>")
        continue
    tail = escape(clean("".join(output)[-4000:]))
    tag = "skipped" if status == "skip" else "failure"
    out.append(f"{head}>\n    <{tag} message={quoteattr(status)}>{tail}</{tag}>\n  </testcase>")
    if status == "fail":
        sys.stderr.write("--- FAIL: {} {}\n{}\n".format(pkg, test, "".join(output)[-4000:]))
out.append("</testsuite>")
print("\n".join(out))
sys.exit(1 if failures else 0)
