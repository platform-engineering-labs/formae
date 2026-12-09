#!/usr/bin/env python3
# © 2026 Platform Engineering Labs Inc.
#
# SPDX-License-Identifier: FSL-1.1-ALv2

"""Check a `go test -json` run against a list of known-gap tests.

Usage: go test -json ... | check_known_gaps.py <list-file>

The list holds one test name per line (as `go test` reports it, subtests
included); blank lines and lines starting with # are ignored. The run must be
made with the listed tests enabled. The check fails unless every listed test
ran and failed, and every other test passed or was skipped. A parent test
fails whenever one of its subtests does, so a failing parent counts only if it
reported an error of its own. A crash of the test binary (panic, fatal error,
timeout, signal) or a build failure fails the check.

Limits: a parent that fails without printing an error (a bare t.Fail) while a
listed subtest fails is not caught, and a parent that logs (t.Log) while a
listed subtest fails is reported as failing, and a TestMain that fails after
a listed test failed is not caught. Keep parent tests to looping over their
subtests, and keep TestMain out of the checked package.
"""

import json
import re
import sys
from collections import defaultdict

# A line a test prints itself (t.Error, t.Fatal, testify, also t.Log), e.g.
# "    foo_test.go:12: ..."; go test attributes it to that test.
ERROR_LINE = re.compile(r"^\s+\S+\.go:\d+: ")
# How a crash of the test binary shows in its output. A binary whose tests
# merely fail exits with status 1.
CRASH_LINE = re.compile(
    r"^(panic: |fatal error: |test timed out after |signal: |exit status (?!1\n))"
)


def main() -> int:
    if len(sys.argv) != 2:
        print(__doc__, file=sys.stderr)
        return 2

    with open(sys.argv[1], encoding="utf-8") as f:
        listed = {
            line.strip()
            for line in f
            if line.strip() and not line.strip().startswith("#")
        }

    outcomes = defaultdict(set)  # test -> actions seen (pass, fail, skip)
    output = defaultdict(list)  # test -> lines it printed
    own_failure = set()  # tests that printed an error of their own
    started = set()
    packages = set()
    package_failed = False
    package_done = False
    problems = []
    for line in sys.stdin:
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            print(line, end="", file=sys.stderr)
            problems.append("go test printed non-JSON output (build or setup failure?)")
            continue
        action = event.get("Action")
        if action in ("build-output", "build-fail"):
            print(event.get("Output", ""), end="", file=sys.stderr)
            if action == "build-fail":
                problems.append("build failed")
            continue
        package = event.get("Package", "")
        packages.add(package)
        test = event.get("Test")
        text = event.get("Output", "")
        if action == "output":
            if CRASH_LINE.match(text):
                problems.append(f"test binary crashed ({test or package}): {text.strip()}")
            if test:
                output[test].append(text)
                if ERROR_LINE.match(text):
                    own_failure.add(test)
        if not test:
            if action in ("pass", "fail", "skip"):
                package_done = True
            if action == "fail":
                package_failed = True
            continue
        if action == "run":
            started.add(test)
        elif action in ("pass", "fail", "skip"):
            outcomes[test].add(action)

    if len(packages) > 1:
        problems.append(f"expected one package, got {sorted(packages)}")
    if not outcomes:
        problems.append("no test results")
    if not package_done:
        problems.append("the package never reported its result (run cut short?)")
    if package_failed and not any("fail" in a for a in outcomes.values()):
        problems.append("the package failed although no test did (setup or TestMain failure?)")

    def explained_by_child(name: str) -> bool:
        prefix = name + "/"
        return name not in own_failure and any(
            t.startswith(prefix) and "fail" in a for t, a in outcomes.items()
        )

    def show(name: str) -> None:
        for text in output.get(name, []):
            print(text, end="", file=sys.stderr)

    for name in sorted(started - outcomes.keys()):
        problems.append(f"started but never finished (crash?): {name}")
    for name in sorted(listed):
        seen = outcomes.get(name, set())
        if not seen:
            problems.append(f"listed but did not run: {name}")
        elif "pass" in seen:
            problems.append(f"listed but passed, take it off the list: {name}")
        elif "skip" in seen:
            problems.append(f"listed but skipped (run with FORMAE_VERIFY_KNOWN_GAPS=1): {name}")
    for name, seen in sorted(outcomes.items()):
        if name in listed or "fail" not in seen or explained_by_child(name):
            continue
        show(name)
        problems.append(f"failed but not listed: {name}")

    if problems:
        print("known gaps check failed:", file=sys.stderr)
        for p in problems:
            print("  " + p, file=sys.stderr)
        return 1

    print(f"known gaps check passed: {len(listed)} listed tests fail, all others pass")
    return 0


if __name__ == "__main__":
    sys.exit(main())
