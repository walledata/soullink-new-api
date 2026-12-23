#!/usr/bin/env python3
"""Fail when fork changes would publish private hosts or credentials.

This repository is public. The guard scans lines that the fork adds on top of
the official baseline, the fork commit messages and, when set, the pull request
title and body. Findings name the location and the kind only. They never print
the matched value, because the CI logs of a public repository are public too.

Usage: python3 -B ops/verse/tests/public_guard.py [--base SHA] [target]

Optional deny lists hold literal hosts or names that must never appear, one per
line, compared without case: VERSE_PUBLIC_DENYLIST (CI secret) and the file
named by VERSE_PUBLIC_DENYLIST_FILE (local private copy).
"""

import argparse
import ipaddress
import os
import re
import subprocess
import sys
from pathlib import Path

IPV4 = re.compile(r"(?<![\w.])(?:\d{1,3}\.){3}\d{1,3}(?![\w.])")
SECRETS = [
    ("private key", re.compile(r"-----BEGIN [A-Z ]*PRIVATE KEY-----")),
    ("API key", re.compile(r"\b(?:sk|csk)-[A-Za-z0-9_-]{20,}")),
    ("GitHub token", re.compile(r"\b(?:gh[pousr]_[A-Za-z0-9]{30,}|github_pat_[A-Za-z0-9_]{30,})")),
    ("bearer credential", re.compile(r"\bBearer\s+[A-Za-z0-9._~+/=-]{24,}")),
    ("JWT", re.compile(r"\beyJ[A-Za-z0-9_-]{10,}\.[A-Za-z0-9_-]{10,}\.")),
    (
        "credential assignment",
        re.compile(r"(?i)\b(?:api[_-]?key|token|secret|password|passwd)\b\s*[:=]\s*['\"][^'\"\s$]{16,}['\"]"),
    ),
]


def official_baseline():
    text = (Path(__file__).resolve().with_name("baseline.sh")).read_text()
    return re.search(r"^official=([0-9a-f]{40})$", text, re.M).group(1)


def deny_list():
    entries = os.environ.get("VERSE_PUBLIC_DENYLIST", "").splitlines()
    path = os.environ.get("VERSE_PUBLIC_DENYLIST_FILE")
    if path:
        entries += Path(path).read_text().splitlines()
    return [e.strip().lower() for e in entries if e.strip() and not e.lstrip().startswith("#")]


def problems(text, denied):
    found = []
    for match in IPV4.finditer(text):
        try:
            address = ipaddress.ip_address(match.group())
        except ValueError:
            continue
        if address.is_global:
            found.append("public IPv4 address")
    found += [kind for kind, pattern in SECRETS if pattern.search(text)]
    lowered = text.lower()
    if any(entry in lowered for entry in denied):
        found.append("deny-listed name")
    return found


def git(*args):
    return subprocess.run(["git", *args], check=True, capture_output=True, text=True).stdout


def main(argv):
    parser = argparse.ArgumentParser()
    parser.add_argument("--base", default=None)
    parser.add_argument("target", nargs="?", default="HEAD")
    args = parser.parse_args(argv)
    base = args.base or official_baseline()
    denied = deny_list()
    findings = []

    path, line = None, 0
    diff = git("diff", "-U0", "--no-color", "--no-ext-diff", "--no-renames", "--diff-filter=AM", base, args.target)
    for row in diff.splitlines():
        if row.startswith("+++ "):
            path = row[6:] if row.startswith("+++ b/") else None
        elif row.startswith("@@"):
            line = int(re.match(r"@@ -\S+ \+(\d+)", row).group(1))
        elif row.startswith("+") and path:
            findings += [f"{path}:{line}: {kind}" for kind in problems(row[1:], denied)]
            line += 1

    log = git("log", "--format=%H%x00%B%x01", f"{base}..{args.target}")
    for entry in filter(str.strip, log.split("\x01")):
        sha, _, message = entry.strip().partition("\x00")
        findings += [f"commit {sha[:12]} message: {kind}" for kind in problems(message, denied)]

    for name in ("PR_TITLE", "PR_BODY"):
        findings += [f"pull request {name[3:].lower()}: {kind}" for kind in problems(os.environ.get(name, ""), denied)]

    if findings:
        print("Remove these values before they become public. The values are not printed.", file=sys.stderr)
        print("\n".join(dict.fromkeys(findings)), file=sys.stderr)
        return 1
    print(f"No public IPv4 address, credential or deny-listed name found since {base[:12]}.")
    return 0


if __name__ == "__main__":
    sys.exit(main(sys.argv[1:]))
