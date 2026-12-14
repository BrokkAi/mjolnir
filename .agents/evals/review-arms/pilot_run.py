"""Run a frozen RQL census pilot matrix, one admitted diff at a time."""
import argparse
import concurrent.futures
from contextlib import nullcontext
import fcntl
import hashlib
import json
import os
from pathlib import Path
import re
import shutil
import subprocess
import sys
import threading
import tempfile
import tomllib

import brief_driver
import driver
from pilot_lock import pilot_lock
import pilot_review

PILOT = Path(__file__).resolve().parent / "brief/rql-census/pilot"
DEFAULT_ROOT = Path("/mnt/optane/review-arms-pilot")
BUNDLES = {"mjolnir": "mjolnir", "bifrost-dev": "bifrost-history"}
WRITER_ARMS = ("G", "R", "R-loc")
ARMS = ("N", *WRITER_ARMS, "G-real", "R-real")
TOOL_ARMS = ("R", "R-loc")
REAL_ARM = "R-real"
REAL_CONTROL = "G-real"
ALL_WRITER_ARMS = (*WRITER_ARMS, REAL_CONTROL, REAL_ARM)
BIFROST_TOOLS = frozenset("query_code query_code_diagnostics flow_query analyze_diff blast_radius search_symbols get_symbol_locations get_symbol_sources get_summaries scan_usages_by_location get_declarations_by_location get_definitions_by_location get_type_by_location usage_graph get_symbol_ancestors list_function_sources".split())
# The one sentence of brief/WRITER.md that tells a writer how to read the change. A writer's
# diff-reading configuration replaces it; the default keeps the prompt byte-identical.
WRITER_DIFF_SENTENCE = "Read the change with\n`git diff {base} HEAD` and read the rest of the repository as you need."
# Hundredths of a percentage point. Registered lean-pilot Sol/Terra rates.
COST = {"writer": 43, "reviewer": driver.PILOT_TERRA_QUOTA_COST}


def digest(data):
    return hashlib.sha256(data).hexdigest()



def bifrost_catalog_digest(data):
    tools = data.get("result", {}).get("tools", [])
    selected = [tool for tool in tools if tool.get("name") in BIFROST_TOOLS]
    if len(selected) != len(BIFROST_TOOLS) or {tool["name"] for tool in selected} != BIFROST_TOOLS:
        raise ValueError("Bifrost catalog does not contain the exact admitted tools")
    return digest(json.dumps(sorted(selected, key=lambda tool: tool["name"]),
                             sort_keys=True, separators=(",", ":")).encode())

def bifrost_catalog_hash(path):
    return bifrost_catalog_digest(json.loads(path.read_text()))


def read_json(path):
    return json.loads(path.read_text())


def job_path(root, job):
    cell = root / "runs" / job["diff"] / job["arm"] / f"r{job['replicate']}"
    return cell / "writer" if job["kind"] == "writer" else cell / "reviewers" / str(job["slot"])


def load_manifest(raw):
    manifest = json.loads(raw)
    if manifest["version"] != 1 or manifest["page_rows"] != 50:
        raise ValueError("expected pilot manifest version 1 with 50 rows per page")
    expected = {}
    diffs = set()
    for diff in manifest["diffs"]:
        key = diff["key"]
        if (diff["repo"] not in BUNDLES or not re.fullmatch(r"[a-zA-Z0-9][a-zA-Z0-9._-]*", diff["id"])
                or key != f"{diff['repo']}/{diff['id']}" or key in diffs
                or any(not re.fullmatch(r"[0-9a-f]{40}", diff[field]) for field in ("intro", "base"))):
            raise ValueError(f"invalid or repeated pilot diff {key!r}")
        diffs.add(key)
        reps = diff["replicates"]
        if set(reps) not in (set(WRITER_ARMS), {REAL_ARM}, {REAL_CONTROL, REAL_ARM}) or any(type(n) is not int or n not in (1, 2) for n in reps.values()):
            raise ValueError(f"invalid replicates for {key}")
        if "R-loc" in reps and reps["R-loc"] != 1:
            raise ValueError(f"expected one R-loc replicate for {key}")
        if REAL_ARM in reps and not re.fullmatch(r"[0-9a-f]{40}", diff.get("fix", "")):
            raise ValueError(f"missing fix commit for {key}")
        for arm, count in {"N": 1, **reps}.items():
            for rep in range(1, count + 1):
                members = [("reviewer", 1), ("reviewer", 2)]
                if arm != "N":
                    members.append(("writer", None))
                for kind, slot in members:
                    suffix = "writer" if slot is None else f"reviewer-{slot}"
                    job = f"{key}/{arm}/r{rep}/{suffix}"
                    expected[job] = dict(job=job, diff=key, arm=arm, replicate=rep, kind=kind, slot=slot)
    # One run serves one tool endpoint: the RQL mock or Bifrost, never both.
    arms = {arm for diff in manifest["diffs"] for arm in diff["replicates"]}
    if arms & {REAL_ARM, REAL_CONTROL} and arms & set(WRITER_ARMS):
        raise ValueError("a pilot manifest cannot mix R-real with the RQL mock arms")
    for job in manifest["jobs"]:
        key = job["job"]
        identity = expected.pop(key, None)
        if identity is None or any(job.get(field) != value for field, value in identity.items()):
            raise ValueError(f"unexpected or repeated pilot job {key!r}")
    if expected:
        raise ValueError(f"missing pilot job {next(iter(expected))}")
    return manifest


def admission(profile, jobs, quota=driver.quota_hold):
    return driver.pilot_weekly_hold(profile, cost=sum(COST[job["kind"]] for job in jobs), quota=quota)


def retained_attempts(root, job):
    path = job_path(root, job)
    attempts = sorted(path.parent.glob(f"{path.name}.superseded-*")) + [path]
    receipts = []
    for attempt in attempts:
        receipt = attempt / "failed.json"
        if receipt.exists():
            failure = read_json(receipt)
            if "retained_session" in failure:
                receipts.append({"receipt": str(receipt), **failure})
    return receipts


def run_matrix(root, diff_jobs, profile, complete, execute, quota=driver.quota_hold, *, concurrency=1):
    """A persisted admission owns the next slot until all its selected jobs validate."""
    if concurrency < 1:
        raise ValueError("concurrency must be at least 1")
    active = root / "active-diff.json"
    if active.exists():
        previous = read_json(active)
        key = previous["diff"]
        selected = {job["job"] for job in diff_jobs.get(key, [])}
        if not set(previous["jobs"]) <= selected:
            raise RuntimeError(f"{key} was interrupted. Resume with its admitted jobs before selecting another diff")
        diff_jobs = {key: diff_jobs[key], **{k: v for k, v in diff_jobs.items() if k != key}}

    for key, jobs in diff_jobs.items():
        pending = [job for job in jobs if not complete(job)]
        if pending:
            if hold := admission(profile, pending, quota):
                print(json.dumps({"diff": key, "state": "held", "reason": hold}), flush=True)
                return 1
            driver.save(active, {"diff": key, "jobs": [job["job"] for job in jobs]})
            ordered = sorted(jobs, key=lambda job: job["kind"] != "writer")
            phases = (
                [job for job in ordered if job["kind"] == "writer"],
                [job for job in ordered if job["kind"] != "writer"],
            )
            retried = set()
            halted = False
            error = None

            def handle_outcome(job, state, retry_queue):
                nonlocal halted, error
                print(json.dumps({"job": job["job"], "state": state}), flush=True)
                if job["job"] in retried:
                    print(json.dumps({"job": job["job"], "retained_attempts": retained_attempts(root, job)}),
                          flush=True)
                if state == "retained-failure" and job["job"] not in retried:
                    if halted:
                        return
                    remaining = [member for member in jobs if not complete(member)]
                    if hold := admission(profile, remaining, quota):
                        print(json.dumps({"diff": key, "state": "held", "reason": hold,
                                          "retained_attempts": retained_attempts(root, job)}), flush=True)
                        halted = True
                        return
                    retried.add(job["job"])
                    retry_queue.insert(0, job)
                    return
                if state != "done":
                    halted = True
                    return
                if not complete(job):
                    halted = True
                    if error is None:
                        error = RuntimeError(f"{job['job']} completed without valid artifacts")

            def peek_next(phase_jobs, retry_queue, active_ids):
                while retry_queue and (retry_queue[0]["job"] in active_ids or complete(retry_queue[0])):
                    retry_queue.pop(0)
                if retry_queue:
                    return retry_queue[0], True
                for candidate in phase_jobs:
                    if candidate["job"] not in active_ids and not complete(candidate):
                        return candidate, False
                return None, False

            # Finish all writers before admitting any reviewer (PLAN-rql-census.md).
            for phase_jobs in phases:
                if halted or not phase_jobs:
                    break
                retry_queue = []
                if concurrency == 1:
                    while not halted:
                        next_job, from_retry = peek_next(phase_jobs, retry_queue, set())
                        if next_job is None:
                            break
                        if from_retry:
                            retry_queue.pop(0)
                        handle_outcome(next_job, execute(next_job), retry_queue)
                    continue
                in_flight = {}
                with concurrent.futures.ThreadPoolExecutor(max_workers=concurrency) as pool:
                    try:
                        while True:
                            # Drain every already-finished future before refilling slots so a peer
                            # interruption or exception halts submission before spending more quota.
                            while ready_done := [future for future in list(in_flight) if future.done()]:
                                for future in ready_done:
                                    job = in_flight.pop(future)
                                    try:
                                        state = future.result()
                                    except Exception as exc:
                                        halted = True
                                        if error is None:
                                            error = exc
                                        continue
                                    handle_outcome(job, state, retry_queue)
                            if not halted:
                                while len(in_flight) < concurrency:
                                    if any(future.done() for future in in_flight):
                                        break
                                    active_ids = {member["job"] for member in in_flight.values()}
                                    next_job, from_retry = peek_next(phase_jobs, retry_queue, active_ids)
                                    if next_job is None or any(future.done() for future in in_flight):
                                        break
                                    if from_retry:
                                        retry_queue.pop(0)
                                    in_flight[pool.submit(execute, next_job)] = next_job
                            if not in_flight:
                                break
                            concurrent.futures.wait(in_flight, return_when=concurrent.futures.FIRST_COMPLETED)
                    except KeyboardInterrupt:
                        # Keep pilot locks held and daemon up until active worker threads drain.
                        for future in in_flight:
                            future.cancel()
                        raise
            if error is not None:
                raise error
            if halted:
                return 1
        active.unlink(missing_ok=True)
    return 0


def codex_config(profile):
    home = Path(profile["home"]).expanduser()
    base = home / "config.toml"
    result = tomllib.loads(base.read_text()) if base.exists() else {}
    if overlay := profile.get("codex_profile"):
        overrides = tomllib.loads((home / f"{overlay}.config.toml").read_text())
        servers = {**result.get("mcp_servers", {}), **overrides.get("mcp_servers", {})}
        result.update(overrides)
        result["mcp_servers"] = servers
    return result


def rql_servers(config):
    return [name for name, entry in config.get("mcp_servers", {}).items()
            if entry.get("enabled", True)
            and ("rql" in name.lower() or "rql_query" in json.dumps(entry))]


def preflight(config, profile, *, server="rql"):
    codex = {name: spec for name, spec in config["profiles"].items() if spec["kind"] == "codex"}
    if set(codex) != {profile} or not codex[profile].get("enabled", True):
        raise ValueError("the private instance needs exactly one Codex profile, the enabled allotted login")
    configured = codex_config(codex[profile])
    if server == "rql":
        matching = rql_servers(configured)
    else:
        matching = [name for name, entry in configured.get("mcp_servers", {}).items()
                    if entry.get("enabled", True) and ("rql" in name.lower() or "bifrost" in name.lower())]
    if not codex[profile].get("codex_profile") or matching != [server]:
        raise ValueError(f"{profile}: configure the private instance profile with the {server} MCP overlay")
    target = config["targets"]["podman"]
    image = target["image"]
    if not re.fullmatch(r"(?:sha256:)?[0-9a-f]{64}", image) or target.get("pull_policy") != "never":
        raise ValueError("the private instance's podman target must pin an image ID with pull_policy = 'never'")
    return driver.image_digest(image)


def select_jobs(manifest, diff=None, arms=None, replicate=None, writers_only=False):
    groups = {row["key"]: [] for row in manifest["diffs"] if not diff or diff == row["key"]}
    for job in manifest["jobs"]:
        if (job["diff"] in groups and (not arms or job["arm"] in arms)
                and (replicate is None or replicate == job["replicate"])
                and (not writers_only or job["kind"] == "writer")):
            groups[job["diff"]].append(job)
    return {key: jobs for key, jobs in groups.items() if jobs}


def require_fidelity(root, raw, manifest, groups):
    uses_rql = any(tool_arm(job) in TOOL_ARMS for jobs in groups.values() for job in jobs)
    path = root / "fidelity/gate-report.json"
    if not uses_rql and not path.exists():
        return
    try:
        report = read_json(path)
        pooled = report["prescience_pooled"]
        if pooled["pass"] is not True:
            detail = pooled.get("reason", "recall gap exceeds the registered bar")
            raise ValueError(f"pooled prescience failed and blocks the pilot: {detail}")
        if not uses_rql:
            return
        steps = manifest.get("served_steps")
        if not isinstance(steps, list) or not all(isinstance(step, str) for step in steps):
            raise ValueError("R and R-loc require a manifest with served_steps")
        from rql_mock.engine import load_engine
        identity = load_engine().identity
        if (report["manifest_sha256"] != digest(raw)
                or report["manifest_sha256"] != identity["manifest_sha256"]
                or report["engine_inputs_sha256"] != identity["engine_inputs_sha256"]
                or report["served_steps"] != steps):
            raise ValueError("report is for another manifest, engine identity, or step list")
        evidence = report["steps"]
        if not isinstance(evidence, dict):
            raise ValueError("report has no per-step evidence")
        failed = [step for step in steps if evidence.get(step, {}).get("pass") is not True]
        if failed:
            raise ValueError(f"no passing result for {', '.join(failed)}")
        return identity
    except (OSError, ValueError, KeyError, TypeError, AttributeError) as error:
        reason = "R and R-loc require a passing fidelity gate" if uses_rql else "pilot fidelity gate blocked launch"
        raise ValueError(f"{reason} at {path}: {error}") from error


def repository(config, row, args):
    repo = row["repo"]
    bundle = BUNDLES[repo]
    spec = config["bundles"][bundle]
    primary = next(r for r in spec["repositories"] if r["id"] == spec["primary_repo"])
    driver.BUNDLE, driver.REPO_DIR = bundle, primary["destination"]
    driver.REPO = args.mjolnir_clone if repo == "mjolnir" else args.bifrost_clone


def served_menu(semantics, served_steps):
    if not served_steps:
        return "The pilot serves the documented steps above."
    header = "## Common answer rules"
    parts = re.split(r"(?m)^## `([a-z][a-z0-9-]*)`\s*$", semantics)
    sections = dict(zip(parts[1::2], parts[2::2], strict=True))
    if header not in parts[0] or any(step not in sections for step in served_steps):
        raise ValueError("frozen menu semantics do not cover the manifest's served steps")
    common = parts[0][parts[0].index(header):].strip()
    common = common.replace("used by the three steps", "used by the added steps")
    return "\n\n".join([common] + [f"## `{step}`\n\n{sections[step].strip()}" for step in served_steps])


def prompt_set(reference, steps, served_steps=()):
    base = (driver.SCRIPTS / "brief/WRITER.md").read_text()
    grep = base + "\n" + (PILOT / "writer-grep.md").read_text()
    if served_steps and steps is None:
        raise ValueError("the writer reference requires the frozen served-step semantics")
    menu = served_menu(steps, served_steps)
    reference_block = f"\n\n### Documented RQL reference\n\n{reference}\n\n### Additional menu steps\n\n{menu}"
    prompts = {"G": grep + "\nYou have no query tool." + reference_block}
    if steps is not None:
        # Put the tool exception inside the existing rule too, so the directions agree.
        with_tool = grep.replace("use the\n  network", "use the\n  network except through the `rql_query` tool")
        tool = (PILOT / "writer-rql.md").read_text()
        prompts.update(dict.fromkeys(TOOL_ARMS, with_tool + "\n" + tool.rstrip() + reference_block))
    with_bifrost = grep.replace("use the\n  network", "use the\n  network except through the `bifrost` tools")
    prompts[REAL_ARM] = with_bifrost + "\n" + (PILOT / "writer-bifrost.md").read_text().rstrip()
    prompts[REAL_CONTROL] = grep + "\n" + (PILOT / "writer-greal.md").read_text().rstrip()
    return prompts


def result_record(path, kind):
    name, key = ("brief.md", "brief_sha256") if kind == "writer" else ("output.md", "output_sha256")
    try:
        done = read_json(path / "done.json")
        data = (path / name).read_bytes()
        if (done["session_id"] and data.strip() and digest(data) == done[key]
                and digest((path / "prompt.txt").read_bytes()) == done["inputs"]["prompt_sha256"]
                and read_json(path / "audit.json")["passed"] is True
                and driver.valid_usage(path / "usage.json")):
            return done
    except (OSError, ValueError, KeyError, TypeError):
        pass
    return None


def archive(path):
    index = 1
    while (retired := path.with_name(f"{path.name}.superseded-{index}")).exists():
        index += 1
    path.rename(retired)


def tool_arm(job):
    return job["arm"] if job["kind"] == "writer" and job["arm"] in (*TOOL_ARMS, REAL_ARM) else "none"


def expected_tools(arm):
    return [] if arm == "none" else sorted(BIFROST_TOOLS) if arm == REAL_ARM else ["rql_query"]



def real_assignment(args, diff):
    from rql_real import seal
    from rql_real.protocol import mcp_preflight
    from rql_real.bifrost import host_settings, launch
    mirror = (args.mjolnir_clone if diff["repo"] == "mjolnir" else args.bifrost_clone).resolve()
    root = args.run_root / "sealed" / diff["repo"] / diff["id"]
    cache = args.run_root / "cache" / diff["repo"]
    bifrost_environment = host_settings()
    root.parent.mkdir(parents=True, exist_ok=True)
    with root.with_name(root.name + ".lock").open("a") as lock:
        fcntl.flock(lock, fcntl.LOCK_EX)
        prefix = root.name + ".sealing-"
        for stale in root.parent.glob(prefix + "*"):
            if stale.is_symlink() or not stale.is_dir():
                raise ValueError(f"unexpected sealing path: {stale}")
            shutil.rmtree(stale)
        if root.exists():
            tree = seal.validate(mirror, root, diff["intro"], diff["fix"])
        else:
            with tempfile.TemporaryDirectory(prefix=prefix, dir=root.parent) as temp:
                staged = Path(temp) / "tree"
                tree = seal.seal(mirror, staged, diff["intro"], diff["fix"], args.bifrost_binary, cache,
                                 settings=bifrost_environment, prewarm_before_return=False)
                staged.rename(root)
        # Only a matching sibling marker makes a published checkout ready.
        # Prewarm at the final path: Bifrost keys workspace cache entries by it.
        marker = root.with_name(root.name + ".ready")
        settings_hash = digest(json.dumps(bifrost_environment, sort_keys=True, separators=(",", ":")).encode())
        expected = {"tree": tree, "settings_sha256": settings_hash,
                    "binary_sha256": digest(args.bifrost_binary.read_bytes()),
                    "root": str(root.resolve()), "cache": str(cache.resolve()), "base": diff.get("base"), "prewarm_version": 2}
        if marker.is_symlink():
            raise ValueError(f"unexpected sealing marker: {marker}")
        try:
            ready = read_json(marker) == expected and cache.is_dir()
        except (FileNotFoundError, ValueError):
            ready = False
        if not ready:
            marker.unlink(missing_ok=True)
            seal.prewarm(root, diff["intro"], args.bifrost_binary, cache, base=diff.get("base"), settings=bifrost_environment)
            driver.save(marker, expected)
        process = launch(args.bifrost_binary, ["--root", str(root), "--mcp", "extended|symbol|diff"],
                         cache, bifrost_environment, "300", stdin=subprocess.PIPE, stdout=subprocess.PIPE)
        replies = mcp_preflight(process=process)
        catalog = {"result": replies[2]}
        if bifrost_catalog_digest(catalog) != bifrost_catalog_hash(args.bifrost_catalog):
            raise ValueError("Bifrost live catalog differs from frozen catalog")
    return {"root": str(root), "cache": str(cache), "binary": str(args.bifrost_binary),
            "binary_sha256": digest(args.bifrost_binary.read_bytes()), "binary_version": args.bifrost_version,
            "sealed_tree_sha": tree, "bifrost_environment": bifrost_environment}

def publish_tool_assignment(path, args, job, diff, sid, *, engine_identity):
    marker = path / "tool-endpoint.json"
    arm = tool_arm(job)
    if arm in TOOL_ARMS and not engine_identity:
        raise ValueError("an RQL writer assignment requires an admitted engine identity")
    if not marker.exists():
        assignment = path / "tool-assignment.json"
        record = {"session_id": sid, "arm": arm, "manifest": str(args.manifest)}
        if arm != "none":
            endpoint = "bifrost" if arm == REAL_ARM else "rql"
            installer = args.bifrost_hook if endpoint == "bifrost" else args.rql_hook
            env_names = ("RQL_TRANSPORT_CONFIG", "RQL_AUTHORIZED_KEYS", "RQL_PILOT_CONFIG")
            record["revocation"] = {"endpoint": endpoint, "installer": str(Path(installer).resolve()),
                                    "environment": {name: str(Path(os.environ[name]).resolve())
                                                    for name in env_names if name in os.environ}}
            log = path / f"queries-{sid}.jsonl"
            if arm == REAL_ARM:
                inputs_path = path / "inputs.json"
                identity = real_assignment(args, diff)
                if inputs_path.exists():
                    admitted = read_json(inputs_path)
                    if any(admitted.get(key, {} if key == "bifrost_environment" else None) != value
                           for key, value in identity.items()):
                        raise ValueError("Bifrost identity or host settings changed after writer admission")
                record.update(diff=job["diff"], intro=diff["intro"], base=diff["base"], log=str(log), **identity)
            else:
                record.update(diff=job["diff"], intro=diff["intro"], log=str(log), **engine_identity)
        driver.save(assignment, record)
        # The installer binds the credential to this session and publishes it
        # only after the host assignment is ready. It must be idempotent.
        check = subprocess.run([str(args.bifrost_hook if getattr(args, "real_mode", False) else args.rql_hook), str(assignment)], check=True, stdout=subprocess.PIPE)
        listed = json.loads(check.stdout)
        if arm != "none":
            log.touch(exist_ok=True)
        driver.save(marker, listed)


class Pilot:
    def __init__(self, args, config, manifest, raw, image, reference, steps, *, engine_identity=None,
                 writer_diff_reading=pilot_review.TREES_AND_DIFFSTAT, reviewer_diff_reading=pilot_review.TREES_AND_DIFFSTAT):
        self.args, self.config = args, config
        self.diff_reading = {"writer": writer_diff_reading, "reviewer": reviewer_diff_reading}
        if not set(self.diff_reading.values()) <= set(pilot_review.DIFF_READINGS):
            raise ValueError(f"unknown diff reading {self.diff_reading}")
        self.engine_identity = engine_identity
        self.frozen_inputs = manifest["inputs"]
        self.real_mode = any(REAL_ARM in row["replicates"] for row in manifest["diffs"])
        self.diffs = {row["key"]: row for row in manifest["diffs"]}
        self.writer_model = tuple(manifest["models"]["writer"].rsplit("/", 1))
        self.reviewer_model = tuple(manifest["models"]["reviewer"].rsplit("/", 1))
        self.common = {"manifest_sha256": digest(raw), "image_digest": image,
                       "rql_reference_sha256": digest(reference),
                       "menu_steps_sha256": digest(steps) if steps is not None else None}
        self.prompts = prompt_set(reference.decode(), steps.decode() if steps is not None else None,
                                  manifest.get("served_steps", []))
        self.rubric = pilot_review.RUBRIC_PATH.read_bytes()
        self.gold = (driver.SCRIPTS / "brief/rql-census/menu-steps-cases.md").read_text().strip()
        self.bug_ids = {row["id"].casefold() for row in manifest["diffs"]}
        self.gate = threading.Semaphore(1)
        self._lock = threading.RLock()
        self.messages = {}
        self.captures = {}
        self.reads = {}
        self.attested = set()

    def diff_reading_inputs(self, kind, row, bug):
        """Prompt reads for `kind` and the inputs that bind its configuration.

        The default configuration adds no diff-reading input.
        """
        if self.diff_reading[kind] == pilot_review.TREES_AND_DIFFSTAT:
            return None, {}
        if row["key"] not in self.captures:
            self.captures[row["key"]] = pilot_review.capture(bug)
        if row["key"] not in self.reads:
            self.reads[row["key"]] = pilot_review.plan_reads(pilot_review.file_diffs(*self.captures[row["key"]][:2]))
        text = "\n".join([str(pilot_review.READ_BYTES), pilot_review.DIFF_READING_TEXT, WRITER_DIFF_SENTENCE,
                          *pilot_review.PATCH_FLAGS])
        return self.reads[row["key"]], {f"{kind}_diff_reading": self.diff_reading[kind],
                                        f"{kind}_diff_reading_sha256": digest(text.encode())}

    def _state_lock(self):
        return self._lock if hasattr(self, "_lock") else nullcontext()

    def render(self, job):
        with self._state_lock():
            row = self.diffs[job["diff"]]
            repository(self.config, row, self.args)
            bug = {"id": row["id"], "intro_commit": row["intro"], "base_commit": row["base"]}
            params = {"path": job_path(self.args.run_root, job), "bug": bug, "profile": self.args.profile}
            inputs = dict(self.common, rql_tools=expected_tools(tool_arm(job)))
            if self.real_mode:
                inputs["mcp_server"] = "bifrost"
                if job["kind"] == "writer" and job["arm"] == REAL_CONTROL:
                    control_hash = digest((PILOT / "writer-greal.md").read_bytes())
                    if self.frozen_inputs.get("greal_addendum_sha256") != control_hash:
                        raise ValueError("G-real frozen addendum changed before writer admission")
                    inputs["greal_addendum_sha256"] = control_hash
            if tool_arm(job) in TOOL_ARMS:
                if not self.engine_identity:
                    raise ValueError("an RQL writer requires an admitted engine identity")
                inputs.update(self.engine_identity)
            if tool_arm(job) == REAL_ARM:
                identity = real_assignment(self.args, row)
                frozen = {"bifrost_binary_sha256": identity["binary_sha256"],
                          "bifrost_version": identity["binary_version"],
                          "bifrost_catalog_sha256": bifrost_catalog_hash(self.args.bifrost_catalog),
                          "bifrost_addendum_sha256": digest((PILOT / "writer-bifrost.md").read_bytes()),
                          "greal_addendum_sha256": digest((PILOT / "writer-greal.md").read_bytes())}
                if any(self.frozen_inputs.get(key) != value for key, value in frozen.items()):
                    raise ValueError("R-real frozen inputs changed before writer admission")
                inputs.update(identity, **frozen)
            if job["kind"] == "writer":
                if row["key"] not in self.messages:
                    self.messages[row["key"]] = driver.commit_message(bug)
                # Replacing both placeholders in one pass leaves source text and
                # RQL reference examples untouched.
                replacements = {"base": row["base"], "message": self.messages[row["key"]]}

                def fill(text):
                    return re.sub(r"\{(base|message)\}", lambda m: replacements[m[1]], text)

                reads, reading = self.diff_reading_inputs("writer", row, bug)
                inputs.update(reading)
                if reads is None:
                    prompt = fill(self.prompts[job["arm"]])
                else:
                    head, found, tail = self.prompts[job["arm"]].partition(WRITER_DIFF_SENTENCE)
                    if not found or WRITER_DIFF_SENTENCE in tail:
                        raise ValueError(f"{job['job']}: the writer prompt must name its diff read exactly once")
                    trees = self.captures[row["key"]][:2]
                    block = ("Read the change with the reads below.\n\n" + pilot_review.reads_text(*trees, reads)
                             + "\n\nRead the rest of the repository as you need.")
                    prompt = fill(head) + block + fill(tail)
            else:
                brief = None
                if job["arm"] != "N":
                    writer = dict(job, kind="writer", job=f"{job['diff']}/{job['arm']}/r{job['replicate']}/writer")
                    accepted = self.complete(writer)
                    if not accepted:
                        return None
                    brief = (job_path(self.args.run_root, writer) / "brief.md").read_text()
                    inputs.update(brief_sha256=accepted["brief_sha256"], writer_session_id=accepted["session_id"])
                if row["key"] not in self.captures:
                    self.captures[row["key"]] = pilot_review.capture(bug)
                task = driver.context_text(bug)
                reads, reading = self.diff_reading_inputs("reviewer", row, bug)
                inputs.update(reading)
                prompt = pilot_review.prompt_with_rubric(self.rubric, self.captures[row["key"]], task, brief,
                                                         reads=reads)
                inputs.update(review_rubric_sha256=digest(self.rubric),
                              review_template_sha256=digest((pilot_review.TEMPLATE if reads is None
                                                             else pilot_review.STAGE2A_TEMPLATE).encode()))
            if self.gold and self.gold in prompt:
                raise ValueError(f"{job['job']}: prompt contains the private menu-step cases")
            if any(bug_id in prompt.casefold() for bug_id in self.bug_ids):
                raise ValueError(f"{job['job']}: prompt contains a pilot bug id")
            inputs["prompt_sha256"] = digest(prompt.encode())
            return dict(params, inputs=inputs, prompt=prompt)

    def complete(self, job):
        path = job_path(self.args.run_root, job)
        record = result_record(path, job["kind"])
        if not record:
            return None
        params = self.render(job)
        if params is not None and params["inputs"] == record.get("inputs"):
            if tool_arm(job) != "none" and not (path / f"queries-{record['session_id']}.jsonl").is_file():
                return None
            try:
                proof = (path / "mcp-reconnect-result.json").read_bytes()
                data = json.loads(proof)
                if (digest(proof) != record.get("mcp_reconnect_sha256") or data["passed"] is not True
                        or data["session_id"] != record["session_id"]
                        or data["expected_tools"] != expected_tools(tool_arm(job))):
                    return None
            except (OSError, ValueError, KeyError, TypeError):
                return None
            return record
        return None

    def revoke_assignment(self, path, sid, *, pending=None):
        assignment = path / "tool-assignment.json"
        if not assignment.exists():
            return
        record = read_json(assignment)
        if record["session_id"] != sid:
            raise ValueError("the assignment does not belong to the recorded launch")
        if record["arm"] == "none":
            return
        if pending is None and (path / "pending-revoke.json").exists():
            pending = read_json(path / "pending-revoke.json")
        if pending is not None and pending.get("session_id") != sid:
            raise ValueError("the pending revocation belongs to another session")
        if pending and ("installer" in pending or "endpoint" in pending):
            endpoint = pending["endpoint"]
            expected = "bifrost" if record["arm"] == REAL_ARM else "rql"
            installer = Path(pending["installer"])
            if endpoint != expected or not installer.is_absolute():
                raise ValueError("pending revocation has an invalid endpoint or installer")
            env_names = ("RQL_TRANSPORT_CONFIG", "RQL_AUTHORIZED_KEYS", "RQL_PILOT_CONFIG")
            saved = pending.get("environment")
            env = None
            if saved is not None:
                if (not isinstance(saved, dict) or any(name not in env_names or not isinstance(value, str)
                                                       for name, value in saved.items())):
                    raise ValueError("pending revocation has invalid transport settings")
                env = {key: value for key, value in os.environ.items() if key not in env_names}
                env.update(saved)
        else:
            # Legacy entries have no installer; retain their original current-run behavior.
            installer = self.args.bifrost_hook if getattr(self, "real_mode", False) else self.args.rql_hook
            env = None
        subprocess.run([str(installer), "--revoke", str(assignment)], check=True,
                       stdout=subprocess.PIPE, env=env)

    def retry_pending_revoke(self, marker):
        if not marker.exists():
            return
        try:
            pending = read_json(marker)
            self.revoke_assignment(marker.parent, pending["session_id"], pending=pending)
            marker.unlink()
        except (OSError, ValueError, KeyError, TypeError, subprocess.SubprocessError) as error:
            print(f"RQL assignment revocation still pending at {marker}: {error}", file=sys.stderr, flush=True)

    def retry_pending_revokes(self):
        for marker in sorted(self.args.run_root.glob("runs/*/*/*/r*/writer/pending-revoke.json")):
            self.retry_pending_revoke(marker)

    def execute(self, job):
        params = self.render(job)
        if params is None:
            raise RuntimeError(f"{job['job']} requires an accepted brief")
        path = params["path"]
        launch = path / "launch.json"
        failure = path / "failed.json"

        def hold_for_input(sid, error):
            driver.retain_pilot_session(path, sid, str(error), status="input_required",
                                        pending_elicitations=error.questions, command_id=error.command)
            return f"interrupted: {sid} {error}"

        if failure.exists() and (pending := read_json(failure)).get("status") == "input_required":
            if not launch.exists():
                return f"needs-recovery: missing launch for {pending['retained_session']} ({pending['reason']})"
            sid = read_json(launch)["session_id"]
            try:
                brief_driver.resume_input_required(path, sid, pending)
            except brief_driver.WriterNeedsInput as error:
                return hold_for_input(sid, error)
            except brief_driver.WriterTurnFailed as error:
                if job["kind"] != "writer":
                    return driver.retain_pilot_session(path, sid, str(error))
                try:
                    state = brief_driver.retain_pilot_writer_failure(params, sid, error)
                except (OSError, ValueError, KeyError, TypeError, RuntimeError, subprocess.SubprocessError) as capture:
                    return f"interrupted: {sid} could not capture the failed writer ({capture})"
                return brief_driver.interrupt_on_rql_quota(params, sid) or state
            except (OSError, ValueError, KeyError, TypeError, RuntimeError, subprocess.SubprocessError) as error:
                return f"interrupted: {sid} {pending['reason']} ({error})"
            else:
                failure.unlink()

        if failure.exists() and job["kind"] == "writer" and launch.exists():
            # A retained attempt made by an earlier build may lack the status.
            if read_json(failure).get("status") != "quota_hold":
                brief_driver.interrupt_on_rql_quota(params, read_json(launch)["session_id"])
        if failure.exists() and read_json(failure).get("status") == "quota_hold":
            from rql_mock.engine import LaunchHeld, load_engine
            try:
                engine = load_engine()
                if engine.identity != self.engine_identity:
                    raise ValueError("the RQL engine differs from the admitted identity")
                engine.runner().select_login()
            except LaunchHeld as hold:
                return f"interrupted: {hold}"
            except (OSError, ValueError, KeyError, TypeError) as error:
                return f"needs-recovery: cannot check the interrupted writer's engine quota ({error})"
        if (path / "done.json").exists() or failure.exists():
            if launch.exists():
                try:
                    self.revoke_assignment(path, read_json(launch)["session_id"])
                except (OSError, ValueError, KeyError, subprocess.SubprocessError) as error:
                    return f"needs-recovery: could not revoke the superseded RQL assignment ({error})"
            archive(path)
        receipt = path / "inputs.json"
        if receipt.exists() and read_json(receipt) != params["inputs"] and (path / "launch-intent.json").exists():
            return "needs-recovery: inputs changed with a launch in progress"
        driver.save(receipt, params["inputs"])
        attempt = len(list(path.parent.glob(f"{path.name}.superseded-*")))
        params["tag"] = f"{job['job']}/{attempt}"
        params["run_root"] = self.args.run_root
        # Every writer and reviewer is attested before its prompt: the transcript audit is only a
        # partial check, so the mounted cache cutoff is verified structurally in each session.
        params["attest_cache"] = True
        params["publish_tool_assignment"] = lambda sid: publish_tool_assignment(
            path, self.args, job, self.diffs[job["diff"]], sid, engine_identity=self.engine_identity)
        try:
            if job["kind"] == "writer":
                params["model"] = self.writer_model
                state = brief_driver.run(params["bug"]["id"], self.gate, pilot=params)
            else:
                params["model"] = self.reviewer_model
                state = pilot_review.run(params)
        except brief_driver.WriterNeedsInput as error:
            return hold_for_input(read_json(launch)["session_id"], error)
        except (brief_driver.PromptUncertain, TimeoutError, subprocess.TimeoutExpired) as error:
            return f"interrupted: {error}"
        except (OSError, KeyError, TypeError, ValueError, RuntimeError, AssertionError, subprocess.SubprocessError) as error:
            if not launch.exists():
                return f"needs-recovery: launch has no recorded session ID ({error})"
            state = driver.retain_pilot_session(path, read_json(launch)["session_id"], str(error) or type(error).__name__)
        if job["kind"] == "writer" and launch.exists() and state == "retained-failure":
            if interruption := brief_driver.interrupt_on_rql_quota(params, read_json(launch)["session_id"]):
                state = interruption
        if params["attest_cache"] and (path / "cache-attestation.json").exists():
            with self._state_lock():
                self.attested.add(job["kind"])
        self.retry_pending_revoke(path / "pending-revoke.json")
        return state


def main():
    parser = argparse.ArgumentParser(description=__doc__)
    parser.add_argument("--manifest", type=Path, default=PILOT / "manifest.json")
    parser.add_argument("--instance", required=True, help="dedicated named Mjolnir instance")
    parser.add_argument("--profile", required=True, help="allotted Codex login for quota, writers, and reviewers")
    parser.add_argument("--rql-hook", type=Path,
                        help="executable that publishes each sealed session's RQL assignment")
    parser.add_argument("--bifrost-hook", type=Path)
    parser.add_argument("--bifrost-binary", type=Path)
    parser.add_argument("--bifrost-version")
    parser.add_argument("--bifrost-catalog", type=Path)
    parser.add_argument("--menu-steps", type=Path, help="frozen menu-step semantics, required for R or R-loc")
    parser.add_argument("--rql-reference", type=Path, default=driver.SCRIPTS / "brief/rql-census/rql-documented-steps.md")
    parser.add_argument("--run-root", type=Path, default=DEFAULT_ROOT)
    parser.add_argument("--diff", help="select one diff key for a smoke run")
    parser.add_argument("--arm", action="append", choices=ARMS, help="select an arm, repeat for multiple arms")
    parser.add_argument("--replicate", type=int, choices=(1, 2))
    parser.add_argument("--writers-only", action="store_true",
                        help="run only writer jobs; a later run without it skips accepted writers and runs reviewers")
    parser.add_argument("--attest-cache", action="store_true",
                        help="accepted for compatibility; every writer and reviewer Git cache is attested")
    parser.add_argument("--mjolnir-clone", type=Path, default=Path.home() / "Projects/mjolnir")
    parser.add_argument("--bifrost-clone", type=Path, default=Path("/mnt/optane/tmp/rust10/bifrost-src"))
    parser.add_argument("--writer-diff-reading", choices=pilot_review.DIFF_READINGS, default=pilot_review.TREES_AND_DIFFSTAT,
                        help="how writers read the diff; the default keeps the existing writer prompt")
    parser.add_argument("--reviewer-diff-reading", choices=pilot_review.DIFF_READINGS,
                        default=pilot_review.TREES_AND_DIFFSTAT,
                        help="how reviewers read the diff; independent of the writers' setting, so a reviewer-only "
                             "rerun keeps the accepted briefs")
    parser.add_argument("--concurrency", type=int, default=1,
                        help="max concurrent jobs within one admitted diff (default: 1)")
    args = parser.parse_args()
    if args.concurrency < 1:
        parser.error("--concurrency must be at least 1")
    config_dir = driver.use_named_instance(args.instance)
    args.manifest, args.run_root = args.manifest.resolve(), args.run_root.resolve()
    raw = args.manifest.read_bytes()
    manifest = load_manifest(raw)
    groups = select_jobs(manifest, args.diff, args.arm, args.replicate, writers_only=args.writers_only)
    if not groups:
        parser.error("selection has no manifest jobs")
    reference = args.rql_reference.read_bytes()
    if args.menu_steps is None and manifest["inputs"].get("steps_sha256") is not None:
        args.menu_steps = driver.SCRIPTS / "brief/rql-census/menu-steps.md"
    steps = args.menu_steps.read_bytes() if args.menu_steps else None
    uses_rql = any(job["arm"] in TOOL_ARMS for jobs in groups.values() for job in jobs)
    uses_real = any(REAL_ARM in row["replicates"] for row in manifest["diffs"])
    args.real_mode = uses_real
    if uses_real:
        if not args.bifrost_hook or not args.bifrost_binary or not args.bifrost_version or not args.bifrost_catalog:
            parser.error("R-real requires --bifrost-hook, --bifrost-binary, --bifrost-version and --bifrost-catalog")
        args.bifrost_hook = args.bifrost_hook.resolve()
        args.bifrost_binary = args.bifrost_binary.resolve()
        args.bifrost_catalog = args.bifrost_catalog.resolve()
        identity = {"bifrost_version": args.bifrost_version,
                    "bifrost_binary_sha256": digest(args.bifrost_binary.read_bytes()),
                    "bifrost_catalog_sha256": bifrost_catalog_hash(args.bifrost_catalog),
                    "bifrost_addendum_sha256": digest((PILOT / "writer-bifrost.md").read_bytes()),
                    "greal_addendum_sha256": digest((PILOT / "writer-greal.md").read_bytes())}
        if any(manifest["inputs"].get(key) != value for key, value in identity.items()):
            parser.error("R-real frozen inputs differ from binary, catalog or addendum")
    hook = args.bifrost_hook if uses_real else args.rql_hook
    if not hook or not hook.is_file() or not os.access(hook, os.X_OK):
        parser.error(f"--{'bifrost' if uses_real else 'rql'}-hook must be executable")
    if args.rql_hook:
        args.rql_hook = args.rql_hook.resolve()
    if uses_rql and not steps:
        parser.error("R and R-loc require frozen --menu-steps")
    for data, key in ((reference, "catalogue_sha256"), (steps, "steps_sha256")):
        expected = manifest["inputs"].get(key)
        if expected is not None and (data is None or digest(data) != expected):
            parser.error(f"{key} differs from the frozen manifest")
    if uses_rql and manifest["inputs"].get("steps_sha256") is None:
        parser.error("freeze the menu semantics in the manifest before running R or R-loc")
    engine_identity = require_fidelity(args.run_root, raw, manifest, groups)
    # mjx strips inherited MJ_* and XDG settings, then passes the explicit named instance.
    config = tomllib.loads((config_dir / "config.toml").read_text())
    image = preflight(config, args.profile, server="bifrost" if uses_real else "rql")
    driver.workspace_id()  # discover a missing workspace before touching quota
    args.run_root.mkdir(parents=True, exist_ok=True)
    with (config_dir / "pilot.lock").open("a") as instance_lock:
        try:
            fcntl.flock(instance_lock, fcntl.LOCK_EX | fcntl.LOCK_NB)
        except BlockingIOError as e:
            raise RuntimeError("another pilot owns the study instance") from e
        with pilot_lock(args.run_root):
            runner = Pilot(args, config, manifest, raw, image, reference, steps, engine_identity=engine_identity,
                           writer_diff_reading=args.writer_diff_reading,
                           reviewer_diff_reading=args.reviewer_diff_reading)
            try:
                runner.retry_pending_revokes()
                return run_matrix(args.run_root, groups, args.profile, runner.complete, runner.execute,
                                  concurrency=args.concurrency)
            finally:
                subprocess.run(driver.mj_invocation("daemon", "stop"), check=True)


if __name__ == "__main__":
    try:
        sys.exit(main())
    except (OSError, ValueError, KeyError, RuntimeError, subprocess.SubprocessError) as exc:
        sys.exit(str(exc))
