#!/usr/bin/env python3
"""List the daemon's HTTP routes from the Rust source: routes.py SRC_DIR [OUT.json]"""
import json
import pathlib
import re
import sys

src = pathlib.Path(sys.argv[1])
routes = []
nests = []
for path in sorted(src.rglob("*.rs")):
    if "test" in path.name:
        continue
    text = path.read_text()
    cut = text.find("#[cfg(test)]\nmod tests")
    if cut > 0:
        text = text[:cut]
    for m in re.finditer(r'\.route\(\s*"([^"]+)"\s*,\s*((?:[^()]|\((?:[^()]|\([^()]*\))*\))*)\)', text):
        methods = sorted(set(re.findall(r"\b(get|post|put|delete|patch|head|options|any)\(", m.group(2))))
        routes.append({"file": str(path.relative_to(src)), "path": m.group(1), "methods": methods})
    for m in re.finditer(r'\.nest(?:_service)?\(\s*"([^"]+)"', text):
        nests.append({"file": str(path.relative_to(src)), "prefix": m.group(1)})
if len(sys.argv) > 2:
    json.dump({"routes": routes, "nests": nests}, open(sys.argv[2], "w"), indent=1)
by_file = {}
for r in routes:
    by_file.setdefault(r["file"], []).append(r)
for f, rs in by_file.items():
    print(f"## {f} ({len(rs)})")
    print("  " + "  ".join(f"{'/'.join(m[0].upper() for m in r['methods']) or '?'}:{r['path']}" for r in rs))
print("nests:", nests)
print("total", len(routes))
