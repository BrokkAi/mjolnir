#!/usr/bin/env python3
"""Mutation self-test for compare.py: delete one tagged field from each of a
deterministic sample of Go structs and check that compare.py then reports a
difference for the Rust type it pairs with the struct.

Usage: python3 -I selftest.py <rust_shapes.json> <go_types.json> <work_dir>
Prints detection counts, split by whether the Go type has custom marshalling.
"""
import copy
import json
import os
import subprocess
import sys

here = os.path.dirname(os.path.abspath(__file__))
rust_json, go_json, work = sys.argv[1:4]
os.makedirs(work, exist_ok=True)
base_out = os.path.join(work, "base")
subprocess.run([sys.executable, "-I", os.path.join(here, "compare.py"), rust_json, go_json, base_out], check=True)
base = json.load(open(os.path.join(base_out, "results.json")))["types"]
go = json.load(open(go_json))
index = {(t["dir"], t["name"]): t for t in go["types"]}

picked = []
for rec in base:
    if rec["status"] != "match" or not rec.get("go"):
        continue
    d, _, name = rec["go"].rpartition(".")
    g = index.get((d, name))
    if not g or g["kind"] != "struct" or rec["kind"] != "struct":
        continue
    tagged = [f for f in g.get("fields", []) if 'json:"' in f["tag"] and not f["tag"].startswith('json:"-"')]
    if len(tagged) < 2 or rec.get("custom_opaque"):
        continue
    picked.append((rec, g, tagged[len(tagged) // 2]))
picked = picked[::max(1, len(picked) // 300)]

mutated = copy.deepcopy(go)
mindex = {(t["dir"], t["name"]): t for t in mutated["types"]}
for rec, g, field in picked:
    t = mindex[(g["dir"], g["name"])]
    t["fields"] = [f for f in t.get("fields", []) if f is not field and f != field]
    # the same key must not survive in the custom-marshalling evidence either
    for key in ("marshal_fields", "marshal_anon", "anon_fields"):
        if key in t:
            t[key] = [x for x in t[key] if x.get("key") != field["tag"].split('"')[1].split(",")[0]
                      and x.get("tag") != field["tag"]]
    keyname = field["tag"].split('"')[1].split(",")[0]
    t["literals"] = [l for l in t.get("literals", []) if keyname not in l.replace('\\"', '"')]
mut_json = os.path.join(work, "go_mutated.json")
json.dump(mutated, open(mut_json, "w"))
out = os.path.join(work, "mut")
subprocess.run([sys.executable, "-I", os.path.join(here, "compare.py"), rust_json, mut_json, out], check=True)
after = {(r["file"], r["name"], r["line"]): r for r in json.load(open(os.path.join(out, "results.json")))["types"]}
stats = {"plain": [0, 0], "custom": [0, 0]}
missed = []
for rec, g, field in picked:
    r = after[(rec["file"], rec["name"], rec["line"])]
    kind = "custom" if rec.get("go_custom") else "plain"
    stats[kind][1] += 1
    if r["status"] != "match":
        stats[kind][0] += 1
    else:
        missed.append("%s %s (removed %s)" % (rec["crate"], rec["name"], field["tag"]))
for k, (hit, total) in stats.items():
    print("%s Go types: %d/%d mutations detected" % (k, hit, total))
print("missed:", *missed[:40], sep="\n  ")
