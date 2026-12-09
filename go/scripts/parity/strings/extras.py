"""Cross-checks that string-literal matching cannot do: migration revisions
and files pulled into Rust with include_str!/include_bytes!."""
import hashlib
import os
import re

MIG = re.compile(r"\bversion\s*<\s*(\d+)\b")


def migration_versions(path):
    with open(path, encoding="utf-8") as fh:
        return set(int(v) for v in MIG.findall(fh.read()))


def sha(path):
    with open(path, "rb") as fh:
        return hashlib.sha256(fh.read()).hexdigest()


def run(rust_root, repo, includes, out, tracked):
    lines = ["# Extra cross-checks\n"]

    # 1. migration revisions: every `if version < N` in the Rust store has a Go twin.
    pairs = [("mj-store/src/database/schema.rs", "go/internal/store/database_schema.go"),
             ("mj-store/src/database/legacy_schema.rs", "go/internal/store/database_legacy_schema.go")]
    lines.append("## Store migration revisions (`version < N` guards)\n")
    for rs, go in pairs:
        r, g = migration_versions(os.path.join(rust_root, rs)), migration_versions(os.path.join(repo, go))
        lines.append(f"- {rs}: {len(r)} revisions; {go}: {len(g)}; "
                     f"missing in Go: {sorted(r - g)}; Go only: {sorted(g - r)}")
    lines.append("")

    # 2. include_str!/include_bytes! files: identical bytes somewhere under go/.
    gohash = {}
    for root, dirs, files in os.walk(os.path.join(repo, "go")):
        dirs[:] = [d for d in dirs if d not in ("bin", ".git")]
        for f in files:
            p = os.path.join(root, f)
            if os.path.getsize(p) < 64 * 1024 * 1024:
                gohash.setdefault(sha(p), []).append(os.path.relpath(p, repo))
    lines.append("## include_str!/include_bytes! files in production Rust\n")
    lines.append("| crate | Rust file | included | Go copy |\n|---|---|---|---|")
    missing = []
    seen = set()
    for crate, rel, line, inc in sorted(includes):
        if (rel, inc) in seen:
            continue
        seen.add((rel, inc))
        if os.path.relpath(inc, rust_root) not in tracked or not os.path.isfile(inc):
            lines.append(f"| {crate} | {rel}:{line} | {os.path.relpath(inc, rust_root)} | NOT A FILE |")
            continue
        h = sha(inc)
        copies = gohash.get(h, [])
        lines.append(f"| {crate} | {rel}:{line} | {os.path.relpath(inc, rust_root)} | {', '.join(copies[:2]) or '**none**'} |")
        if not copies:
            missing.append((crate, rel, line, os.path.relpath(inc, rust_root)))
    lines.append("")
    lines.append(f"Included files with no byte-identical Go file: {len(missing)}")
    with open(os.path.join(out, "extras.md"), "w") as fh:
        fh.write("\n".join(lines) + "\n")
    return missing
