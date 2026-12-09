#!/usr/bin/env python3
"""Black-box comparison of two mj (or mj-worker) builds' command-line surface.

Walks the command tree from the reference build's --help output (plus hidden
commands named with --hidden), and runs the same command lines through both
builds without a daemon: help, version and usage errors. Every command line
either prints help/version or fails in the argument parser of the reference
build, so nothing is executed there; each build gets its own scratch HOME,
MJ_CONFIG_DIR and MJ_DATA_DIR in case the other build accepts one.

    cli_surface.py --rust BIN --go BIN --out DIR [--hidden "a b" ...] [--hidden-file FILE]
                   [--extra CASES.json] [--only PREFIX]

`--version` names the build ("mj 3.1.0 (rust)", "mj 3.1.0 (go)"); that word
is the one difference the comparison expects and removes.
"""
from __future__ import annotations

import argparse
import concurrent.futures
import json
import os
import pathlib
import re
import shutil
import signal
import subprocess
import sys

# `mj --version` and `mj-worker --version` name the build that answers.
BUILD_NAME = re.compile(r"^((?:mj|mj-worker) \d+\.\d+\.\d+\S*) \((?:rust|go)\)$", re.M)
DROP = ["MJ_CONFIG_DIR", "MJ_DATA_DIR", "MJ_SESSION_ID", "MJ_SESSION_BASH_ENV", "MJ_INSTANCE", "MJ_NO_SPLASH"]
GUARD = "--zzz-guard"


def environment(root: pathlib.Path) -> dict[str, str]:
    env = {k: v for k, v in os.environ.items() if k not in DROP and not k.startswith("MJ_")}
    home = root / "home"
    for sub in ["home", "config", "data", "cache", "state", "run"]:
        (root / sub).mkdir(parents=True, exist_ok=True)
    env.update(
        HOME=str(home),
        XDG_CONFIG_HOME=str(root / "xdg-config"),
        XDG_DATA_HOME=str(root / "xdg-data"),
        XDG_CACHE_HOME=str(root / "cache"),
        XDG_STATE_HOME=str(root / "state"),
        MJ_CONFIG_DIR=str(root / "config"),
        MJ_DATA_DIR=str(root / "data"),
        LC_ALL="C.UTF-8",
        LANGUAGE="en",
        NO_COLOR="1",
        TERM="dumb",
    )
    env.pop("BASH_ENV", None)
    return env


def run(binary: str, args: list[str], env: dict[str, str], cwd: str, extra_env: dict[str, str] | None = None):
    e = dict(env)
    if extra_env:
        e.update(extra_env)
    try:
        p = subprocess.Popen(
            [binary, *args], stdin=subprocess.DEVNULL, stdout=subprocess.PIPE, stderr=subprocess.PIPE,
            env=e, cwd=cwd, start_new_session=True,
        )
        try:
            out, err = p.communicate(timeout=20)
            return {"code": p.returncode, "stdout": BUILD_NAME.sub(r"\1 (<build>)", out.decode("utf-8", "replace")),
                    "stderr": err.decode("utf-8", "replace")}
        except subprocess.TimeoutExpired:
            os.killpg(p.pid, signal.SIGKILL)
            out, err = p.communicate()
            return {"code": "TIMEOUT", "stdout": out.decode("utf-8", "replace"), "stderr": err.decode("utf-8", "replace")}
    except OSError as error:
        return {"code": f"spawn: {error}", "stdout": "", "stderr": ""}


SECTION = re.compile(r"^([A-Z][A-Za-z ]*):$")
OPTION = re.compile(r"^  (?:(-[A-Za-z0-9])(?:, )?)?\s*(--[a-z0-9][a-z0-9-]*)?(?:[ =](<[^>]+>|\[<?[^\]]+>?\])(\.\.\.)?)?")


def parse_help(text: str):
    """Subcommands, options and the usage line(s) of one clap help page."""
    commands, options, usage, positionals = [], [], [], []
    section = None
    for line in text.splitlines():
        if line.startswith("Usage:"):
            usage.append(line[len("Usage:"):].strip())
            section = "Usage"
            continue
        m = SECTION.match(line)
        if m:
            section = m.group(1)
            continue
        if section == "Usage" and line.startswith("       "):
            usage.append(line.strip())
            continue
        if section == "Commands":
            m = re.match(r"^  ([a-z0-9][a-z0-9-]*)(?:\s|$)", line)
            if m and m.group(1) != "help":
                commands.append(m.group(1))
        elif section == "Arguments":
            m = re.match(r"^  (\[?<[^>]+>\]?(?:\.\.\.)?)", line)
            if m:
                positionals.append(m.group(1))
        elif section and section not in ("Usage", "Commands", "Arguments"):
            if not (line.startswith("  -") or line.startswith("      --")):
                continue
            m = OPTION.match(line)
            if m and (m.group(1) or m.group(2)):
                options.append({"short": m.group(1), "long": m.group(2), "value": m.group(3), "many": bool(m.group(4)), "line": line})
    return commands, options, usage, positionals


def requires_something(usage: list[str]) -> bool:
    """Whether every usage form needs an argument, an option or a subcommand."""
    if not usage:
        return False
    for form in usage:
        depth = 0
        required = False
        for token in re.findall(r"\[|\]|<[^>]*>", form):
            if token == "[":
                depth += 1
            elif token == "]":
                depth -= 1
            elif depth == 0:
                required = True
        if not required:
            return False
    return True


def cases_for(path: list[str], help_text: str):
    commands, options, usage, positionals = parse_help(help_text)
    cases: list[tuple[str, list[str], dict | None]] = []

    def add(label, args, env=None):
        cases.append((label, path + args, env))

    add("help", ["--help"])
    add("help-short", ["-h"])
    if path:
        cases.append(("help-command", ["help", *path], None))
        cases.append(("help-command-then-help", ["help", *path, "--help"], None))
        if commands:
            add("help-as-subcommand", ["help"])
            add("help-as-subcommand-then-unknown", ["help", "zzz-unknown"])
            add("help-of-help", ["help", "help"])
        add("version-on-subcommand", ["--version"])
        add("version-short-on-subcommand", ["-V"])
    else:
        add("version", ["--version"])
        add("version-short", ["-V"])
        add("help-help", ["help", "--help"])
        add("help-help-help", ["help", "help"])
        add("help-unknown", ["help", "zzz-unknown"])
        add("help-and-version", ["--help", "--version"])
        add("version-and-help", ["--version", "--help"])
        add("version-then-unknown", ["--version", "--zzz-unknown"])
        add("empty-arg", [""])
        add("double-dash-only", ["--", GUARD])
        add("single-dash", ["-", GUARD])
    add("unknown-long", ["--zzz-unknown"])
    add("unknown-long-with-value", ["--zzz-unknown=1"])
    add("unknown-short", ["-Z"])
    add("unknown-short-cluster", ["-hZ"])
    add("help-then-unknown", ["--help", "--zzz-unknown"])
    add("unknown-then-help", ["--zzz-unknown", "--help"])
    add("extra-positionals", ["zzz-a", "zzz-b", "zzz-c", "zzz-d", "zzz-e", "zzz-f", GUARD])
    add("one-positional-guarded", ["zzz-a", GUARD])
    if requires_something(usage):
        add("no-arguments", [])
    if commands:
        add("unknown-subcommand", ["zzz-unknown"])
        add("typo-subcommand", [commands[0][:-1]])
        add("help-unknown-subcommand", ["help", "zzz-unknown"])
        add("subcommand-case", [commands[0].upper()])
    seen = set()
    for option in options:
        flag = option["long"] or option["short"]
        if flag in ("--help", "--version", "-h", "-V") or flag in seen:
            continue
        seen.add(flag)
        key = flag.lstrip("-")
        if option["value"]:
            add(f"opt-{key}-missing-value", [flag])
            add(f"opt-{key}-bad-value", [flag, "zzz-bad", GUARD])
            if flag.startswith("--"):
                add(f"opt-{key}-empty-value", [f"{flag}=", GUARD])
                add(f"opt-{key}-equals-bad", [f"{flag}=zzz-bad", GUARD])
            add(f"opt-{key}-repeated", [flag, "zzz-bad", flag, "zzz-bad", GUARD])
            add(f"opt-{key}-negative-value", [flag, "-1", GUARD])
            add(f"opt-{key}-value-then-flag", [flag, "--help"])
            if option["short"] and option["long"]:
                add(f"opt-{key}-short-missing-value", [option["short"]])
                add(f"opt-{key}-short-attached", [option["short"] + "zzz-bad", GUARD])
        else:
            add(f"opt-{key}-repeated", [flag, flag, GUARD])
            add(f"opt-{key}-guarded", [flag, GUARD])
            if flag.startswith("--"):
                add(f"opt-{key}-unexpected-value", [f"{flag}=zzz", GUARD])
        if flag.startswith("--") and len(key) > 3:
            add(f"opt-{key}-typo", [flag[:-1], GUARD])
            add(f"opt-{key}-suffix", ["--" + key + "x", GUARD])
    # A trailing argument that takes hyphenated words swallows the guard, so
    # the command would run: keep only the command lines that cannot.
    if " ".join(path) in SWALLOWS_GUARD:
        cases = [case for case in cases if GUARD not in case[1] and case[0] not in ("no-arguments",) or case[0] == "no-arguments"]
    return cases


SWALLOWS_GUARD = {"daemon-wait-exit", "mcp add", "checkpoint", "close", "cancel-turn", "run", "exec"}


def main():
    ap = argparse.ArgumentParser()
    ap.add_argument("--rust", required=True)
    ap.add_argument("--go", required=True)
    ap.add_argument("--out", required=True)
    ap.add_argument("--hidden", action="append", default=[], help="hidden command path, space separated")
    ap.add_argument("--hidden-file", help="file of hidden command paths, one per line")
    ap.add_argument("--extra", help="JSON file of extra cases: [{label, args, env}]")
    ap.add_argument("--only", help="only command paths starting with this (space separated)")
    ap.add_argument("--jobs", type=int, default=16)
    args = ap.parse_args()
    out = pathlib.Path(args.out)
    if out.exists():
        shutil.rmtree(out)
    out.mkdir(parents=True)
    envs = {name: environment(out / "scratch" / name) for name in ("rust", "go")}
    cwd = out / "scratch" / "cwd"
    cwd.mkdir(parents=True)
    binaries = {"rust": args.rust, "go": args.go}

    # Walk the tree from the reference build, and note where the other build's tree differs.
    paths: list[list[str]] = []
    helps: dict[tuple, str] = {}
    tree_differences = []
    hidden = list(args.hidden)
    if args.hidden_file:
        hidden += [line for line in pathlib.Path(args.hidden_file).read_text().splitlines() if line.strip()]
    queue = [[]] + [h.split() for h in hidden]
    while queue:
        path = queue.pop(0)
        if tuple(path) in helps:
            continue
        r = run(binaries["rust"], path + ["--help"], envs["rust"], str(cwd))
        if r["code"] != 0:
            tree_differences.append(f"rust: {' '.join(path)} --help exited {r['code']}: {r['stderr'][:200]}")
            helps[tuple(path)] = ""
            paths.append(path)
            continue
        helps[tuple(path)] = r["stdout"]
        paths.append(path)
        commands = parse_help(r["stdout"])[0]
        g = run(binaries["go"], path + ["--help"], envs["go"], str(cwd))
        gcommands = parse_help(g["stdout"])[0] if g["code"] == 0 else []
        if gcommands != commands:
            tree_differences.append(f"{' '.join(path) or '(root)'}: subcommands differ: rust {commands} go {gcommands}")
        for c in commands:
            queue.append(path + [c])
        for c in gcommands:
            if c not in commands:
                queue.append(path + [c])

    cases = []
    only = args.only.split() if args.only is not None else None
    for path in paths:
        if only is not None and path[: len(only)] != only:
            continue
        for label, argv, env in cases_for(path, helps[tuple(path)]):
            cases.append((" ".join(path) or "(root)", label, argv, env))
    if args.extra:
        for extra in json.loads(pathlib.Path(args.extra).read_text()):
            cases.append(("(extra)", extra["label"], extra["args"], extra.get("env")))

    def one(case):
        group, label, argv, env = case
        return case, {name: run(binaries[name], argv, envs[name], str(cwd), env) for name in ("rust", "go")}

    differences = []
    with concurrent.futures.ThreadPoolExecutor(args.jobs) as pool:
        results = list(pool.map(one, cases))
    summary = []
    for (group, label, argv, env), result in results:
        r, g = result["rust"], result["go"]
        same = r == g
        record = {"group": group, "label": label, "args": argv, "env": env, "same": same, "rust": r, "go": g}
        summary.append(record)
        if not same:
            differences.append(record)
    (out / "results.json").write_text(json.dumps(summary, indent=1))
    lines = [f"cases: {len(summary)}  command paths: {len(paths)}  differing: {len(differences)}", ""]
    lines += ["TREE: " + d for d in tree_differences]
    for d in differences:
        lines.append("=" * 100)
        shown = " ".join(repr(a) if (not a or " " in a) else a for a in d["args"])
        lines.append(f"mj {shown}   [{d['label']}]" + (f" env={d['env']}" if d["env"] else ""))
        for field in ("code", "stdout", "stderr"):
            if d["rust"][field] != d["go"][field]:
                lines.append(f"--- {field} rust")
                lines.append(str(d["rust"][field]).rstrip("\n"))
                lines.append(f"+++ {field} go")
                lines.append(str(d["go"][field]).rstrip("\n"))
    (out / "differences.txt").write_text("\n".join(lines) + "\n")
    print(lines[0])
    for d in tree_differences:
        print("TREE:", d)
    by_label: dict[str, int] = {}
    for d in differences:
        key = re.sub(r"^opt-.*-(missing-value|bad-value|empty-value|equals-bad|repeated|negative-value|value-then-flag|short-missing-value|short-attached|guarded|unexpected-value|typo|suffix)$", r"opt-*-\1", d["label"])
        by_label[key] = by_label.get(key, 0) + 1
    for key, count in sorted(by_label.items(), key=lambda kv: -kv[1]):
        print(f"  {count:5d}  {key}")
    # Anything left running from the scratch directories is a command that was not refused.
    leftovers = subprocess.run(["ps", "-eo", "pid,args"], capture_output=True, text=True).stdout
    for line in leftovers.splitlines():
        if str(out / "scratch") in line and "cli_surface.py" not in line:
            print("LEFTOVER PROCESS:", line.strip())
    for name in ("rust", "go"):
        for sub in ("data", "config"):
            root = out / "scratch" / name / sub
            files = sorted(str(p.relative_to(root)) for p in root.rglob("*"))
            if files:
                print(f"{name} {sub} dir is not empty: {files[:20]}")
    sys.exit(1 if differences or tree_differences else 0)


if __name__ == "__main__":
    main()
