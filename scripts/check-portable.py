"""Reject hardcoded temporary paths in portable Go tests."""

import re
import sys
from pathlib import Path


platform_tests = ("_unix_test.go", "_linux_test.go", "_darwin_test.go", "_windows_test.go")
failed = False
for path in sorted(Path(".").rglob("*_test.go")):
    if path.name.endswith(platform_tests):
        continue
    source = path.read_text(encoding="utf-8")
    if re.search(r"^//go:build (?:!windows|unix)$", source, re.MULTILINE):
        continue
    for number, line in enumerate(source.splitlines(), 1):
        if not re.search(r'["`]/tmp/', line) or line.lstrip().startswith("//"):
            continue
        # Unix protocol fixtures can document an exception on that line only.
        if re.search(r"// portable-ok: \S", line):
            continue
        print(f"{path}:{number}: Hardcoded /tmp path in portable test (use t.TempDir()): "
              f"{line.strip()}", file=sys.stderr)
        failed = True

sys.exit(failed)
