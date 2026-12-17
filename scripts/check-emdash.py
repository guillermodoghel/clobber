#!/usr/bin/env python3
"""Fail when an em dash (U+2014) appears in authored text.

The house rule is absolute: never, anywhere, including code, comments, docs, commit
messages and API output. This is the enforcement.

Why Python and not grep. The first version of this check was `grep -rlP '\\x{2014}'`, which works
on the GNU grep CI runs and is silently rejected by the BSD grep on a Mac: `grep: invalid option
-- P`, empty output, exit 0, check reports clean. A portability bug that turns a check into a
rubber stamp is worse than no check, because a green one stops anybody looking. Python is already
required by the site tooling, behaves the same on both, and lets the codepoint be written as an
escape so this file does not trip its own rule.

research/ is the only exempt tree: it quotes outside material verbatim, so the character there is
somebody else's, not ours. dist/ is skipped because it is built, not authored.

The front-end suffixes joined on 2026-09-14 (CLO-64). They were missing from the day this file was
written, which is why three em dashes sat in ui/src/components.tsx for a month with a green check
above them: a checker's scope is part of the rule, and a rule that does not cover the file it is
broken in is not enforced.
"""

import pathlib
import sys

EM_DASH = "\u2014"  # written as an escape so this file does not trip its own check
SUFFIXES = {".go", ".md", ".py", ".html", ".ts", ".tsx", ".js", ".mjs", ".css"}
SKIP_DIRS = {".git", "node_modules", "research", ".next", "vendor", "dist"}


def offenders(root: pathlib.Path):
    for path in sorted(root.rglob("*")):
        if path.suffix not in SUFFIXES or not path.is_file():
            continue
        if SKIP_DIRS.intersection(path.parts):
            continue
        try:
            text = path.read_text(encoding="utf-8")
        except (UnicodeDecodeError, OSError):
            continue
        count = text.count(EM_DASH)
        if count:
            yield path, count


def main() -> int:
    root = pathlib.Path(sys.argv[1] if len(sys.argv) > 1 else ".")
    found = list(offenders(root))
    if not found:
        print("ok   no em dash in authored text")
        return 0
    print("em dash found in authored text:")
    for path, count in found:
        print(f"  {path}: {count}")
    print("\nUse commas, colons, parentheses, or restructure.")
    return 1


if __name__ == "__main__":
    sys.exit(main())
