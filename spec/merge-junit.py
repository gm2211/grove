#!/usr/bin/env python3
"""Appends the test suites of other JUnit reports to the first one, in place.

    spec/merge-junit.py reports/junit.xml reports/ui-junit.xml

formal/specify.json names one report, reports/junit.xml (the Go tests, from spec/check.sh); CI adds
the UI's Vitest suites to it so the gate reads both. A report that is missing or not JUnit fails.
"""

import sys
import xml.etree.ElementTree as ET


def suites(path):
    root = ET.parse(path).getroot()
    if root.tag == "testsuite":
        return [root]
    if root.tag == "testsuites":
        return list(root.iter("testsuite"))
    sys.exit(f"merge-junit: {path} is not a JUnit report (root <{root.tag}>)")


def main():
    if len(sys.argv) < 3:
        sys.exit("usage: merge-junit.py <into.xml> <from.xml>...")
    into = sys.argv[1]
    merged = ET.Element("testsuites")
    for path in sys.argv[1:]:
        merged.extend(suites(path))
    ET.ElementTree(merged).write(into, encoding="UTF-8", xml_declaration=True)


if __name__ == "__main__":
    main()
