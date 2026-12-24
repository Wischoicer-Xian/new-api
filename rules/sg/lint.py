#!/usr/bin/env python3
"""Custom lint for CHK-BILL-001: no hardcoded cross-repo service tokens.

Go AST equivalent rule: rules/sg/hardcoded-internal-service-token.yml.
ast-grep (sg) is not installed on this host, so this stdlib-only source
scanner enforces the same invariant and is the executable driver.
"""
from __future__ import annotations

import re
import sys
from pathlib import Path

ROOT = Path(__file__).resolve().parents[2]
CHECK_ID = "CHK-NEWAPI-001"

TOKEN_NAME = re.compile(
    r"(?i)(SERVICE_TOKEN|INTERNAL_TOKEN|SECRET_TOKEN|ServiceToken|InternalToken|SecretToken)"
)
ENV_OR_HEADER_NAME = re.compile(r"(?i)^.*(_ENV|_HEADER|HEADER[A-Z_]*|ENV[A-Z_]*)$")
HEADER_LIKE = re.compile(r"(?i)^.*(token|secret|authorization)$")
SECRET_VALUE = re.compile(r"^[A-Za-z0-9_./+=~-]{12,}$")

LITERAL = re.compile(r'^"[^"]{12,}"$')
ASSIGN = re.compile(
    r'^\s*(?:var\s+|const\s+)?([A-Za-z_][A-Za-z0-9_.]*)\s*(?::[^=]+)?=\s*("[^"]*")\s*$'
)
SETENV = re.compile(r'\bos\.Setenv\(\s*"([^"]+)"\s*,\s*("[^"]*")\s*\)')


def scan_file(path: Path) -> list[str]:
    text = path.read_text(encoding="utf-8", errors="replace")
    text = re.sub(r"/\*.*?\*/", "", text, flags=re.S)
    text = re.sub(r"//[^\n]*", "", text)
    findings: list[str] = []
    rel = path.relative_to(ROOT)
    for lineno, line in enumerate(text.splitlines(), 1):
        m = ASSIGN.match(line)
        if (
            m
            and TOKEN_NAME.search(m.group(1))
            and LITERAL.match(m.group(2))
            and not ENV_OR_HEADER_NAME.match(m.group(1))
            and not (HEADER_LIKE.match(m.group(1)) and not SECRET_VALUE.match(m.group(2).strip('"')))
        ):
            findings.append(f"{CHECK_ID} FAIL {rel}:{lineno}: hardcoded token literal in {m.group(1)}")
        for name, literal in SETENV.findall(line):
            if TOKEN_NAME.search(name) and LITERAL.match(literal):
                findings.append(f"{CHECK_ID} FAIL {rel}:{lineno}: hardcoded token in os.Setenv({name})")
    return findings


def main() -> int:
    target = ROOT
    files = sorted(
        p for p in target.rglob("*.go")
        if not p.name.endswith("_test.go") and "rules/sg/fixtures" not in str(p)
    )
    findings: list[str] = []
    for p in files:
        findings.extend(scan_file(p))

    neg = ROOT / "rules/sg/fixtures/violation.go"
    pos = ROOT / "rules/sg/fixtures/allowed.go"
    neg_hits = scan_file(neg)
    pos_hits = scan_file(pos)
    if not neg_hits:
        print(f"{CHECK_ID} SELFTEST FAIL negative fixture was not flagged", file=sys.stderr)
        return 1
    if pos_hits:
        print(f"{CHECK_ID} SELFTEST FAIL positive fixture was flagged", file=sys.stderr)
        return 1
    if findings:
        for f in findings:
            print(f, file=sys.stderr)
        return 1
    print(f"{CHECK_ID} PASS files={len(files)} selftest=neg_caught,pos_clean")
    return 0


if __name__ == "__main__":
    sys.exit(main())
