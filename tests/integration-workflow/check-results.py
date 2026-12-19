#!/usr/bin/env python3
"""Decide whether a required integration test run passed, from the test runner's structured results.

A run passes only when the runner exited zero, the results are complete and consistent, they name at least one test,
and every test passed. A skipped, failed, errored or unfinished test fails the run, and so does a missing, unreadable,
truncated or inconsistent results file.

usage: check-results.py --format junit|gotest --exit-status N [--summary FILE] [--redact-env NAME]... RESULTS

junit reads a JUnit XML report such as pytest's --junitxml. gotest reads the event stream of go test -json.

The verdict, counts, test identifiers and outcomes go to stdout and, with --summary, are appended to FILE. They never
include failure messages or test output. For gotest, stdout alone also carries the output of each test that did not
pass, since the event stream is the only record of it. Everything printed has the values of the --redact-env
variables replaced, identifiers reduced to a safe character set, and output lines prefixed so none can be read as a
workflow command.
"""

import argparse
import json
import os
import re
import sys
import xml.etree.ElementTree as ET

PASSED = "passed"
SKIPPED = "skipped"
FAILED = "failed"
ERROR = "error"
UNFINISHED = "unfinished"
OUTCOMES = (PASSED, SKIPPED, FAILED, ERROR, UNFINISHED)

GO_ACTIONS = {"start", "run", "pause", "cont", "pass", "bench", "fail", "output", "skip", "build-output", "build-fail"}
GO_TERMINAL = {"pass", "fail", "skip"}
UNSAFE_ID = re.compile(r"[^A-Za-z0-9_.:/\[\]()#=+@,-]")
CONTROL = re.compile(r"[\x00-\x08\x0b-\x1f\x7f]")


class ResultsError(Exception):
    pass


class Redactor:
    def __init__(self, names):
        self.values = sorted({os.environ[n] for n in names if os.environ.get(n)}, key=len, reverse=True)

    def text(self, s):
        for v in self.values:
            s = s.replace(v, "[redacted]")
        return s

    def ident(self, s):
        s = UNSAFE_ID.sub("?", self.text(s))
        return s if len(s) <= 200 else s[:197] + "..."

    def output(self, s):
        return "".join("    | " + CONTROL.sub("?", self.text(line)) + "\n" for line in s.splitlines())


def count_attr(element, name, path):
    value = element.get(name)
    if value is None:
        return None
    try:
        n = int(value)
    except ValueError:
        raise ResultsError(f"'{path}' has a non-numeric '{name}' count")
    if n < 0:
        raise ResultsError(f"'{path}' has a negative '{name}' count")
    return n


def junit_outcome(case):
    # a testcase can carry more than one child, e.g. a failure and a teardown error; the worst one counts
    outcome = PASSED
    for tag, kind in ((SKIPPED, SKIPPED), ("failure", FAILED), (ERROR, ERROR)):
        if case.find(tag) is not None:
            outcome = kind
    return outcome


def junit_results(path):
    try:
        root = ET.parse(path).getroot()
    except (OSError, ET.ParseError) as e:
        raise ResultsError(f"unable to read junit results '{path}': {type(e).__name__}")
    if root.tag not in ("testsuites", "testsuite"):
        raise ResultsError(f"'{path}' is not a junit report")
    suites = list(root.iter("testsuite"))
    if not suites:
        raise ResultsError(f"'{path}' contains no testsuite")
    problems = []
    outcomes = []
    # compare each suite's declared counts, and any totals on the root, with the testcases actually present
    checks = [(s, list(s.iter("testcase"))) for s in suites]
    if root.tag == "testsuites":
        checks.append((root, list(root.iter("testcase"))))
    for element, cases in checks:
        present = {k: 0 for k in OUTCOMES}
        for case in cases:
            present[junit_outcome(case)] += 1
        for attr, actual in (("tests", len(cases)), ("skipped", present[SKIPPED]), ("failures", present[FAILED]),
                             ("errors", present[ERROR])):
            declared = count_attr(element, attr, path)
            if declared is not None and declared != actual:
                problems.append((f"the report declares {declared} {attr} in a {element.tag} element but contains {actual}", None))
    for suite in suites:
        for case in suite.findall("testcase"):
            name = "::".join(p for p in (case.get("classname", ""), case.get("name", "")) if p)
            outcomes.append((name, junit_outcome(case), ""))
    return outcomes, problems


def gotest_results(path):
    try:
        with open(path, encoding="utf-8") as f:
            lines = f.read().splitlines()
    except (OSError, UnicodeDecodeError) as e:
        raise ResultsError(f"unable to read go test results '{path}': {type(e).__name__}")
    order, state, output = [], {}, {}
    packages = {}  # package -> terminal action, or None while it is still running
    problems = []
    for n, line in enumerate(lines, 1):
        if not line.strip():
            continue
        try:
            event = json.loads(line)
        except json.JSONDecodeError:
            raise ResultsError(f"'{path}' line {n} is not a go test -json event")
        if not isinstance(event, dict):
            raise ResultsError(f"'{path}' line {n} is not a go test -json event")
        action = event.get("Action")
        if action not in GO_ACTIONS:
            raise ResultsError(f"'{path}' line {n} has no known action")
        test = event.get("Test", "")
        if not isinstance(test, str) or not isinstance(event.get("Output", ""), str):
            raise ResultsError(f"'{path}' line {n} is not a go test -json event")
        if action in ("build-output", "build-fail"):
            if not isinstance(event.get("ImportPath"), str) or not event["ImportPath"]:
                raise ResultsError(f"'{path}' line {n} has no import path")
            if action == "build-fail":
                problems.append(("build failed: ", event["ImportPath"]))
            continue
        pkg = event.get("Package")
        if not isinstance(pkg, str) or not pkg:
            raise ResultsError(f"'{path}' line {n} has no package")
        if packages.get(pkg) is not None:
            raise ResultsError(f"'{path}' line {n} follows the end of its package")
        packages.setdefault(pkg, None)
        if not test:
            if action in GO_TERMINAL:
                packages[pkg] = action
                if action == "fail":
                    problems.append(("package failed: ", pkg))
            continue
        key = f"{pkg}.{test}"
        if key not in state:
            order.append(key)
            state[key] = UNFINISHED
            output[key] = []
        if action == "output":
            output[key].append(event.get("Output", ""))
        elif action == "pass":
            state[key] = PASSED
        elif action == "skip":
            state[key] = SKIPPED
        elif action == "fail":
            state[key] = FAILED
    if not packages:
        raise ResultsError(f"'{path}' contains no package events")
    for pkg, terminal in packages.items():
        if terminal is None:
            problems.append(("package did not finish: ", pkg))
    outcomes = [(key, state[key], "".join(output[key]) if state[key] != PASSED else "") for key in order]
    return outcomes, problems


def main(argv):
    parser = argparse.ArgumentParser(description=__doc__.splitlines()[0])
    parser.add_argument("--format", required=True, choices=("junit", "gotest"))
    parser.add_argument("--exit-status", required=True, type=int, help="the test runner's exit status")
    parser.add_argument("--summary", help="append the verdict and outcomes to this file")
    parser.add_argument("--redact-env", action="append", default=[], metavar="NAME",
                        help="replace this environment variable's value wherever it would be printed")
    parser.add_argument("results")
    args = parser.parse_args(argv)
    r = Redactor(args.redact_env)

    try:
        reader = junit_results if args.format == "junit" else gotest_results
        outcomes, problems = reader(args.results)
    except ResultsError as e:
        outcomes, problems = [], [(str(e), None)]

    counts = {k: 0 for k in OUTCOMES}
    for _, outcome, _ in outcomes:
        counts[outcome] += 1
    if args.exit_status != 0:
        problems.append((f"the test runner exited with status {args.exit_status}", None))
    if not outcomes:
        problems.append(("the results name no tests", None))
    problems += [(f"{outcome}: ", name) for name, outcome, _ in outcomes if outcome != PASSED]

    lines = [f"integration results: {len(outcomes)} tests: " + ", ".join(f"{counts[k]} {k}" for k in OUTCOMES)]
    lines += [f"  {outcome}: {r.ident(name)}" for name, outcome, _ in outcomes]
    if problems:
        lines.append("integration results: FAILED")
        # the message is the checker's own; anything taken from the results is reduced like an identifier
        lines += [f"  {r.text(message)}{r.ident(value) if value is not None else ''}" for message, value in problems]
    else:
        lines.append("integration results: PASSED")
    summary = "\n".join(lines) + "\n"

    sys.stdout.write(summary)
    if args.format == "gotest":
        for name, outcome, detail in outcomes:
            if outcome != PASSED and detail:
                sys.stdout.write(f"output of {outcome} test {r.ident(name)}:\n{r.output(detail)}")
    if args.summary:
        with open(args.summary, "a", encoding="utf-8") as f:
            f.write(summary)
    return 1 if problems else 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
