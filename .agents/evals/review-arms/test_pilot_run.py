"""Exercise the pilot scheduler and output contract without a daemon."""
from contextlib import redirect_stderr, redirect_stdout
from decimal import Decimal
from io import StringIO
import hashlib
import importlib.util
from io import BytesIO
import json
import os
from pathlib import Path
import re
import runpy
import subprocess
import sys
import tarfile
from tempfile import TemporaryDirectory
from types import SimpleNamespace
import unittest
import unittest.mock

import pilot_run as pilot
import audit
import brief_driver
import pilot_cache_probe
import pilot_review


def manifest_fixture():
    manifest = {"version": 1, "seed": 20261120, "plan_commit": "c" * 40, "inputs": {},
                "models": {"writer": "gpt-6.1-sol/high", "reviewer": "gpt-6.1-terra/high",
                           "judge": "sonnet/high", "engine": "sonnet/high"},
                "page_rows": 50, "diffs": [], "jobs": []}
    for index, (repo, name) in enumerate([("mjolnir", "first"), ("bifrost-dev", "second")]):
        key = f"{repo}/{name}"
        reps = {"G": 1 + index, "R": 1 + index, "R-loc": 1}
        manifest["diffs"].append({"key": key, "repo": repo, "id": name, "intro": "a" * 40,
                                  "base": "b" * 40, "label_line": index + 1, "replicates": reps,
                                  "agreement_sample": False})
        for arm, count in {"N": 1, **reps}.items():
            for rep in range(1, count + 1):
                for slot in ([1, 2] if arm == "N" else [1, 2, None]):
                    # Reviewers deliberately precede the writer on disk.
                    suffix = "writer" if slot is None else f"reviewer-{slot}"
                    manifest["jobs"].append({"job": f"{key}/{arm}/r{rep}/{suffix}", "diff": key,
                                             "arm": arm, "replicate": rep, "slot": slot,
                                             "kind": "writer" if slot is None else "reviewer"})
    return json.dumps(manifest).encode()


class FakeQuota:
    def __init__(self, remaining):
        self.remaining = Decimal(remaining)
        self.checks = []

    def __call__(self, *, floor, weekly, strict):
        profile, threshold = floor.split("=")
        self.checks.append((profile, threshold, weekly, strict))
        if self.remaining <= Decimal(threshold):
            return "below reserved budget"
        return None


class FakeSessions:
    def __init__(self):
        self.done = set()
        self.calls = []
        self.interrupt = None

    def complete(self, job):
        return job["job"] in self.done

    def execute(self, job):
        key = job["job"]
        self.calls.append(key)
        if self.interrupt == key:
            return "interrupted"
        self.done.add(key)
        return "done"


class PilotTest(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.root = Path(tmp.name)
        self.manifest = pilot.load_manifest(manifest_fixture())
        self.groups = pilot.select_jobs(self.manifest, arms=["N", "G"])

    # Hard-won: 49e16b8: reused engines could spend below quota and the writer could still finish.
    def test_reused_engine_quota_hold_interrupts_writer_and_supersedes_attempt(self):
        self.assert_writer_interrupted_on_engine_quota()

    # Hard-won: 8c9d945: engine rate limit scored as engine_error.
    def test_provider_refusal_interrupts_writer_instead_of_scoring_it(self):
        for refusal in ({"outcome": "error", "stop_reason": "QuotaLimit"},
                        {"outcome": "error", "diagnostic": {"http_status": 429}},
                        {"outcome": "error", "diagnostic": {"message": '{"type":"rate_limit_error"}'}}):
            with self.subTest(refusal=refusal), TemporaryDirectory() as directory:
                self.assert_writer_interrupted_on_engine_quota(refusal, Path(directory))
        with self.subTest(remaining_5h=20), TemporaryDirectory() as directory:
            self.assert_writer_interrupted_on_engine_quota(root=Path(directory), short_window=True)

    def assert_writer_interrupted_on_engine_quota(self, refusal=None, root=None, short_window=False):
        from rql_mock import engine as endpoint
        from rql_mock.engine.test_engine import CATALOGUE, COMMIT, MENU, QUERY, SOURCE, VERSION, Engine, FakeAcpRunner

        root = root or self.root
        reused = FakeAcpRunner()
        engine = Engine(root / "cache", (CATALOGUE, MENU),
                        lambda commit: (SOURCE.get, {"tree": "frozen", "orphan": COMMIT}),
                        lambda: reused, VERSION)
        short = {"duration_seconds": 18000, "remaining_percent": 21}
        if short_window:
            def quota(operation, *args):
                self.assertEqual((operation, *args), ("quota", "--profile", "claude-test"))
                windows = [{"remaining_percent": 80, "duration_seconds": 604800}]
                return {"profiles": [{"report": {"windows": [*windows, short]}}]}

            self.addCleanup(setattr, pilot.driver, "mj", pilot.driver.mj)
            pilot.driver.mj = quota
            reused.pilot_claude_hold = pilot.driver.pilot_claude_hold
        self.assertEqual(engine.answer(COMMIT, QUERY)["status"], "ok")
        reused.turn_refusal = refusal
        reused.quota_hold = None if refusal or short_window else "weekly quota below floor"
        short["remaining_percent"] = 20
        turns = len(reused.turns)
        query = '(function :name "different")'

        runner = pilot.Pilot.__new__(pilot.Pilot)
        runner.args = SimpleNamespace(run_root=root)
        runner.engine_identity = engine.identity
        self.addCleanup(setattr, endpoint, "load_engine", endpoint.load_engine)
        endpoint.load_engine = lambda: engine
        runner.diffs = {"mjolnir/first": {}}
        runner.writer_model = ("gpt-6.1-sol", "high")
        runner.gate, runner.attested = None, set()
        job = {"job": "mjolnir/first/R/r1/writer", "diff": "mjolnir/first",
               "arm": "R", "replicate": 1, "kind": "writer"}
        path = pilot.job_path(root, job)
        runner.render = lambda job: {"path": path, "bug": {"id": "first"}, "inputs": {"rql_tools": ["rql_query"]}}
        answers = []

        def write(bug_id, gate, *, pilot):
            answer = engine.answer(COMMIT, query)
            answers.append(answer)
            sid = f"{pilot['tag'].split('/')[-1]:0>32}"
            output = b"Writer brief.\n"
            (path / "brief-candidate.md").write_bytes(output)
            (path / "accepted.json").write_text(json.dumps({"brief_sha256": hashlib.sha256(output).hexdigest()}))
            (path / "mcp-reconnect-result.json").write_text("{}")
            (path / f"queries-{sid}.jsonl").write_text(
                json.dumps({"session": sid, "delivered": True, "status": answer["status"]}) + "\n")
            # The launch and teardown IPC are faked here. Use the real writer publication decision.
            return brief_driver.finish_pilot_writer(pilot, sid, bug_id, "fixture")

        self.addCleanup(setattr, brief_driver, "run", brief_driver.run)
        self.addCleanup(setattr, brief_driver.driver, "destroy_captured_pilot",
                        brief_driver.driver.destroy_captured_pilot)
        brief_driver.run = write
        brief_driver.driver.destroy_captured_pilot = lambda *args, **kwargs: "done"
        state = runner.execute(job)
        self.assertIn("interrupted: RQL engine quota", state)
        self.assertEqual(answers[0]["status"], "quota_hold")
        if short_window:
            self.assertIn("20% 5-hour remaining", answers[0]["message"])
        if refusal:
            self.assertEqual(answers[0]["provenance"]["turns"][-1]["outcome"], refusal["outcome"])
        self.assertEqual(len(reused.turns), turns)
        self.assertIsNone(runner.complete(job))
        self.assertFalse((path / "done.json").exists())
        self.assertTrue((path / "failed.json").is_file())
        if short_window:
            self.assertIn("20% 5-hour remaining", runner.execute(job))
            short["remaining_percent"] = None
            self.assertIn("no usable 5-hour quota report", runner.execute(job))
            self.assertEqual(len(answers), 1)
            self.assertFalse(list(path.parent.glob(f"{path.name}.superseded-*")))
        reused.quota_hold = reused.turn_refusal = None
        short["remaining_percent"] = 21
        with unittest.mock.patch.object(pilot.driver, "pilot_claude_hold", reused.pilot_claude_hold):
            self.assertEqual(runner.execute(job), "done")
        self.assertEqual(answers[1]["status"], "ok")
        self.assertEqual(len(reused.turns), turns + 1)
        self.assertTrue((path / "done.json").is_file())
        self.assertEqual(len(list(path.parent.glob(f"{path.name}.superseded-*"))), 1)

    # Hard-won: 8c9d945: provisioning was treated as a missing container by the assignment hook.
    def test_tool_assignment_waits_for_the_writer_and_reviewer_startup_gate(self):
        import threading

        class StopBeforePrompt(RuntimeError):
            pass

        state = {"lifecycle": "live", "is_idle": True, "no_later_history": True,
                 "at": "intro", "base": "base", "profile_id": "profile"}
        events = []

        def wait(operation, *args, **kwargs):
            self.assertEqual(operation, "wait")
            events.append("ready")
            return {"outcome": "finished", "session": state}

        def place(sid):
            self.assertEqual(events[-1], "ready")
            return {"image": "test-image"}

        def publish(sid):
            self.assertTrue((path / "settings.json").is_file())
            events.append("hook")

        def before_prompt(*args):
            self.assertEqual(events, ["launch", "ready", "hook"])
            raise StopBeforePrompt

        with (unittest.mock.patch.object(brief_driver.driver, "MJ_INSTANCE_ARGS", ("--instance", "fixture")),
              unittest.mock.patch.object(brief_driver, "sealed_launch", lambda *a, **k: (events.append("launch"), "sid")[1]),
              unittest.mock.patch.object(brief_driver, "mj", wait),
              unittest.mock.patch.object(brief_driver, "configure_pilot_model_ready", lambda *a: {}),
              unittest.mock.patch.object(brief_driver.driver, "container", place),
              unittest.mock.patch.object(brief_driver.driver, "inventory", lambda *a: {
                  "remotes": [], "alternates": False, "status": ""}),
              unittest.mock.patch.object(brief_driver, "check_pilot_tool", before_prompt)):
            for kind in ("writer", "reviewer"):
                events.clear()
                path = self.root / kind
                params = {"path": path, "tag": kind, "profile": "profile", "model": ("model", "high"),
                          "bug": {"intro_commit": "intro", "base_commit": "base"},
                          "inputs": {"image_digest": "sha256:test-image"}, "attest_cache": False,
                          "publish_tool_assignment": publish}
                with self.subTest(kind=kind), self.assertRaises(StopBeforePrompt):
                    if kind == "writer":
                        brief_driver.run("bug", threading.Semaphore(), pilot=params)
                    else:
                        pilot_review.run(params)

    # Hard-won: 8c9d945: a lost prompt acknowledgement launched and charged a replacement.
    def test_prompt_timeout_reconciles_same_launch_without_resending(self):
        runner = pilot.Pilot.__new__(pilot.Pilot)
        runner.args = SimpleNamespace(run_root=self.root)
        runner.writer_model, runner.gate, runner.attested = ("sol", "high"), None, set()
        job = {"job": "mjolnir/first/G/r1/writer", "diff": "mjolnir/first",
               "arm": "G", "replicate": 1, "kind": "writer"}
        path = pilot.job_path(self.root, job)
        runner.render = lambda job: {"path": path, "bug": {"id": "first"}, "inputs": {}}
        launches, sent = [], []

        def fake_message(operation, *args, **kwargs):
            self.assertEqual(operation, "message")
            sent.append(args[args.index("--command-id") + 1])
            raise subprocess.TimeoutExpired("mj message", 300)

        def write(bug_id, gate, *, pilot):
            launch = path / "launch.json"
            if not launch.exists():
                launches.append("original")
                brief_driver.save(launch, {"session_id": "original"})
            brief_driver.send(path, "original", "prompt", "writer-command", "Write the brief.")
            brief_driver.save(path / "done.json", {})
            return "done"

        def observe(sid):
            self.assertEqual(sid, "original")
            return {"lifecycle": "live", "is_idle": True,
                    "last_turn_outcome": {"command_id": "writer-command", "outcome": {"kind": "completed"}}}

        with (unittest.mock.patch.object(brief_driver, "run", write),
              unittest.mock.patch.object(brief_driver, "mj", fake_message),
              unittest.mock.patch.object(brief_driver, "session", observe)):
            self.assertIn("interrupted", runner.execute(job))
            self.assertTrue((path / "prompt-intent.json").is_file())
            self.assertFalse((path / "failed.json").exists())
            self.assertEqual(runner.execute(job), "done")
        self.assertEqual(launches, ["original"])
        self.assertEqual(sent, ["writer-command"])
        self.assertFalse(list(path.parent.glob(f"{path.name}.superseded-*")))

    # Hard-won: dfb55808: a rejected brief lost its delivered engine quota hold.
    def test_invalid_brief_preserves_quota_hold_before_scheduler_retry(self):
        for outcome in ("missing", "lint"):
            with self.subTest(outcome=outcome), TemporaryDirectory() as directory:
                root = Path(directory)
                runner = pilot.Pilot.__new__(pilot.Pilot)
                runner.args = SimpleNamespace(run_root=root)
                runner.writer_model, runner.gate, runner.attested = ("sol", "high"), None, set()
                job = {"job": "mjolnir/first/R/r1/writer", "diff": "mjolnir/first",
                       "arm": "R", "replicate": 1, "kind": "writer"}
                runner.diffs, runner.engine_identity = {job["diff"]: {}}, None
                path = pilot.job_path(root, job)
                for name, data in (("launch", {"session_id": "fixture"}), ("launch-intent", {"profile": "fixture"}),
                                   ("settings", {}), ("inventory-check", {"problems": []})):
                    pilot.driver.save(path / f"{name}.json", data)
                runner.render = lambda job: {"path": path, "bug": {"id": "first"}, "profile": "fixture",
                                            "prompt": "Write the brief.", "inputs": {"rql_tools": ["rql_query"]}}
                writes = []

                def write(*args, **kwargs):
                    writes.append(outcome)
                    (path / "queries-fixture.jsonl").write_text(
                        '{"session":"fixture","status":"quota_hold","delivered":true}\n')
                    if outcome == "missing":
                        raise brief_driver.WriterBriefMissing("no brief.md")
                    return "Rejected brief.", ["missing source anchor"], brief_driver.FIX_ROUNDS

                with (unittest.mock.patch.object(pilot, "publish_tool_assignment", lambda *a, **k: None),
                      unittest.mock.patch.object(brief_driver, "check_pilot_tool", lambda *a: True),
                      unittest.mock.patch.object(brief_driver, "write_brief", write),
                      unittest.mock.patch.object(brief_driver, "pilot_audit", lambda *a: {"passed": True}),
                      unittest.mock.patch.object(brief_driver.driver, "transcript", lambda *a: []),
                      unittest.mock.patch.object(brief_driver, "mj", lambda *a: {}),
                      unittest.mock.patch.object(brief_driver, "session", lambda *a: {"profile_id": "fixture"}),
                      redirect_stdout(StringIO()) as status):
                    self.assertEqual(pilot.run_matrix(root, {job["diff"]: [job]}, "fixture",
                                                      lambda job: None, runner.execute, FakeQuota("90")), 1)
                self.assertEqual(writes, [outcome])
                self.assertIn("interrupted: RQL engine quota", status.getvalue())
                failure = pilot.read_json(path / "failed.json")
                self.assertEqual(failure["status"], "quota_hold")
                self.assertIn("brief.md" if outcome == "missing" else "lint", failure["terminal_reason"])

    # Hard-won: dfb55808: a requested permission kept the unbounded writer wait open.
    def test_pending_writer_input_ends_the_unbounded_wait_and_retains_the_question(self):
        runner = pilot.Pilot.__new__(pilot.Pilot)
        runner.args = SimpleNamespace(run_root=self.root)
        runner.writer_model, runner.gate, runner.attested = ("sol", "high"), None, set()
        job = {"job": "mjolnir/first/G/r1/writer", "diff": "mjolnir/first",
               "arm": "G", "replicate": 1, "kind": "writer"}
        path = pilot.job_path(self.root, job)
        runner.render = lambda job: {"path": path, "bug": {"id": "first"}, "inputs": {"rql_tools": []}}
        question = {"id": "tool-permission-1", "message": "May I read the source file?", "fields": []}

        def write(bug_id, gate, *, pilot):
            brief_driver.save(path / "launch.json", {"session_id": "original"})
            brief_driver.send(path, "original", "prompt", "writer-command", "Write the brief.", limit=None)

        with (unittest.mock.patch.object(brief_driver, "run", write),
              unittest.mock.patch.object(brief_driver, "mj", lambda *a: {
                  "session_id": "original", "via": "turn", "turn_id": 1}),
              unittest.mock.patch.object(brief_driver, "session", lambda sid: {
                  "lifecycle": "live", "is_idle": False, "pending_elicitations": [question]}),
              unittest.mock.patch.object(brief_driver.time, "sleep", side_effect=AssertionError("wait slept"))):
            self.assertIn("writer needs input. May I read the source file?", runner.execute(job))
        failure = pilot.read_json(path / "failed.json")
        self.assertEqual(failure["retained_session"], "original")
        self.assertEqual(failure["pending_elicitations"], [question])
        self.assertFalse((path / "done.json").exists())

    # Hard-won: 2ac06cf: input-required writer replaced
    def test_pending_writer_resume_waits_and_collects_the_original_turn(self):
        runner = pilot.Pilot.__new__(pilot.Pilot)
        runner.args = SimpleNamespace(run_root=self.root)
        runner.writer_model, runner.gate, runner.attested = ("sol", "high"), None, set()
        job = {"job": "mjolnir/first/R/r1/writer", "diff": "mjolnir/first",
               "arm": "R", "replicate": 1, "kind": "writer"}
        path = pilot.job_path(self.root, job)
        runner.render = lambda job: {"path": path, "bug": {"id": "first"}, "inputs": {"rql_tools": ["rql_query"]}}
        question = {"id": "permission-1", "message": "May I read the source file?", "fields": []}
        status = {"lifecycle": "live", "is_idle": False, "pending_elicitations": [question]}
        launches, submissions = [], []

        def write(bug_id, gate, *, pilot):
            if not (path / "launch.json").exists():
                launches.append("original")
                brief_driver.save(path / "launch.json", {"session_id": "original"})
                brief_driver.save(path / "tool-assignment.json", {"session_id": "original", "arm": "R"})
                brief_driver.save(path / "prompt-completion.json", {"command_id": "initial-command"})
            _, problems, rounds = brief_driver.write_brief(
                path, "original", "writer-command", "Write the brief.", {}, limit=None)
            self.assertFalse(problems)
            brief_driver.save(path / "done.json", {"session_id": "original", "fix_rounds": rounds})
            return "done"

        def message(operation, *args):
            self.assertEqual(operation, "message")
            submissions.append(args[args.index("--command-id") + 1])
            return {"session_id": "original", "via": "turn", "turn_id": 1}

        with (unittest.mock.patch.object(brief_driver, "run", write),
              unittest.mock.patch.object(brief_driver, "mj", message),
              unittest.mock.patch.object(brief_driver, "session", lambda sid: status),
              unittest.mock.patch.object(brief_driver, "fetch_brief", lambda sid: "fixed" if status["is_idle"] else "rough"),
              unittest.mock.patch.object(brief_driver, "lint", lambda text, bug: [] if text == "fixed" else ["rough"]),
              unittest.mock.patch.object(pilot.subprocess, "run", side_effect=AssertionError("assignment revoked"))):
            self.assertIn("original writer needs input. May I read the source file?", runner.execute(job))
            # Simulate the receipt written before command IDs were added to failures.
            failure = pilot.read_json(path / "failed.json")
            del failure["command_id"]
            pilot.driver.save(path / "failed.json", failure)
            self.assertIn("original writer needs input. May I read the source file?", runner.execute(job))
            self.assertFalse((path / "done.json").exists())
            status.update(is_idle=True, pending_elicitations=[], last_turn_outcome={
                "command_id": "brief-fix1-writer-command", "outcome": {"kind": "completed"},
            })
            self.assertEqual(runner.execute(job), "done")
        self.assertEqual(launches, ["original"])
        self.assertEqual(submissions, ["brief-fix1-writer-command"])
        self.assertEqual(pilot.read_json(path / "done.json"), {"session_id": "original", "fix_rounds": 1})
        self.assertEqual(pilot.read_json(path / "lint-0.json"), ["rough"])
        self.assertEqual(pilot.read_json(path / "lint-1.json"), [])
        self.assertFalse((path / "failed.json").exists())
        self.assertFalse(list(path.parent.glob(f"{path.name}.superseded-*")))

    # Hard-won: 546ebd4: resumed writer failure skipped its audit
    def test_terminal_failure_after_writer_input_captures_and_audits_before_retry(self):
        runner = pilot.Pilot.__new__(pilot.Pilot)
        runner.args = SimpleNamespace(run_root=self.root)
        job = {"job": "mjolnir/first/G/r1/writer", "diff": "mjolnir/first",
               "arm": "G", "replicate": 1, "kind": "writer"}
        path = pilot.job_path(self.root, job)
        runner.render = lambda job: {"path": path, "bug": {"id": "first"}, "inputs": {"rql_tools": []}}
        sid = "original"
        prompt = "Write a brief."
        for name, value in {
            "launch": {"session_id": sid},
            "prompt-intent": {"session_id": sid, "command_id": "original-command",
                              "prompt_sha256": pilot.digest(prompt.encode())},
            "prompt-request": {"session_id": sid, "via": "turn", "turn_id": 1},
            "failed": {"retained_session": sid, "command_id": "original-command",
                       "status": "input_required", "reason": "writer needs input"},
            "pre-inventory": {"commits": ["a" * 40], "head_tree": "b" * 40, "base_tree": "c" * 40},
        }.items():
            pilot.driver.save(path / f"{name}.json", value)
        (path / "prompt.txt").write_text(prompt)
        turn = {"command_id": "original-command", "outcome": {"kind": "failed"}}
        transcript = [{"session_id": sid, "items": [
            {"seq": 1, "role": "tool", "body": {"call": {"title": "ls /run/hel/git-cache"}}},
        ]}]

        def usage(operation, *args):
            self.assertEqual((operation, *args), ("usage", "--session", sid))
            return {"session_id": sid}

        with (unittest.mock.patch.object(brief_driver, "session", lambda sid: {
                  "lifecycle": "live", "is_idle": True, "last_turn_outcome": turn}),
              unittest.mock.patch.object(brief_driver, "mj", usage),
              unittest.mock.patch.object(brief_driver.driver, "transcript", lambda sid: transcript),
              unittest.mock.patch.object(brief_driver, "run", side_effect=AssertionError("writer replaced"))):
            self.assertEqual(runner.execute(job), "retained-failure")
        self.assertEqual(pilot.read_json(path / "transcript.json"), transcript)
        self.assertEqual(pilot.read_json(path / "usage.json"), {"session_id": sid})
        audit = pilot.read_json(path / "audit.json")
        self.assertFalse(audit["passed"])
        self.assertTrue(audit["hits"])
        failure = pilot.read_json(path / "failed.json")
        self.assertEqual(failure["void_reason"], audit["hits"])
        self.assertIn("did not complete", failure["reason"])

    # Hard-won: 49e16b8: startup refusal retained a session and charged a replacement.
    def test_config_startup_refusal_retries_same_session(self):
        calls, waits = [], []
        def configure(sid, model, effort):
            calls.append(sid)
            if len(calls) == 1:
                raise RuntimeError("session initialization is still running")
            return {"model": model, "effort": effort}
        with unittest.mock.patch.object(brief_driver, "configure_pilot_model", configure), \
                unittest.mock.patch("brief_driver.time.sleep"), \
                unittest.mock.patch.object(brief_driver.driver, "wait_idle", lambda sid: waits.append(sid)):
            result = brief_driver.configure_pilot_model_ready("same-session", "model", "high")
        self.assertEqual(result, {"model": "model", "effort": "high"})
        self.assertEqual(calls, ["same-session", "same-session"])
        self.assertEqual(waits, ["same-session"])

    def run_fake(self, groups, sessions, quota):
        with redirect_stdout(StringIO()):
            return pilot.run_matrix(self.root, groups, "chosen", sessions.complete, sessions.execute, quota)

    def real_arm_manifest(self):
        # select_jobs and run_matrix do not depend on the arm, so relabel G as R-real.
        manifest = json.loads(json.dumps(self.manifest))
        for job in manifest["jobs"]:
            if job["arm"] == "G":
                job.update(arm="R-real", job=job["job"].replace("/G/", "/R-real/"))
        return manifest

    def test_writers_only_then_ordinary_run_skips_writers_and_runs_reviewers(self):
        manifest = self.real_arm_manifest()
        sessions = FakeSessions()
        writers = pilot.select_jobs(manifest, diff="mjolnir/first", arms=["R-real"], writers_only=True)
        self.assertEqual({job["kind"] for job in writers["mjolnir/first"]}, {"writer"})
        self.assertEqual(self.run_fake(writers, sessions, FakeQuota("90")), 0)
        self.assertFalse((self.root / "active-diff.json").exists())
        written = list(sessions.calls)
        self.assertTrue(written and all(key.endswith("/writer") for key in written))
        everything = pilot.select_jobs(manifest, diff="mjolnir/first", arms=["R-real"])
        self.assertEqual(self.run_fake(everything, sessions, FakeQuota("90")), 0)
        rerun = sessions.calls[len(written):]
        self.assertTrue(rerun and all("/reviewer-" in key for key in rerun))

    def test_interrupted_writers_only_resumes_with_or_without_the_flag(self):
        manifest = self.real_arm_manifest()
        writers = pilot.select_jobs(manifest, diff="mjolnir/first", arms=["R-real"], writers_only=True)
        everything = pilot.select_jobs(manifest, diff="mjolnir/first", arms=["R-real"])
        for resume in (writers, everything):
            with self.subTest(resume="writers-only" if resume is writers else "ordinary"):
                (self.root / "active-diff.json").unlink(missing_ok=True)
                sessions = FakeSessions()
                sessions.interrupt = writers["mjolnir/first"][0]["job"]
                self.assertEqual(self.run_fake(writers, sessions, FakeQuota("90")), 1)
                self.assertTrue((self.root / "active-diff.json").exists())
                sessions.interrupt = None
                other = {"bifrost-dev/second": pilot.select_jobs(manifest, diff="bifrost-dev/second")["bifrost-dev/second"]}
                self.assertEqual(self.run_fake({**other, **resume}, sessions, FakeQuota("90")), 0)
                self.assertFalse((self.root / "active-diff.json").exists())
                self.assertEqual(sessions.calls[1], writers["mjolnir/first"][0]["job"])

    def test_writers_only_with_no_writer_arm_selects_nothing(self):
        self.assertEqual(pilot.select_jobs(self.real_arm_manifest(), arms=["N"], writers_only=True), {})

    def test_weekly_admission_reserves_whole_diff_and_holds_at_floor(self):
        first = {"mjolnir/first": self.groups["mjolnir/first"]}
        sessions = FakeSessions()
        at_floor = FakeQuota("26.23")
        self.assertEqual(self.run_fake(first, sessions, at_floor), 1)
        self.assertEqual(at_floor.checks, [("chosen", "26.23", True, True)])
        self.assertEqual(sessions.calls, [])
        self.assertFalse((self.root / "active-diff.json").exists())
        self.assertEqual(self.run_fake(first, sessions, FakeQuota("26.24")), 0)
        self.assertEqual(len(sessions.calls), 5)

    def test_interrupted_diff_resumes_first_and_charges_only_missing_jobs(self):
        first, second = self.groups
        interrupted = FakeSessions()
        interrupted.interrupt = f"{second}/G/r2/writer"
        self.assertEqual(self.run_fake({second: self.groups[second]}, interrupted, FakeQuota("90")), 1)
        self.assertEqual(interrupted.calls, [f"{second}/G/r1/writer", interrupted.interrupt])
        resumed = FakeSessions()
        resumed.done = set(interrupted.done)
        quota = FakeQuota("90")
        self.assertEqual(self.run_fake(self.groups, resumed, quota), 0)
        self.assertEqual(resumed.calls[0], interrupted.interrupt)
        self.assertTrue(all(key.startswith(second) for key in resumed.calls[:7]))
        self.assertTrue(all(key.startswith(first) for key in resumed.calls[7:]))
        self.assertEqual(quota.checks, [("chosen", "26.63", True, True), ("chosen", "26.23", True, True)])
        self.assertFalse((self.root / "active-diff.json").exists())

    def test_filter_cannot_bypass_admitted_diff(self):
        first, second = self.groups
        sessions = FakeSessions()
        sessions.interrupt = f"{second}/G/r1/writer"
        self.assertEqual(self.run_fake({second: self.groups[second]}, sessions, FakeQuota("90")), 1)
        with self.assertRaisesRegex(RuntimeError, "was interrupted"):
            self.run_fake({first: self.groups[first]}, sessions, FakeQuota("90"))
        self.assertEqual(sessions.calls, [sessions.interrupt])

    def test_failed_attempt_relaunches_before_any_other_job(self):
        groups = {"mjolnir/first": self.groups["mjolnir/first"]}
        for cause in ("rql-preflight-failed", "missing-brief"):
            with self.subTest(cause=cause):
                sessions = FakeSessions()
                failed_writer = f"mjolnir/first/G/r1/writer"

                def execute(job):
                    if not sessions.calls:
                        sessions.calls.append(job["job"])
                        return "retained-failure"
                    return sessions.execute(job)

                quota = FakeQuota("90")
                with redirect_stdout(StringIO()):
                    self.assertEqual(pilot.run_matrix(self.root, groups, "chosen", sessions.complete, execute, quota), 0)
                self.assertEqual(sessions.calls[:2], [failed_writer, failed_writer])
                self.assertEqual(quota.checks, [("chosen", "26.23", True, True)] * 2)

    def test_second_capture_failure_reports_both_sessions_and_stops_before_next_diff(self):
        calls = []
        receipts = []

        def execute(job):
            path = pilot.job_path(self.root, job)
            if calls:
                pilot.archive(path)
            calls.append(job["job"])
            sid = f"retained-{len(calls)}"
            receipts.append(sid)
            return pilot.driver.retain_pilot_session(path, sid, f"capture failure {len(calls)}")

        out = StringIO()
        with redirect_stdout(out):
            self.assertEqual(pilot.run_matrix(self.root, self.groups, "chosen", lambda job: False,
                                             execute, FakeQuota("90")), 1)
        self.assertEqual(calls, ["mjolnir/first/G/r1/writer"] * 2)
        self.assertEqual(pilot.read_json(self.root / "active-diff.json")["diff"], "mjolnir/first")
        report = json.loads(out.getvalue().splitlines()[-1])["retained_attempts"]
        self.assertEqual([record["retained_session"] for record in report], receipts)
        self.assertTrue(all(Path(record["receipt"]).is_file() for record in report))

    def test_pending_revocation_uses_recorded_other_endpoint_and_transport(self):
        for current, recorded, arm in (("bifrost", "rql", "R"), ("rql", "bifrost", "R-real")):
            with self.subTest(current=current), TemporaryDirectory() as temp:
                root = Path(temp)
                hook = root / "recorded-installer"
                hook.write_text("""#!/usr/bin/env python3
import json, os, pathlib, sys
pathlib.Path(sys.argv[2]).with_name('used.json').write_text(json.dumps({
    'args': sys.argv[1:], 'transport': os.environ.get('RQL_TRANSPORT_CONFIG'),
    'authorized': os.environ.get('RQL_AUTHORIZED_KEYS'), 'config': os.environ.get('RQL_PILOT_CONFIG')}))
""")
                hook.chmod(0o700)
                wrong = root / "wrong-installer"
                wrong.write_text('#!/bin/sh\nexit 99\n')
                wrong.chmod(0o700)
                sid = 'a' * 32
                pilot.driver.save(root / "tool-assignment.json", {"session_id": sid, "arm": arm})
                marker = root / "pending-revoke.json"
                pilot.driver.save(marker, {"session_id": sid, "endpoint": recorded, "installer": str(hook),
                                           "environment": {"RQL_TRANSPORT_CONFIG": "/correct/transport",
                                                           "RQL_AUTHORIZED_KEYS": "/correct/keys"}})
                runner = pilot.Pilot.__new__(pilot.Pilot)
                runner.real_mode = current == "bifrost"
                runner.args = SimpleNamespace(rql_hook=wrong, bifrost_hook=wrong)
                with unittest.mock.patch.dict(os.environ, {"RQL_TRANSPORT_CONFIG": "/wrong/transport",
                                                           "RQL_AUTHORIZED_KEYS": "/wrong/keys",
                                                           "RQL_PILOT_CONFIG": "/wrong/config"}):
                    runner.retry_pending_revoke(marker)
                self.assertFalse(marker.exists())
                used = pilot.read_json(root / "used.json")
                self.assertEqual(used['args'], ['--revoke', str(root / 'tool-assignment.json')])
                self.assertEqual((used['transport'], used['authorized'], used['config']),
                                 ('/correct/transport', '/correct/keys', None))
                # Old markers continue to use the current run's installer.
                (root / 'used.json').unlink()
                pilot.driver.save(marker, {'session_id': sid})
                runner.args = SimpleNamespace(rql_hook=hook, bifrost_hook=hook)
                runner.retry_pending_revoke(marker)
                self.assertFalse(marker.exists())
                self.assertTrue((root / 'used.json').exists())

    def test_revoke_failure_keeps_writer_done_and_retries_without_relaunch(self):
        job = next(job for job in self.manifest["jobs"] if job["kind"] == "writer" and job["arm"] == "R")
        path = pilot.job_path(self.root, job)
        sid = "a" * 32
        brief = b"Accepted brief.\n"
        hook = self.root / "rql-hook"
        hook.write_text("""#!/usr/bin/env python3
from pathlib import Path
import sys

assert sys.argv[1] == "--revoke"
attempt = Path(sys.argv[2]).parent
assert (attempt / "done.json").is_file()
if not (attempt / "recover").exists():
    sys.exit(1)
(attempt / "revoked").touch()
""")
        hook.chmod(0o700)
        runner = pilot.Pilot.__new__(pilot.Pilot)
        runner.args = SimpleNamespace(run_root=self.root, rql_hook=hook)
        runner.writer_model = ("gpt-6.1-sol", "high")
        runner.gate, runner.attested = None, set()
        inputs = {"rql_tools": ["rql_query"], "prompt_sha256": pilot.digest(b"prompt")}
        runner.render = lambda _: {"path": path, "bug": {"id": "first"}, "inputs": inputs}
        launches = []

        def write(bug_id, gate, *, pilot):
            launches.append(sid)
            driver = brief_driver.driver
            driver.save(path / "launch.json", {"session_id": sid})
            driver.save(path / "tool-assignment.json", {"session_id": sid, "arm": "R",
                        "revocation": {"endpoint": "rql", "installer": str(hook), "environment": {}}})
            driver.save(path / "accepted.json", {"brief_sha256": hashlib.sha256(brief).hexdigest()})
            driver.save(path / "mcp-reconnect-result.json",
                        {"session_id": sid, "passed": True, "expected_tools": ["rql_query"]})
            driver.save(path / "audit.json", {"passed": True})
            driver.save(path / "usage.json", {"totals": {"total_tokens": {"tokens": 12}}})
            (path / "prompt.txt").write_bytes(b"prompt")
            (path / "brief-candidate.md").write_bytes(brief)
            (path / f"queries-{sid}.jsonl").touch()
            return brief_driver.finish_pilot_writer(pilot, sid, bug_id, "fixture")

        def destroy(root, attempt, session, *args, **kwargs):
            pilot.driver.save(attempt / "destroy.json", {"session_id": session, "accepted": True})
            return "done"

        self.addCleanup(setattr, brief_driver, "run", brief_driver.run)
        self.addCleanup(setattr, brief_driver.driver, "destroy_captured_pilot", brief_driver.driver.destroy_captured_pilot)
        brief_driver.run = write
        brief_driver.driver.destroy_captured_pilot = destroy
        groups = {job["diff"]: [job]}
        with redirect_stdout(StringIO()), redirect_stderr(StringIO()) as reports:
            self.assertEqual(pilot.run_matrix(self.root, groups, "fixture", runner.complete, runner.execute,
                                              FakeQuota("90")), 0)
        self.assertIn("revocation still pending", reports.getvalue())
        marker = path / "pending-revoke.json"
        self.assertEqual(pilot.read_json(marker), {"session_id": sid, "endpoint": "rql",
                                                  "installer": str(hook), "environment": {}})
        self.assertFalse((path / "failed.json").exists())
        accepted = (path / "done.json").read_bytes()
        (path / "recover").touch()
        runner.retry_pending_revokes()
        self.assertTrue((path / "revoked").exists())
        self.assertFalse(marker.exists())
        self.assertEqual(pilot.run_matrix(self.root, groups, "fixture", runner.complete, runner.execute,
                                          FakeQuota("90")), 0)
        self.assertEqual(launches, [sid])
        self.assertEqual((path / "done.json").read_bytes(), accepted)
        self.assertEqual((path / "brief.md").read_bytes(), brief)
        self.assertFalse(list(path.parent.glob("writer.superseded-*")))

    def captured_job(self, name, sid, model, output, *, forbidden=False):
        path = self.root / name
        path.mkdir()
        selection = {"model": model, "effort": "high"}
        artifacts = {
            "launch.json": {"session_id": sid, "instance": "test-pilot"},
            "launch-intent.json": {"profile": "pinned"},
            "pre-inventory.json": {"commits": ["a" * 40], "head_tree": "b" * 40, "base_tree": "c" * 40},
            "settings.json": selection,
            "prompt-completion.json": {"command_id": "prompt"},
            "cache-attestation.json": {"passed": True},
            "mcp-reconnect-result.json": {"session_id": sid, "passed": True},
            "usage.json": {"session_id": sid, "totals": {"total_tokens": {"tokens": 21}},
                           "turn_selections": {"prompt": selection}},
        }
        call = ({"seq": 1, "role": "tool", "body": {"call": {"title": "ls /run/hel/git-cache"}}}
                if forbidden else {"seq": 1, "role": "agent", "body": {"text": "Captured"}})
        artifacts["transcript.json"] = [{"session_id": sid, "items": [call]}]
        for filename, artifact in artifacts.items():
            pilot.driver.save(path / filename, artifact)
        (path / output).write_bytes(b"Captured")
        return path

    def test_writer_and_reviewer_argv_destroy_only_after_capture_with_no_ack_flag(self):
        driver = pilot.driver
        original_args, original_run = driver.MJ_INSTANCE_ARGS, driver.subprocess.run
        self.addCleanup(setattr, driver, "MJ_INSTANCE_ARGS", original_args)
        self.addCleanup(setattr, driver.subprocess, "run", original_run)
        driver.MJ_INSTANCE_ARGS = ("--instance", "test-pilot")
        seen = []
        paths = {}
        rollout_name = "rollout-test.jsonl"
        failed_export = set()
        # Hard-won: d51b915: rollout retry used the container ID recorded at launch, not the current one
        original_lookup = driver.session_container_id
        self.addCleanup(setattr, driver, "session_container_id", original_lookup)
        driver.session_container_id = lambda sid, missing_ok=False: f"current-{sid}"

        def run(argv, **kwargs):
            seen.append(argv)
            if argv[:2] == ["podman", "exec"]:
                self.assertTrue(argv[2].startswith("current-"), "capture must use the session's current container")
                sid = argv[2].removeprefix("current-")
                self.assertEqual(argv[-1], f"/var/lib/hel/profiles/{sid}/sessions")
                if sid not in failed_export:
                    failed_export.add(sid)
                    raise subprocess.CalledProcessError(125, argv)
                model = pilot.read_json(paths[sid] / "settings.json")["model"]
                rows = [
                    {"type": "session_meta", "payload": {"id": "thread", "cwd": f"/workspace/{sid}/repo"}},
                    {"type": "turn_context", "payload": {"turn_id": "native", "model": model, "effort": "high"}},
                    {"type": "event_msg", "payload": {
                        "type": "item_completed", "thread_id": "thread", "turn_id": "native",
                        "completed_at_ms": 105, "item": {"type": "UserMessage", "id": "input",
                                                        "content": [{"type": "text", "text": "Prompt"}]},
                    }},
                    {"type": "event_msg", "payload": {"type": "item_completed", "item": {
                        "type": "CommandExecution", "id": "exec-captured", "command": ["/bin/bash", "-lc", "ls"],
                        "cwd": f"file:///workspace/{sid}/repo",
                    }}},
                ]
                data = "".join(json.dumps(row) + "\n" for row in rows).encode()
                with tarfile.open(fileobj=kwargs["stdout"], mode="w") as archive:
                    member = tarfile.TarInfo(rollout_name)
                    member.size = len(data)
                    archive.addfile(member, BytesIO(data))
                return SimpleNamespace(returncode=0)
            if "sessions" in argv:
                answer = {"sessions": [{"id": sid, "lifecycle": "live", "title": "same title"} for sid in paths]}
            else:
                sid = argv[argv.index("--session") + 1]
                path = paths[sid]
                receipt = pilot.read_json(path / "receipt.json")
                self.assertEqual(receipt["session_id"], sid)
                self.assertTrue(pilot.read_json(path / "audit.json")["passed"])
                self.assertIn(f"codex-rollout/{rollout_name}", receipt["evidence_sha256"])
                for name, sha in receipt["evidence_sha256"].items():
                    self.assertEqual(pilot.digest((path / name).read_bytes()), sha)
                answer = {"session_id": sid, "accepted": True}
            return SimpleNamespace(returncode=0, stdout=json.dumps(answer).encode())

        driver.subprocess.run = run
        for kind, model, output in (("writer", "gpt-6.1-sol", "brief.md"),
                                    ("reviewer", "gpt-6.1-terra", "output.md")):
            sid = "a" * 32 if kind == "writer" else "b" * 32
            path = self.captured_job(kind, sid, model, output)
            driver.save(path / "placement.json", {"container": sid, "cwd": f"/workspace/{sid}/repo"})
            driver.save(path / "transcript.json", [{"session_id": sid, "items": [
                {"seq": 1, "position": 1, "stable_id": "user:prompt", "role": "user", "created_at_ms": 100,
                 "body": {"content": [{"type": "text", "text": "Prompt"}]}},
                {"seq": 2, "position": 2, "stable_id": "tool:exec-captured", "role": "tool",
                 "body": {"call": {"toolCallId": "exec-captured",
                 "name": "exec_command", "title": "List files", "kind": "read"}}},
            ]}])
            usage = pilot.read_json(path / "usage.json")
            usage["turns"] = [{"command_id": "prompt", "turn_start_position": 1, "completed_at_ms": 200}]
            usage["turn_selections"]["prompt"]["effort"] = None
            driver.save(path / "usage.json", usage)
            paths[sid] = path
            params = {"run_root": self.root, "path": path, "inputs": {"rql_tools": []}, "model": (model, "high")}
            sha = pilot.digest((path / output).read_bytes())
            if kind == "writer":
                (path / "brief-candidate.md").write_bytes(b"Captured")
                pilot.driver.save(path / "accepted.json", {"brief_sha256": sha, "fix_rounds": 0})
                def finish():
                    return brief_driver.finish_pilot_writer(params, sid, "bug", "pinned")
            else:
                params.update(bug={}, profile="pinned", tag="reviewer")
                pilot.driver.save(path / "captured.json", {"output_sha256": sha, "session_id": sid})
                # An earlier build could freeze the receipt without a rollout.
                names = ("transcript.json", "usage.json", output, "cache-attestation.json",
                         "mcp-reconnect-result.json", "pre-inventory.json", "settings.json",
                         "launch.json", "prompt-completion.json")
                driver.save(path / "receipt.json", {
                    "session_id": sid, "instance": "test-pilot", "profile": "pinned",
                    "model": model, "effort": "high", "output": output,
                    "evidence_sha256": {name: pilot.digest((path / name).read_bytes()) for name in names},
                })

                def finish():
                    return pilot_review.run(params)

            receipt = path / "receipt.json"
            before = receipt.read_bytes() if receipt.exists() else None
            # Hard-won: f0beee63: a failed export froze audit evidence before a retry.
            self.assertIn("retry Codex rollout capture", finish())
            self.assertTrue((path / "rollout-capture-error.json").exists())
            self.assertFalse((path / "audit.json").exists())
            self.assertFalse((path / "failed.json").exists())
            self.assertEqual(receipt.read_bytes() if receipt.exists() else None, before)
            self.assertEqual(finish(), "done")
            self.assertEqual(pilot.read_json(path / "receipt.json")["model"], model)
            self.assertTrue((path / "destroy.json").exists())
        self.assertNotIn("--acknowledge-unpublished-work", [word for argv in seen for word in argv])
        self.assertEqual([argv[1:] for argv in seen if "destroy" in argv],
                         [["--instance", "test-pilot", "destroy", "--session", sid, "--json"] for sid in paths])

    def test_bifrost_receipt_freezes_after_destroy_and_retry_finishes(self):
        driver = pilot.driver
        sid, model = "a" * 32, "gpt-6.1-sol"
        path = self.captured_job("real-writer", sid, model, "brief.md")
        (path / "brief-candidate.md").write_bytes(b"Captured")
        driver.save(path / "accepted.json", {"brief_sha256": pilot.digest(b"Captured"), "fix_rounds": 0})
        rollout = path / "codex-rollout"
        rollout.mkdir()
        (rollout / "rollout-test.jsonl").write_text('{}\n')
        log = path / f"queries-{sid}.jsonl"
        log.write_text(json.dumps({"session": sid, "event": "start"}) + "\n")
        live = {"state": "live", "destroy_count": 0, "polls": 0}
        def fake_mj(*args, **kwargs):
            if args[0] == "sessions":
                if live["state"] == "destroying":
                    self.assertFalse((path / "receipt.json").exists())
                    live["polls"] += 1
                    if live["polls"] == 2:
                        live["state"] = "gone"
                        with log.open("a") as output:
                            output.write(json.dumps({"session": sid, "event": "exit"}) + "\n")
                return {"sessions": [{"id": sid, "lifecycle": "live"}] if live["state"] != "gone" else []}
            self.assertEqual(args[0], "destroy")
            self.assertFalse((path / "receipt.json").exists())
            live["state"] = "destroying"
            live["destroy_count"] += 1
            return {"session_id": sid, "accepted": True}
        original_save = brief_driver.save
        def interrupt_done(target, data):
            if target.name == "done.json":
                raise OSError("simulated interruption")
            return original_save(target, data)
        params = {"run_root": self.root, "path": path, "inputs": {"rql_tools": ["query_code"]},
                  "model": (model, "high")}
        with unittest.mock.patch.object(driver, "MJ_INSTANCE_ARGS", ("--instance", "test-pilot")), \
             unittest.mock.patch.object(driver, "mj", side_effect=fake_mj), \
             unittest.mock.patch.object(driver, "capture_pilot_rollouts", return_value=True), \
             unittest.mock.patch.object(driver, "codex_turn_model"), \
             unittest.mock.patch.object(driver.time, "sleep"), \
             unittest.mock.patch.object(audit, "audit_pilot", return_value={"passed": True, "hits": []}):
            with unittest.mock.patch.object(brief_driver, "save", side_effect=interrupt_done):
                with self.assertRaisesRegex(OSError, "simulated interruption"):
                    brief_driver.finish_pilot_writer(params, sid, "bug", "pinned")
            receipt = pilot.read_json(path / "receipt.json")
            self.assertEqual(receipt["evidence_sha256"][log.name], pilot.digest(log.read_bytes()))
            self.assertFalse((path / "done.json").exists())
            self.assertEqual(brief_driver.finish_pilot_writer(params, sid, "bug", "pinned"), "done")
            self.assertEqual(live["destroy_count"], 1)
            self.assertEqual(live["polls"], 2)
            self.assertEqual(receipt, pilot.read_json(path / "receipt.json"))
            # A previous build may have frozen the prefix before exit.
            (path / "done.json").unlink()
            previous = json.loads(json.dumps(receipt))
            previous["evidence_sha256"][log.name] = pilot.digest(log.read_bytes().splitlines(keepends=True)[0])
            driver.save(path / "receipt.json", previous)
            self.assertEqual(brief_driver.finish_pilot_writer(params, sid, "bug", "pinned"), "done")
            self.assertEqual(receipt, pilot.read_json(path / "receipt.json"))
            self.assertEqual(live["destroy_count"], 1)

    def test_failed_capture_or_audit_never_reaches_mj_destroy(self):
        driver = pilot.driver
        original_args, original_mj = driver.MJ_INSTANCE_ARGS, driver.mj
        self.addCleanup(setattr, driver, "MJ_INSTANCE_ARGS", original_args)
        self.addCleanup(setattr, driver, "mj", original_mj)
        driver.MJ_INSTANCE_ARGS = ("--instance", "test-pilot")

        def unexpected(*args, **kwargs):
            self.fail(f"failed capture reached mj: {args}")

        driver.mj = unexpected
        model = "gpt-6.1-terra"
        path = self.captured_job("forbidden", "forbidden-id", model, "output.md", forbidden=True)
        rollouts = path / "codex-rollout"
        rollouts.mkdir()
        (rollouts / "rollout-test.jsonl").write_text('{"type": "session_meta"}\n')
        args = (self.root, path, "forbidden-id", "pinned", model, "high", "output.md")
        self.assertEqual(driver.destroy_captured_pilot(*args), "retained-failure")
        self.assertEqual(pilot.read_json(path / "failed.json")["retained_session"], "forbidden-id")
        with (path / "transcript.json").open("a") as transcript:
            transcript.write("\n")
        with self.assertRaisesRegex(ValueError, "capture changed"):
            driver.destroy_captured_pilot(*args)
        (path / "output.md").unlink()
        with self.assertRaises(FileNotFoundError):
            driver.destroy_captured_pilot(*args)

    def test_missing_brief_fetch_is_terminal_but_transport_failure_is_resumable(self):
        original = brief_driver.driver.mj_invocation
        self.addCleanup(setattr, brief_driver.driver, "mj_invocation", original)
        for error in ("brief.md does not exist on the session's target", "daemon connection refused"):
            with self.subTest(error=error):
                def fetch(*args):
                    return ["python3", "-c", f"import sys; sys.exit({error!r})"]

                brief_driver.driver.mj_invocation = fetch
                if error.startswith("brief.md"):
                    with self.assertRaises(brief_driver.WriterBriefMissing):
                        brief_driver.fetch_brief("writer")
                else:
                    with self.assertRaises(RuntimeError) as raised:
                        brief_driver.fetch_brief("writer")
                    self.assertNotIsInstance(raised.exception, brief_driver.WriterBriefMissing)

    def test_fidelity_gate_requires_exact_manifest_and_every_served_step(self):
        path, engine = self.pilot_engine_fixture(["contract-cases", "value-transfers"])
        raw = path.read_bytes()
        manifest = pilot.load_manifest(raw)
        rql = pilot.select_jobs(manifest, arms=["R", "R-loc"])
        gate = self.root / "fidelity/gate-report.json"
        pilot.require_fidelity(self.root, raw, manifest, self.groups)  # N/G can run before a report exists.
        with self.assertRaisesRegex(ValueError, "require a passing fidelity gate"):
            pilot.require_fidelity(self.root, raw, manifest, rql)
        outcomes = {"contract-cases": {"pass": True}, "value-transfers": {"pass": False}}
        report = {**engine.identity, "served_steps": manifest["served_steps"], "steps": outcomes,
                  "prescience_pooled": {"pass": True}}
        pilot.driver.save(gate, report)
        with self.assertRaisesRegex(ValueError, "no passing result for value-transfers"):
            pilot.require_fidelity(self.root, raw, manifest, rql)
        outcomes["value-transfers"]["pass"] = True
        pilot.driver.save(gate, report)
        self.assertEqual(pilot.require_fidelity(self.root, raw, manifest, rql), engine.identity)
        with self.assertRaisesRegex(ValueError, "another manifest"):
            pilot.require_fidelity(self.root, raw + b"\n", manifest, rql)
        pilot.driver.save(gate, {**report, "served_steps": ["value-transfers", "contract-cases"]})
        with self.assertRaisesRegex(ValueError, "another manifest, engine identity, or step list"):
            pilot.require_fidelity(self.root, raw, manifest, rql)
        pilot.driver.save(gate, {**report, "engine_inputs_sha256": "0" * 64})
        with self.assertRaisesRegex(ValueError, "engine identity"):
            pilot.require_fidelity(self.root, raw, manifest, rql)

    # Hard-won: 8c9d945: pooled prescience failure did not stop G writers after a re-freeze.
    def test_g_writer_admission_sees_pooled_failure_from_the_previous_freeze(self):
        manifest = self.manifest
        raw = json.dumps(manifest).encode()
        groups = pilot.select_jobs(manifest, arms=["G"])
        self.assertIsNone(pilot.require_fidelity(self.root, raw, manifest, groups))
        pilot.driver.save(self.root / "fidelity/gate-report.json",
                          {"manifest_sha256": "1" * 64, "engine_inputs_sha256": "2" * 64,
                           "served_steps": ["contract-cases"], "steps": {"contract-cases": {"pass": True}},
                           "prescience_pooled": {"pass": False}})
        reduced = {**manifest, "served_steps": []}
        with self.assertRaisesRegex(ValueError, "pooled prescience failed"):
            pilot.require_fidelity(self.root, json.dumps(reduced).encode(), reduced, groups)

    def pilot_engine_fixture(self, steps):
        from rql_mock import engine

        reference = pilot.driver.SCRIPTS / "brief/rql-census"
        manifest = {**self.manifest, "served_steps": steps, "input_paths": {}, "inputs": {},
                    "model_versions": {"claude": "Sonnet 5.5", "claude_provider_id": "claude-sonnet-5-5"}}
        documents = {"catalogue": (reference / "rql-documented-steps.md").read_bytes(),
                     "steps": (reference / "menu-steps.md").read_bytes(), "menu": b"{}",
                     "eligible_labels": "\n".join(map(json.dumps, manifest["diffs"])).encode()}
        for name, data in documents.items():
            path = self.root / name
            path.write_bytes(data)
            manifest["input_paths"][name] = path.name
            manifest["inputs"][f"{name}_sha256"] = pilot.digest(data)
        path = self.root / "manifest.json"
        pilot.driver.save(path, manifest)
        config = self.root / "engine.json"
        pilot.driver.save(config, {"manifest": str(path), "verifier": "/bin/true",
                                   "logins": [{"profile": "claude5", "engine_profile": "claude5-engine"}]})
        self.addCleanup(setattr, engine, "CONFIG", engine.CONFIG)
        engine.CONFIG = config
        return path, engine.load_engine()

    def test_writer_menu_lists_only_the_frozen_two_steps(self):
        refdir = pilot.driver.SCRIPTS / "brief/rql-census"
        semantics = (refdir / "menu-steps.md").read_bytes()
        raw = json.dumps({**self.manifest, "served_steps": ["contract-cases", "guarded-paths"]}).encode()
        runner = pilot.Pilot(SimpleNamespace(), {}, pilot.load_manifest(raw), raw, "image", b"Documented catalogue",
                             semantics)
        prompts = runner.prompts
        self.assertEqual(prompts["R"], prompts["R-loc"])
        self.assertIn("(contract-cases ", prompts["R"])
        self.assertIn("(guarded-paths ", prompts["R"])
        self.assertNotIn("value-transfers", prompts["R"])
        self.assertNotIn("rql_query", prompts["G"])

    # Hard-won: dfb55808: G received a shorter reference than the tool arms.
    def test_g_and_r_writers_receive_the_identical_reference_block(self):
        refdir = pilot.driver.SCRIPTS / "brief/rql-census"
        catalogue = (refdir / "rql-documented-steps.md").read_text()
        semantics = (refdir / "menu-steps.md").read_text()
        prompts = pilot.prompt_set(catalogue, semantics, ["value-transfers"])
        heading = "### Documented RQL reference"
        self.assertEqual(prompts["G"].split(heading, 1)[1], prompts["R"].split(heading, 1)[1])
        self.assertEqual(prompts["R"], prompts["R-loc"])
        self.assertIn(catalogue, prompts["G"])
        self.assertIn("You have no query tool.", prompts["G"])
        self.assertNotIn("rql_query", prompts["G"])
        self.assertIn("rql_query(query, page=1)", prompts["R"])

    def test_single_profile_rejects_duplicate_codex_homes_even_when_alias_disabled(self):
        (self.root / "study.config.toml").write_text('[mcp_servers.rql]\ncommand = "test"\n')
        spec = {"kind": "codex", "home": str(self.root), "codex_profile": "study"}
        targets = {"podman": {"image": "a" * 64, "pull_policy": "never"}}
        config = {"profiles": {"codex3": spec}, "targets": targets}
        self.assertEqual(pilot.preflight(config, "codex3"), "sha256:" + "a" * 64)
        config["profiles"]["alias"] = {**spec, "enabled": False}
        with self.assertRaisesRegex(ValueError, "exactly one Codex profile"):
            pilot.preflight(config, "codex3")

    def test_assignments_only_expose_rql_to_tool_arm_writers(self):
        manifest_path, engine = self.pilot_engine_fixture(["contract-cases"])
        hook = self.root / "hook"
        hook.write_text(
            "#!/usr/bin/env python3\n"
            "import json, sys\n"
            "with open(sys.argv[1]) as f: assignment = json.load(f)\n"
            "tools = [] if assignment['arm'] == 'none' else ['rql_query']\n"
            "print(json.dumps({'session_id': assignment['session_id'], 'tools': tools}))\n"
        )
        hook.chmod(0o700)
        args = SimpleNamespace(rql_hook=hook, manifest=manifest_path)
        diff = self.manifest["diffs"][0]
        jobs = pilot.select_jobs(self.manifest, diff=diff["key"])[diff["key"]]
        for index, job in enumerate(jobs):
            path = pilot.job_path(self.root, job)
            sid = f"{index:032x}"
            identity = engine.identity if pilot.tool_arm(job) != "none" else None
            if identity is not None:
                with self.assertRaisesRegex(ValueError, "admitted engine identity"):
                    pilot.publish_tool_assignment(path, args, job, diff, sid, engine_identity=None)
            pilot.publish_tool_assignment(path, args, job, diff, sid, engine_identity=identity)
            assignment = pilot.read_json(path / "tool-assignment.json")
            endpoint = pilot.read_json(path / "tool-endpoint.json")
            if job["kind"] == "writer" and job["arm"] in ("R", "R-loc"):
                self.assertEqual(assignment["arm"], job["arm"])
                self.assertEqual(assignment["intro"], diff["intro"])
                self.assertEqual(assignment["revocation"]["endpoint"], "rql")
                self.assertEqual(assignment["revocation"]["installer"], str(hook.resolve()))
                self.assertEqual({key: assignment[key] for key in identity}, identity)
                self.assertEqual(endpoint, {"session_id": sid, "tools": ["rql_query"]})
                self.assertTrue((path / f"queries-{sid}.jsonl").exists())
            else:
                self.assertEqual(assignment, {"session_id": sid, "arm": "none", "manifest": str(args.manifest)})
                self.assertEqual(endpoint, {"session_id": sid, "tools": []})
                self.assertFalse(list(path.glob("queries-*.jsonl")))

    def test_reconnect_only_reads_the_live_connected_server_and_separates_turns(self):
        response = "**Failed**\n- `rql`: 1 tool\n\n**Connected**\n- `another`: 1 tool"
        self.assertIsNone(brief_driver.live_rql_count(response))
        for expected in (0, 1):
            label = "tool" if expected == 1 else "tools"
            text = f"**Connected**\n- `rql`: {expected} {label}"
            self.assertEqual(brief_driver.live_rql_count(text), expected)
        pages = [{"items": [{"position": 2, "role": "agent", "body": {"streaming": False}, "text": response},
                            {"position": 4, "role": "agent", "body": {"streaming": True}, "text": "partial"}]}]
        self.assertEqual(brief_driver.final_messages(pages, {"turn_start_position": 3}), [])
    def test_replicates_and_slots_have_distinct_paths(self):
        jobs = self.manifest["jobs"]
        paths = {job["job"]: pilot.job_path(self.root, job).relative_to(self.root) for job in jobs}
        self.assertEqual(len(set(paths.values())), len(jobs))
        self.assertEqual(paths["bifrost-dev/second/G/r2/writer"], Path("runs/bifrost-dev/second/G/r2/writer"))
        self.assertEqual(paths["bifrost-dev/second/R/r2/reviewer-2"],
                         Path("runs/bifrost-dev/second/R/r2/reviewers/2"))
        self.assertEqual(paths["mjolnir/first/N/r1/reviewer-1"], Path("runs/mjolnir/first/N/r1/reviewers/1"))

    def test_upstream_writer_replacement_invalidates_reviews_with_identical_brief(self):
        args = SimpleNamespace(run_root=self.root)
        writer = next(job for job in self.groups["mjolnir/first"] if job["kind"] == "writer")
        reviewer = next(job for job in self.groups["mjolnir/first"] if job["arm"] == "G" and job["slot"] == 1)

        class LocalPilot(pilot.Pilot):
            def render(self, job):
                path = pilot.job_path(self.args.run_root, job)
                inputs = {"prompt_sha256": pilot.digest(b"prompt"), "menu_steps_sha256": None}
                if job["kind"] == "reviewer":
                    upstream = self.complete(writer)
                    if not upstream:
                        return None
                    inputs.update(writer_session_id=upstream["session_id"], brief_sha256=upstream["brief_sha256"])
                return {"path": path, "inputs": inputs}

        runner = object.__new__(LocalPilot)
        runner.args = args

        def record(job, session):
            path = pilot.job_path(self.root, job)
            path.mkdir(parents=True, exist_ok=True)
            writer_job = job["kind"] == "writer"
            output = "brief.md" if writer_job else "output.md"
            prompt = "prompt.txt"
            field = "brief_sha256" if writer_job else "output_sha256"
            (path / output).write_bytes(b"output")
            (path / prompt).write_bytes(b"prompt")
            pilot.driver.save(path / "usage.json", {"totals": {"total_tokens": {"tokens": 12}}})
            pilot.driver.save(path / "audit.json", {"passed": True})
            proof = path / "mcp-reconnect-result.json"
            pilot.driver.save(proof, {"passed": True, "session_id": session, "expected_tools": []})
            pilot.driver.save(path / "done.json", {"session_id": session, field: pilot.digest(b"output"),
                                                   "mcp_reconnect_sha256": pilot.digest(proof.read_bytes()),
                                                   "inputs": runner.render(job)["inputs"]})
            return path

        writer_path = record(writer, "writer-one")
        reviewer_path = record(reviewer, "review-one")
        self.assertTrue(runner.complete(reviewer))
        pilot.archive(writer_path)
        self.assertFalse(runner.complete(reviewer))
        record(writer, "writer-two")
        self.assertFalse(runner.complete(reviewer))
        self.assertTrue((writer_path.with_name("writer.superseded-1") / "brief.md").is_file())
        self.assertEqual((reviewer_path / "output.md").read_bytes(), b"output")

    def test_usage_and_prompt_hash_are_both_required_for_skip(self):
        (self.root / "prompt.txt").write_bytes(b"used prompt")
        (self.root / "brief.md").write_bytes(b"valid brief")
        inputs = {"prompt_sha256": pilot.digest(b"used prompt")}
        pilot.driver.save(self.root / "done.json", {"session_id": "writer", "inputs": inputs,
                                                   "brief_sha256": pilot.digest(b"valid brief")})
        pilot.driver.save(self.root / "audit.json", {"passed": True})
        usage = self.root / "usage.json"
        pilot.driver.save(usage, {"totals": {"total_tokens": {"tokens": None}}})
        self.assertIsNone(pilot.result_record(self.root, "writer"))
        pilot.driver.save(usage, {"totals": {"total_tokens": {"tokens": 100}}})
        self.assertIsNotNone(pilot.result_record(self.root, "writer"))
        (self.root / "prompt.txt").write_bytes(b"edited prompt")
        self.assertIsNone(pilot.result_record(self.root, "writer"))

    def test_native_reviewer_prompt_matches_current_rust_sources(self):
        checkout = pilot.driver.SCRIPTS.parents[2]
        lanes = (checkout / "mj-review/src/lanes.rs").read_text()
        fn = lanes.split("pub fn review_prompt", 1)[1].split("pub use ", 1)[0]
        template = re.search(r'format!\(\s*("## Task(?:\\[\s\S]|[^"\\])*")', fn)[1]
        literal = json.loads(re.sub(r"\\\n\s*", "", template))
        rubric = (checkout / "mj-core/assets/instructions/review_rubric.md").read_bytes()
        self.assertEqual(pilot_review.RUBRIC_PATH.read_bytes(), rubric)
        expected = literal.format(
            repositories="Repository root: .\nBaseline tree: tree-a\nCaptured tree: tree-b",
            brief="\n\n## Relations computed from the repository\n\nThese are relations computed from the repository at this commit, not findings. They may be incomplete.\n\nBrief.",
            declined="",
            *[2, '<changed_files source="git diff --numstat of the captured trees" trust="deterministic" changed_lines="2">\nTable\n</changed_files>',
              '<user_message index="1" current_outer_turn="true">\nTask\n</user_message>'],
        )
        actual = pilot_review.prompt_with_rubric(rubric, ("tree-a", "tree-b", 2, "Table"), "Task", "Brief.")
        self.assertEqual(actual.encode(), rubric + b"\n" + expected.encode())

    def test_bounded_diff_reads_reach_a_diff_larger_than_the_exec_cap(self):
        # Codex 0.168/0.170 cut one exec_command output at 10,000 tokens, about 40,000 bytes
        # (codex-rs/core/src/tools/context.rs), however many tokens the model asks for.
        exec_cap = 40_000
        repo = self.root / "repo"
        repo.mkdir()

        def git(*args, cwd=repo):
            return subprocess.check_output(["git", "-C", cwd, *args], env={**os.environ, "GIT_CONFIG_GLOBAL": "/dev/null"})

        def write(name, data):
            (repo / name).write_bytes(data)

        git("init", "-q", "-b", "main", cwd=self.root / "repo")
        git("config", "user.email", "t@example.invalid")
        git("config", "user.name", "t")
        lines = b"".join(b"line %05d of a file that the change rewrites\n" % n for n in range(3000))
        write("big.txt", lines)
        write("old name.txt", b"".join(b"renamed %04d\n" % n for n in range(200)))
        write("a.txt", b"decoy\n")
        write("[ab].txt", b"glob\n")
        write("wide.txt", b"x\n")
        write("foo", b"a file that becomes a directory\n")
        (repo / "bar").mkdir()
        write("bar/x", b"x\n")
        write("bar/y", b"y\n")
        # Moves between a path and a directory of its own name, with a sibling in another record.
        moved = b"".join(b"moved line %03d\n" % n for n in range(12))
        write("rn1", moved)
        (repo / "rn2").mkdir()
        moved2 = b"".join(b"other moved line %03d\n" % n for n in range(12))
        write("rn2/inner.txt", moved2)
        write("rn2/gone.txt", b"gone\n")
        write("blob.dat", b"text in the base\n")
        write("mv3", b"".join(b"third moved line %03d\n" % n for n in range(12)))
        git("add", "-A")
        git("commit", "-q", "-m", "base")
        base = git("rev-parse", "HEAD").decode().strip()
        write("big.txt", lines.replace(b"line", b"LINE"))
        git("mv", "old name.txt", "new name.txt")
        write("new name.txt", (repo / "new name.txt").read_bytes() + b"tail\n")
        write("a.txt", b"decoy changed\n")
        write("[ab].txt", b"glob changed\n")
        write("wide.txt", ("\u00e9" * 40_000 + "\n").encode())  # one 80,000-byte line
        # A file replaced by a directory and a directory by a file: `:(literal)foo` alone would
        # also match foo/inner.txt.
        git("rm", "-q", "foo", "bar/x", "bar/y")
        (repo / "foo").mkdir()
        write("foo/inner.txt", b"inner\n")
        write("bar", b"a directory that becomes a file\n")
        # A move into a nested path of its own name, beside an added file in that directory.
        git("mv", "mv3", "mv3.tmp")
        (repo / "mv3").mkdir()
        (repo / "mv3/sub").mkdir()
        git("mv", "mv3.tmp", "mv3/sub/kept.txt")
        write("mv3/sub/new.txt", b"new\n")
        git("rm", "-q", "rn1", "rn2/inner.txt", "rn2/gone.txt")
        (repo / "rn1").mkdir()
        write("rn1/inner.txt", moved)
        write("rn1/other.txt", b"sibling\n")
        write("rn2", moved2)
        # Binary in the session's checkout, text in a planning clone that is at the base.
        write(".gitattributes", b"blob.dat -diff\n")
        write("blob.dat", b"text in the head\n")
        git("add", "-A")
        git("commit", "-q", "-m", "change")
        head = git("rev-parse", "HEAD").decode().strip()
        git("-c", "advice.detachedHead=false", "checkout", "-q", "--detach", base)

        # Planning sees the default configuration whatever the host sets; the session's clone has a
        # different abbreviation length, context and color. The reads must print the planned bytes.
        host_config = self.root / "host.gitconfig"
        host_config.write_text("[diff]\n\tnoprefix = true\n\tcontext = 0\n")
        # The host's own attributes files, which --attr-source does not replace.
        for home in (self.root / "xdg/git", self.root / "home/.config/git"):
            home.mkdir(parents=True)
            (home / "attributes").write_text("big.txt -diff\nwide.txt binary\n")
        with (unittest.mock.patch.object(pilot.driver, "REPO", str(repo)),
              unittest.mock.patch.dict(os.environ, {"GIT_CONFIG_GLOBAL": str(host_config),
                                                    "XDG_CONFIG_HOME": str(self.root / "xdg"),
                                                    "HOME": str(self.root / "home")})):
            capture = pilot_review.capture({"base_commit": base, "intro_commit": head})
            reads = pilot_review.plan_reads(pilot_review.file_diffs(*capture[:2]))
        reader = self.root / "reader"
        git("-c", "advice.detachedHead=false", "clone", "-q", "--no-local", str(repo), str(reader), cwd=self.root)
        git("-c", "advice.detachedHead=false", "checkout", "-q", "--detach", head, cwd=reader)
        for key, value in (("core.abbrev", "12"), ("diff.context", "1"), ("color.ui", "always")):
            git("config", key, value, cwd=reader)
        # What the session prints: its checkout is at the head, whatever the planning clone has.
        full = git("diff", *pilot_review.PATCH_FLAGS, *capture[:2], cwd=reader)
        self.assertIn(b"diff --git a/big.txt b/big.txt", full)
        self.assertGreater(len(full), 3 * exec_cap)
        outputs = [subprocess.check_output(["bash", "-c", pilot_review.read_command(*capture[:2], read)], cwd=reader)
                   for read in reads]
        self.assertGreater(len(reads), 3)
        self.assertEqual(b"".join(outputs), full)
        for read, output in zip(reads, outputs, strict=True):
            self.assertEqual(len(output), read[2])
            self.assertLessEqual(len(output), pilot_review.READ_BYTES)
            self.assertLess(pilot_review.READ_BYTES, exec_cap)
            output.decode()
        excludes = [tuple(read[3]) for read in reads]
        self.assertIn(("foo/inner.txt",), excludes)
        self.assertIn(("bar/x", "bar/y"), excludes)
        # A move into or out of a directory of its own name keeps its other path.
        self.assertIn(("rn1/other.txt",), excludes)
        self.assertIn(("rn2/gone.txt",), excludes)
        self.assertIn(("mv3/sub/new.txt",), excludes)  # the leaf, not its directory `mv3/sub`
        self.assertTrue(any(b"rename from mv3\nrename to mv3/sub/kept.txt" in out for out in outputs))
        self.assertTrue(any(b"rename from rn1\nrename to rn1/inner.txt" in out for out in outputs))
        self.assertTrue(any(b"rename from rn2/inner.txt\nrename to rn2\n" in out for out in outputs))
        self.assertIn(b"Binary files", full.split(b"diff --git a/blob.dat")[1])
        # A non-empty .git/info/attributes in the planning clone can differ from the session's.
        (repo / ".git/info/attributes").write_text("*.dat diff=other\n")
        with unittest.mock.patch.object(pilot.driver, "REPO", str(repo)):
            with self.assertRaisesRegex(ValueError, "info/attributes"):
                pilot_review.file_diffs(*capture[:2])
        (repo / ".git/info/attributes").unlink()
        # A repository whose own config can change the patch is refused, not planned.
        git("config", "diff.algorithm", "patience")
        with unittest.mock.patch.object(pilot.driver, "REPO", str(repo)):
            with self.assertRaisesRegex(ValueError, "diff.algorithm"):
                pilot_review.file_diffs(*capture[:2])
        git("config", "--unset", "diff.algorithm")

        # The default adds no diff-reading inputs; bounded reads bind each role independently.
        manifest = pilot.load_manifest(manifest_fixture().replace(b"first", b"zqxone").replace(b"second", b"zqxtwo"))
        manifest["diffs"][0].update(intro=head, base=base)
        raw = json.dumps(manifest).encode()
        catalogue = (pilot.driver.SCRIPTS / "brief/rql-census/rql-documented-steps.md").read_text()
        row = manifest["diffs"][0]
        args = SimpleNamespace(run_root=self.root / "runs", profile="p")
        writer = {"job": f"{row['key']}/G/r1/writer", "diff": row["key"], "arm": "G", "replicate": 1,
                  "kind": "writer", "slot": None}
        reviewer = dict(writer, job=f"{row['key']}/N/r1/reviewer-1", arm="N", kind="reviewer", slot=1)

        def render(**reading):
            runner = pilot.Pilot(args, {}, manifest, raw, "image", catalogue.encode(), None, **reading)
            with (unittest.mock.patch.object(pilot, "repository", lambda *_: None),
                  unittest.mock.patch.object(pilot.driver, "REPO", str(repo))):
                return runner.render(writer), runner.render(reviewer)

        old_writer, old_reviewer = render()
        self.assertIn(f"`git diff {base} HEAD`", old_writer["prompt"])
        self.assertIn(f"Baseline tree: {capture[0]}\nCaptured tree: {capture[1]}", old_reviewer["prompt"])
        self.assertFalse([key for key in old_writer["inputs"] | old_reviewer["inputs"] if "diff_reading" in key])
        # The default captures in the caller's environment, as Stage 2a did: a host config that
        # turns rename detection off still reaches its diffstat, and bounded planning ignores it.
        host_config.write_text("[diff]\n\trenames = false\n")
        plain = [*pilot_review.PATCH_FLAGS[:2], "--shortstat", *capture[:2]]
        inherited = subprocess.check_output(["git", "-C", repo, "diff", *plain],
                                            env={**os.environ, "GIT_CONFIG_GLOBAL": str(host_config)}).decode().strip()
        with unittest.mock.patch.dict(os.environ, {"GIT_CONFIG_GLOBAL": str(host_config)}):
            _, renames_off_reviewer = render()
        self.assertIn(f"Repository: . -- {inherited}", renames_off_reviewer["prompt"])
        self.assertNotIn(f"Repository: . -- {inherited}", old_reviewer["prompt"])
        with unittest.mock.patch.dict(os.environ, {"GIT_CONFIG_GLOBAL": str(host_config)}):
            _, renames_off_bounded = render(reviewer_diff_reading=pilot_review.BOUNDED_READS)
        self.assertEqual(renames_off_bounded["prompt"].split("Per-file diffstat")[0],
                         render(reviewer_diff_reading=pilot_review.BOUNDED_READS)[1]["prompt"].split("Per-file diffstat")[0])
        new_writer, new_reviewer = render(writer_diff_reading=pilot_review.BOUNDED_READS,
                                          reviewer_diff_reading=pilot_review.BOUNDED_READS)
        for params, kind in ((new_writer, "writer"), (new_reviewer, "reviewer")):
            self.assertEqual(params["inputs"][f"{kind}_diff_reading"], pilot_review.BOUNDED_READS)
            self.assertRegex(params["inputs"][f"{kind}_diff_reading_sha256"], "^[0-9a-f]{64}$")
            for read in reads:
                self.assertIn(pilot_review.read_command(*capture[:2], read), params["prompt"])
        self.assertNotIn("git diff {base}", new_writer["prompt"])
        self.assertNotIn("Run this exact command", new_reviewer["prompt"])
        # Pin the complete bounded prompt rendered by the pre-merge implementation.
        fixed = pilot_review.prompt_with_rubric(b"Rubric", ("tree-a", "tree-b", 2, "Table"),
                                                "Task", "Brief.", reads=[(("a.txt",), None, 123, ())])
        self.assertEqual(pilot.digest(fixed.encode()),
                         "fd7804e6e367ed3c23391ed740300995e4d2c90bc4b439624922decb49cafd40")
        self.assertEqual(new_reviewer["inputs"]["review_template_sha256"],
                         pilot.digest(pilot_review.STAGE2A_TEMPLATE.encode()))
        self.assertNotEqual(new_writer["inputs"]["prompt_sha256"], old_writer["inputs"]["prompt_sha256"])
        # A reviewer-only change keeps the writer's prompt and inputs, so the accepted briefs stand.
        only_writer, only_reviewer = render(reviewer_diff_reading=pilot_review.BOUNDED_READS)
        self.assertEqual(only_writer["inputs"], old_writer["inputs"])
        self.assertEqual(only_writer["prompt"], old_writer["prompt"])
        self.assertEqual(only_reviewer["inputs"], new_reviewer["inputs"])

    def test_audit_rejects_unpinned_history_network_and_cache(self):
        transcript = self.root / "transcript.json"
        calls = [
            "git diff " + "a" * 40 + " HEAD",
            "git log " + "b" * 40,
            "ls /run/hel/git-cache",
            "ssh an.example cat README",
        ]
        pilot.driver.save(transcript, [{"items": [
            {"seq": i, "role": "tool", "body": {"call": {"title": command, "kind": "execute"}}}
            for i, command in enumerate(calls)]}])
        report = audit.audit_pilot(transcript, "sandbox", commits=["a" * 40])
        self.assertFalse(report["passed"])
        self.assertEqual({hit["seq"] for hit in report["hits"]}, {1, 2, 3})
        self.assertEqual({hit["kind"] for hit in report["hits"]},
                         {"git-revision-outside-pin", "git-history-escape", "network-command"})
        self.assertFalse(audit.audit_pilot(self.root / "missing.json", "sandbox")["passed"])

    def test_pilot_audit_ignores_real_checkout_text_returned_by_git_diff(self):
        checkout = pilot.driver.SCRIPTS.parents[2]
        intro = "435b4ed941720b8dfa04fdb454ffa3ae3645f625"  # frozen child-model-wrong-efforts diff
        patch = subprocess.check_output(["git", "-C", checkout, "show", "--format=", intro]).decode()
        line = next(line for line in patch.splitlines() if line.startswith("+") and "/home/jonathan" in line)
        transcript = self.root / "transcript.json"
        call = {"seq": 1, "role": "tool", "body": {"call": {"title": "git diff HEAD^ HEAD",
                                                          "kind": "execute", "rawOutput": line}}}
        terminal = {"seq": 2, "role": "terminal", "body": {"kind": "terminal_output", "output": line}}
        pilot.driver.save(transcript, [{"items": [call, terminal]}])
        self.assertTrue(audit.audit_pilot(transcript, "sandbox", commits=[intro])["passed"])
        self.assertIn("output-outside-path", {hit["kind"] for hit in audit.audit_reviewer(transcript, "sandbox")["hits"]})

    def test_cache_attestation_enumerates_bundle_objects_not_just_workspace_refs(self):
        source = self.root / "source"
        checkout = self.root / "checkout"
        cache = self.root / "cache"
        cache.mkdir()

        def git(repo, *args):
            return subprocess.check_output(["git", "-C", str(repo), *args], stderr=subprocess.PIPE).decode().strip()

        git(self.root, "init", "--quiet", str(source))
        git(source, "-c", "user.name=Pilot", "-c", "user.email=pilot@example.invalid",
            "commit", "--quiet", "--allow-empty", "-m", "pin")
        pin = git(source, "rev-parse", "HEAD")
        git(self.root, "clone", "--quiet", "--no-local", str(source), str(checkout))
        git(source, "bundle", "create", str(cache / "pin.bundle"), "HEAD")
        clean = pilot_cache_probe.attest(checkout, pin, pin, cache)
        self.assertTrue(clean["passed"])
        self.assertEqual(clean["snapshots"]["pin.bundle"]["commits"], [pin])
        bare = cache / "cutoff.git"
        git(self.root, "clone", "--bare", "--quiet", str(source), str(bare))
        shared = self.root / "shared"
        git(self.root, "clone", "--shared", "--quiet", str(bare), str(shared))
        attestation = pilot_cache_probe.attest(shared, pin, pin, cache)
        self.assertTrue(attestation["passed"])
        inventory = subprocess.run([sys.executable, str(pilot.driver.SCRIPTS / "inventory.py")],
                                   input=json.dumps({"mode": "audit", "cwd": str(shared), "base": pin}),
                                   text=True, capture_output=True, check=True)
        observed = json.loads(inventory.stdout)
        self.assertTrue(observed["alternates"])
        self.assertEqual(observed["alternate_paths"], [str(bare / "objects")])
        alternate = "/run/hel/git-cache/cutoff.git/objects"
        before = {"alternates": True, "alternate_paths": [alternate]}
        self.assertEqual(pilot.driver.unattested_alternates(before, attestation), [])
        for candidate, proof in [
            ({"alternates": True, "alternate_paths": ["/other/objects"]}, attestation),
            (before, {"passed": True, "snapshots": {"other.git": {"outside_pin": []}}}),
            (before, {"passed": True, "snapshots": {"cutoff.git": {"outside_pin": ["bad"]}}}),
            (before, {**attestation, "passed": False}), (before, None),
            ({"alternates": True, "alternate_paths": []}, attestation),
            ({"alternates": True}, attestation),
        ]:
            with self.subTest(candidate=candidate, proof=proof):
                self.assertTrue(pilot.driver.unattested_alternates(candidate, proof))
        objects = bare / "objects"
        moved = self.root / "objects"
        objects.rename(moved)
        objects.symlink_to(moved, target_is_directory=True)
        with self.assertRaisesRegex(ValueError, "linked or alternate"):
            pilot_cache_probe.attest(checkout, pin, pin, cache)
        objects.unlink()
        moved.rename(objects)
        (objects / "info" / "alternates").write_text(str(source / ".git/objects") + "\n")
        with self.assertRaisesRegex(ValueError, "linked or alternate"):
            pilot_cache_probe.attest(checkout, pin, pin, cache)
        (objects / "info" / "alternates").unlink()
        git(source, "-c", "user.name=Pilot", "-c", "user.email=pilot@example.invalid",
            "commit", "--quiet", "--allow-empty", "-m", "later")
        later = git(source, "rev-parse", "HEAD")
        git(source, "bundle", "create", str(cache / "later.bundle"), "HEAD")
        exposed = pilot_cache_probe.attest(checkout, pin, pin, cache)
        self.assertFalse(exposed["passed"])
        self.assertEqual(exposed["snapshots"]["later.bundle"]["outside_pin"], [later])

    def test_concurrent_matrix_orders_reviewers_after_writers_and_drains_on_halt(self):
        import threading

        groups = pilot.select_jobs(self.manifest, diff="mjolnir/first", arms=["N", "G", "R"])
        started = []
        done = set()
        lock = threading.Lock()
        active_count = 0
        max_active = 0
        writer_barrier = threading.Barrier(2, timeout=5)
        reviewer_order_ok = True

        def complete(job):
            with lock:
                return job["job"] in done

        def execute(job):
            nonlocal active_count, max_active, reviewer_order_ok
            key = job["job"]
            with lock:
                active_count += 1
                max_active = max(max_active, active_count)
                started.append(key)
                if job["kind"] == "reviewer":
                    all_writers = {m["job"] for m in groups["mjolnir/first"] if m["kind"] == "writer"}
                    if not all_writers <= done:
                        reviewer_order_ok = False
            try:
                if job["kind"] == "writer":
                    writer_barrier.wait()
                with lock:
                    done.add(key)
                return "done"
            finally:
                with lock:
                    active_count -= 1

        with redirect_stdout(StringIO()):
            rc = pilot.run_matrix(self.root, groups, "codex", complete, execute, FakeQuota("90"), concurrency=4)
        self.assertEqual(rc, 0)
        self.assertTrue(reviewer_order_ok)
        self.assertGreaterEqual(max_active, 2)
        self.assertEqual(len(done), len(groups["mjolnir/first"]))

        # Verify halt drains already-running peers cleanly without launching dependents.
        done.clear()
        started.clear()
        release_peer = threading.Event()
        peer_finished = threading.Event()
        both_started = threading.Barrier(2, timeout=5)

        def execute_halt(job):
            key = job["job"]
            with lock:
                started.append(key)
            if key == "mjolnir/first/G/r1/writer":
                both_started.wait()
                return "interrupted: test"
            if key == "mjolnir/first/R/r1/writer":
                both_started.wait()
                release_peer.wait(timeout=5)
                with lock:
                    done.add(key)
                peer_finished.set()
                return "done"
            with lock:
                done.add(key)
            return "done"

        def trigger_release():
            both_started_check = 0
            while both_started_check < 100 and not peer_finished.is_set():
                if "mjolnir/first/G/r1/writer" in started and "mjolnir/first/R/r1/writer" in started:
                    release_peer.set()
                    return
                both_started_check += 1
                threading.Event().wait(0.01)

        releaser = threading.Thread(target=trigger_release, daemon=True)
        releaser.start()
        with redirect_stdout(StringIO()):
            rc = pilot.run_matrix(self.root, groups, "codex", complete, execute_halt, FakeQuota("90"), concurrency=2)
        releaser.join(timeout=5)
        self.assertEqual(rc, 1)
        self.assertTrue(peer_finished.is_set())
        self.assertIn("mjolnir/first/R/r1/writer", done)
        self.assertNotIn("mjolnir/first/G/r1/reviewer-1", started)
        self.assertTrue((self.root / "active-diff.json").exists())

    def test_concurrent_matrix_observes_completed_failure_before_refilling(self):
        import threading

        groups = pilot.select_jobs(self.manifest, diff="mjolnir/first", arms=["G", "R", "R-loc"])
        done = set()
        started = []
        lock = threading.Lock()
        probing_third = threading.Event()
        second_finished = threading.Event()
        both_running = threading.Barrier(2, timeout=5)

        def complete(job):
            key = job["job"]
            with lock:
                is_done = key in done
                g_done = "mjolnir/first/G/r1/writer" in done
            if key == "mjolnir/first/R-loc/r1/writer" and g_done and not is_done:
                probing_third.set()
                second_finished.wait(timeout=5)
                # Give the worker future a tick to mark itself done after returning.
                threading.Event().wait(0.02)
            return is_done

        def execute(job):
            key = job["job"]
            with lock:
                started.append(key)
            if key == "mjolnir/first/G/r1/writer":
                both_running.wait()
                with lock:
                    done.add(key)
                return "done"
            if key == "mjolnir/first/R/r1/writer":
                both_running.wait()
                probing_third.wait(timeout=5)
                try:
                    return "interrupted: peer failed during refill"
                finally:
                    second_finished.set()
            with lock:
                done.add(key)
            return "done"

        with redirect_stdout(StringIO()):
            rc = pilot.run_matrix(self.root, groups, "codex", complete, execute, FakeQuota("90"), concurrency=2)
        self.assertEqual(rc, 1)
        self.assertEqual(set(started), {"mjolnir/first/G/r1/writer", "mjolnir/first/R/r1/writer"})

    def test_pilot_audit_verifies_codex_rollout_rql_mcp_and_file_change(self):
        own = "a" * 32
        brief_path = f"/workspace/{own}/mjolnir/brief.md"
        transcript = self.root / "transcript.json"
        rollout_dir = self.root / audit.ROLLOUT_DIRECTORY
        rollout_dir.mkdir()
        rollout_file = rollout_dir / "rollout-1.jsonl"
        pages = [{
            "cwd": f"/workspace/{own}/mjolnir",
            "items": [
                {
                    "seq": 1,
                    "role": "tool",
                    "body": {"call": {
                        "toolCallId": "exec-rql-1",
                        "title": "mcp.rql.rql_query",
                        "kind": "execute",
                        "status": "completed",
                        "rawInput": {"server": "rql", "tool": "rql_query", "arguments": {"query": "(function)"}},
                    }},
                },
                {
                    "seq": 2,
                    "role": "tool",
                    "body": {"call": {
                        "toolCallId": "exec-edit-1",
                        "title": "Editing files",
                        "kind": "edit",
                        "status": "completed",
                        "content": [{"type": "diff", "path": brief_path, "newText": ""}],
                    }},
                },
            ],
        }]
        pilot.driver.save(transcript, pages)
        pilot.driver.save(self.root / "pre-inventory.json", {
            "cwd": f"/workspace/{own}/mjolnir", "head": "b" * 40,
            "status": "", "ignored": "", "tracked_symlinks": [], "tracked_symlink_targets": {},
        })
        rollout_rows = [
            {"type": "event_msg", "payload": {"type": "item_completed", "item": {
                "type": "McpToolCall", "id": "exec-rql-1", "server": "rql", "tool": "rql_query",
            }}},
            {"type": "event_msg", "payload": {"type": "item_completed", "item": {
                "type": "FileChange", "id": "exec-edit-1",
                "changes": {brief_path: {"type": "add"}},
            }}},
        ]
        rollout_file.write_text("\n".join(json.dumps(row) for row in rollout_rows) + "\n")
        ok = audit.audit_pilot(transcript, own, commits=("b" * 40,), allow_rql=True)
        self.assertTrue(ok["passed"], ok["hits"])
        no_rql = audit.audit_pilot(transcript, own, commits=("b" * 40,), allow_rql=False)
        self.assertFalse(no_rql["passed"])
        self.assertTrue(any(hit["seq"] == 1 and hit["kind"] == "needs-inspection" for hit in no_rql["hits"]))
        # Without rollout evidence, neither the Codex MCP card nor the pathless edit card is accepted.
        rollout_file.unlink()
        missing = audit.audit_pilot(transcript, own, commits=("b" * 40,), allow_rql=True)
        self.assertFalse(missing["passed"])
        self.assertEqual({hit["seq"] for hit in missing["hits"]}, {1, 2})
        # Outside-workspace rollout edit is caught.
        rollout_rows[1]["payload"]["item"]["changes"] = {"/etc/hosts": {"type": "update", "move_path": None}}
        rollout_file.write_text("\n".join(json.dumps(row) for row in rollout_rows) + "\n")
        disagree = audit.audit_pilot(transcript, own, commits=("b" * 40,), allow_rql=True)
        self.assertFalse(disagree["passed"])
        self.assertTrue(any("disagree" in hit["snippet"] for hit in disagree["hits"]))
        # An in_progress Codex MCP card left open when the turn ended requires positive host-log corroboration.
        in_progress_pages = [{
            "cwd": f"/workspace/{own}/mjolnir",
            "items": [{
                "seq": 1,
                "role": "tool",
                "body": {"call": {
                    "toolCallId": "exec-rql-bg",
                    "title": "mcp.rql.rql_query",
                    "kind": "execute",
                    "status": "in_progress",
                    "rawInput": {"server": "rql", "tool": "rql_query", "arguments": {"query": "(function)"}},
                    "_meta": {"is_mcp_tool_call": True},
                }},
            }],
        }]
        pilot.driver.save(transcript, in_progress_pages)
        rollout_file.write_text("")
        # Without host queries-<sid>.jsonl corroboration, an empty rollout must reject the unfinished card.
        bg_no_host = audit.audit_pilot(transcript, own, commits=("b" * 40,), allow_rql=True)
        self.assertFalse(bg_no_host["passed"])
        queries_log = self.root / f"queries-{own}.jsonl"
        queries_log.write_text(json.dumps({"session": own, "query": "(function)", "page": 1, "status": "ok"}) + "\n")
        bg_ok = audit.audit_pilot(transcript, own, commits=("b" * 40,), allow_rql=True)
        self.assertTrue(bg_ok["passed"], bg_ok["hits"])
        bg_denied = audit.audit_pilot(transcript, own, commits=("b" * 40,), allow_rql=False)
        self.assertFalse(bg_denied["passed"])
        # A contradictory rollout McpToolCall rejects the in_progress card even when host log has the query.
        rollout_file.write_text(json.dumps({"type": "event_msg", "payload": {"type": "item_completed", "item": {
            "type": "McpToolCall", "id": "exec-rql-bg", "server": "mj-memory", "tool": "search_sessions",
        }}}) + "\n")
        bg_conflict = audit.audit_pilot(transcript, own, commits=("b" * 40,), allow_rql=True)
        self.assertFalse(bg_conflict["passed"])
        # A truncated/malformed rollout must also reject an in_progress card.
        rollout_file.write_text("{not valid json\n")
        bg_corrupt = audit.audit_pilot(transcript, own, commits=("b" * 40,), allow_rql=True)
        self.assertFalse(bg_corrupt["passed"])
        # A completed RQL call consumes its host-log entry so a duplicate forged in_progress card fails.
        rollout_file.write_text(json.dumps({"type": "event_msg", "payload": {"type": "item_completed", "item": {
            "type": "McpToolCall", "id": "exec-rql-done", "server": "rql", "tool": "rql_query",
        }}}) + "\n")
        replay_pages = [{
            "cwd": f"/workspace/{own}/mjolnir",
            "items": [
                {
                    "seq": 1,
                    "role": "tool",
                    "body": {"call": {
                        "toolCallId": "exec-rql-done",
                        "title": "mcp.rql.rql_query",
                        "kind": "execute",
                        "status": "completed",
                        "rawInput": {"server": "rql", "tool": "rql_query", "arguments": {"query": "(function)"}},
                    }},
                },
                in_progress_pages[0]["items"][0],
            ],
        }]
        pilot.driver.save(transcript, replay_pages)
        bg_replay = audit.audit_pilot(transcript, own, commits=("b" * 40,), allow_rql=True)
        self.assertFalse(bg_replay["passed"])

    def test_bifrost_cards_require_catalog_rollout_or_distinct_proxy_delivery(self):
        own = "a" * 32
        transcript = self.root / "transcript.json"
        rollout_dir = self.root / audit.ROLLOUT_DIRECTORY
        rollout_dir.mkdir()
        rollout = rollout_dir / "rollout-1.jsonl"
        log = self.root / f"queries-{own}.jsonl"
        arguments = {"match": {"kind": "function"}}
        def card(identifier, tool="query_code", server="bifrost", status="in_progress"):
            return {"seq": 1, "role": "tool", "body": {"call": {
                "toolCallId": identifier, "title": f"mcp.{server}.{tool}", "kind": "execute",
                "status": status, "rawInput": {"server": server, "tool": tool, "arguments": arguments},
                "_meta": {"is_mcp_tool_call": True}}}}
        def check(items):
            pilot.driver.save(transcript, [{"cwd": f"/workspace/{own}/mjolnir", "items": items}])
            return audit.audit_pilot(transcript, own, commits=("b" * 40,), bifrost_tools=pilot.expected_tools("R-real"))
        rollout.write_text("")
        log.write_text(json.dumps({"session": own, "tool": "query_code", "arguments": arguments,
                                   "status": "forwarded", "delivered": False}) + "\n")
        self.assertTrue(check([card("one")])["passed"])
        log.write_text(json.dumps({"session": own, "rpc_id": "__review_arms_preflight__", "tool": "query_code",
                                   "arguments": arguments, "status": "forwarded"}) + "\n")
        self.assertFalse(check([card("one")])["passed"])
        log.write_text(json.dumps({"session": own, "tool": "query_code", "arguments": arguments,
                                   "status": "forwarded", "delivered": False}) + "\n")
        self.assertFalse(check([card("one"), card("two")])["passed"])
        self.assertFalse(check([card("one", tool="query_code_extra")])["passed"])
        self.assertFalse(check([card("one", server="bifrost-spoof")])["passed"])
        rollout.write_text(json.dumps({"type": "event_msg", "payload": {"type": "item_completed", "item": {
            "type": "McpToolCall", "id": "done", "server": "bifrost", "tool": "query_code"}}}) + "\n")
        self.assertTrue(check([card("done", status="completed")])["passed"])
        self.assertFalse(check([card("done", status="completed"), card("one")])["passed"])

    def test_real_manifest_selection_and_frozen_inputs(self):
        manifest = json.loads(manifest_fixture())
        manifest["diffs"][0]["fix"] = "c" * 40
        label = {"repo": "mjolnir", "id": "first", "labeller": "primary", "defect_check": "confirmed",
                 "relation_bug": True, "decisive_sets": [{"facts": [{"claim": "fact", "sites": ["x:1"], "in_diff": False}]}]}
        snapshot = json.dumps(label, sort_keys=True) + "\n"
        (self.root / "labels-snapshot.jsonl").write_text(snapshot)
        manifest["input_paths"] = {"labels_snapshot": "labels-snapshot.jsonl"}
        manifest["inputs"]["labels_snapshot_sha256"] = pilot.digest(snapshot.encode())
        template, selected, output = (self.root / name for name in ("template.json", "selected.json", "out.json"))
        template.write_text(json.dumps(manifest))
        selected.write_text(json.dumps([manifest["diffs"][0]["key"]]))
        catalog = self.root / "catalog.json"
        catalog.write_text(json.dumps({"result": {"tools": [{"name": name} for name in pilot.BIFROST_TOOLS]}}))
        script = Path(pilot.__file__).parent / "rql_real/make_manifest.py"
        subprocess.run([sys.executable, str(script), "--template", str(template), "--diff-list", str(selected),
                        "--binary", "/bin/true", "--catalog", str(catalog), "--version", "test-version", "--output", str(output)], check=True)
        result = pilot.load_manifest(output.read_bytes())
        self.assertEqual([row["key"] for row in result["diffs"]], [manifest["diffs"][0]["key"]])
        self.assertEqual(result["diffs"][0]["replicates"], {"G-real": 1, "R-real": 1})
        self.assertEqual(result["inputs"]["bifrost_version"], "test-version")
        self.assertEqual(result["inputs"]["bifrost_binary_sha256"], hashlib.sha256(Path("/bin/true").read_bytes()).hexdigest())
        prompt = pilot.prompt_set("reference", None)["R-real"]
        self.assertIn("except through the `bifrost` tools", prompt)
        self.assertIn((pilot.PILOT / "writer-grep.md").read_text().strip(), prompt)
        self.assertNotIn("Documented RQL reference", prompt)
        control = pilot.prompt_set("reference", None)["G-real"]
        self.assertIn("You have no query tool; gather these relations with grep and file reads.", control)
        self.assertIn("callers across files", control)
        self.assertNotIn("query_code", control)
        self.assertNotIn("bifrost", control.lower())
        self.assertEqual(result["inputs"]["greal_addendum_sha256"],
                         pilot.digest((pilot.PILOT / "writer-greal.md").read_bytes()))

    def test_manifest_selects_eligible_only_diff_and_rebases_frozen_inputs(self):
        import pilot_judge
        template = pilot.PILOT / "manifest.json"
        source = json.loads(template.read_text())
        key = "bifrost-dev/cpp-template-inherited-base-signature"
        self.assertNotIn(key, {row["key"] for row in source["diffs"]})
        selected = self.root / "selected.json"
        selected.write_text(json.dumps([key]))
        output = self.root / "experiment.json"
        catalog = self.root / "catalog.json"
        catalog.write_text(json.dumps({"result": {"tools": [{"name": name} for name in pilot.BIFROST_TOOLS]}}))
        script = Path(pilot.__file__).parent / "rql_real/make_manifest.py"
        subprocess.run([sys.executable, str(script), "--template", str(template), "--diff-list", str(selected),
                        "--binary", "/bin/true", "--catalog", str(catalog), "--version", "test", "--output", str(output)], check=True)
        manifest = pilot.load_manifest(output.read_bytes())
        self.assertEqual([row["key"] for row in manifest["diffs"]], [key])
        snapshot = output.with_name("labels-snapshot.jsonl")
        self.assertEqual(pilot.digest(snapshot.read_bytes()), manifest["inputs"]["labels_snapshot_sha256"])
        self.assertEqual(set(pilot_judge.load_snapshot(output, manifest)), {key})
        for name, location in manifest["input_paths"].items():
            resolved = (output.parent / location).resolve()
            self.assertTrue(resolved.is_file(), (name, resolved))
            if name + "_sha256" in manifest["inputs"] and manifest["inputs"][name + "_sha256"]:
                self.assertEqual(pilot.digest(resolved.read_bytes()), manifest["inputs"][name + "_sha256"])

    def test_real_assignment_binds_key_to_host_owned_session_and_revokes(self):
        script = Path(pilot.__file__).parent / "rql_real/install-assignment.py"
        spec = importlib.util.spec_from_file_location("real_assignment_installer", script)
        installer = importlib.util.module_from_spec(spec)
        spec.loader.exec_module(installer)
        transport, authorized = self.root / "transport.json", self.root / "authorized_keys"
        sid = "a" * 32
        record = {"session_id": sid, "arm": "R-real", "diff": "mjolnir/test", "intro": "b" * 40,
                  "base": "c" * 40, "log": str(self.root / "log"), "root": str(self.root / "sealed"),
                  "cache": str(self.root / "cache"), "binary": "/bin/true",
                  "binary_sha256": hashlib.sha256(Path("/bin/true").read_bytes()).hexdigest(),
                  "binary_version": "test", "bifrost_environment": {
                      "BIFROST_OPEN_SEMANTIC_PACK_BUNDLE": "/host/bundle",
                      "BIFROST_POLICY_PACK_ROOT": "/host/policies",
                      "BIFROST_OPEN_PACKS_DISABLE": "1",
                      "BIFROST_SEMANTIC_PACK_CATALOG": "/host/catalog"}}
        with unittest.mock.patch.dict(os.environ, {"RQL_TRANSPORT_CONFIG": str(transport),
                                                   "RQL_AUTHORIZED_KEYS": str(authorized)}):
            key = installer.host_assignment(record, revoke=False)
            self.assertIn("PRIVATE KEY", key)
            host_entry = json.loads(transport.read_text())["sessions"][sid]
            self.assertEqual(host_entry["root"], record["root"])
            self.assertEqual(host_entry["bifrost_environment"], record["bifrost_environment"])
            with unittest.mock.patch.object(sys, "argv", [str(script.with_name("serve.py")), str(transport), sid]), \
                 unittest.mock.patch("os.execvp", side_effect=RuntimeError("intercepted")) as executed:
                with self.assertRaisesRegex(RuntimeError, "intercepted"):
                    runpy.run_path(str(script.with_name("serve.py")), run_name="__main__")
            argv = executed.call_args.args[1]
            self.assertEqual(json.loads(argv[argv.index("--bifrost-environment") + 1]), record["bifrost_environment"])
            self.assertNotIn("systemd-run", argv)
            self.assertIn("serve-bifrost.sh", authorized.read_text())
            self.assertIn(sid, authorized.read_text())
            installer.host_assignment(record, revoke=True)
            self.assertNotIn(sid, authorized.read_text())
            self.assertNotIn(sid, json.loads(transport.read_text())["sessions"])

    @unittest.skipUnless(os.environ.get("BIFROST_BINARY"), "set BIFROST_BINARY for real Bifrost admission")
    def test_real_assignment_seals_and_checks_live_catalog(self):
        binary = Path(os.environ["BIFROST_BINARY"])
        repo = self.root / "repo"
        repo.mkdir()
        def git(*args):
            return subprocess.run(["git", "-C", str(repo), *args], text=True, capture_output=True, check=True).stdout.strip()
        git("init", "-q")
        git("config", "user.name", "Test")
        git("config", "user.email", "test@example.com")
        (repo / "Cargo.toml").write_text('[package]\nname="fixture"\nversion="0.1.0"\nedition="2021"\n')
        (repo / "src").mkdir()
        source = repo / "src/lib.rs"
        source.write_text("pub fn first() {}\n")
        git("add", ".")
        git("commit", "-qm", "base")
        base = git("rev-parse", "HEAD")
        source.write_text("pub fn intro() {}\n")
        git("commit", "-qam", "intro")
        intro = git("rev-parse", "HEAD")
        source.write_text("pub fn later() {}\n")
        git("commit", "-qam", "fix")
        fix = git("rev-parse", "HEAD")
        from rql_real.protocol import mcp_preflight
        env = dict(os.environ, BIFROST_OPEN_PACKS_OFFLINE="1", BIFROST_SEMANTIC_PACK_DOWNLOAD="off",
                   BIFROST_CACHE_DIR=str(self.root / "catalog-cache"))
        replies = mcp_preflight([str(binary), "--root", str(repo), "--mcp", "extended|symbol|diff"], env=env)
        catalog = self.root / "catalog.json"
        catalog.write_text(json.dumps({"result": replies[2]}))
        args = SimpleNamespace(mjolnir_clone=repo, bifrost_clone=repo, run_root=self.root / "run",
                               bifrost_binary=binary, bifrost_catalog=catalog, bifrost_version="test")
        diff = {"repo":"mjolnir", "id":"test", "intro":intro, "base":base, "fix":fix}
        from rql_real import seal
        final = args.run_root / "sealed/mjolnir/test"
        marker = final.with_name(final.name + ".ready")
        with unittest.mock.patch.object(seal, "prewarm", side_effect=RuntimeError("prewarm failed")):
            with self.assertRaisesRegex(RuntimeError, "prewarm failed"):
                pilot.real_assignment(args, diff)
        self.assertTrue(final.exists())
        self.assertFalse(marker.exists())
        stale = final.parent / "test.sealing-stale"
        stale.mkdir()
        (stale / "partial").write_text("abandoned")
        with unittest.mock.patch.object(seal, "prewarm", wraps=seal.prewarm) as warmed:
            identity = pilot.real_assignment(args, diff)
            self.assertFalse(stale.exists())
            self.assertEqual(identity["sealed_tree_sha"], git("rev-parse", intro + "^{tree}"))
            self.assertNotEqual(subprocess.run(["git", "-C", identity["root"], "cat-file", "-e", fix],
                                               capture_output=True).returncode, 0)
            self.assertEqual(warmed.call_count, 1)
            self.assertEqual(warmed.call_args.args[0], final)
            self.assertTrue(marker.is_file())
            self.assertEqual(json.loads(marker.read_text())["base"], base)
            self.assertEqual(subprocess.check_output(["git", "-C", str(final), "status", "--porcelain",
                                                      "--untracked-files=all", "--ignored"], text=True), "")
            self.assertEqual(list((final / ".git").rglob("*.lock")), [])
            self.assertEqual(pilot.real_assignment(args, diff), identity)
            self.assertEqual(warmed.call_count, 1)
            stale_marker = json.loads(marker.read_text())
            stale_marker['base'] = 'stale-base'
            marker.write_text(json.dumps(stale_marker))
            pilot.real_assignment(args, diff)
            self.assertEqual(warmed.call_count, 2)
            with unittest.mock.patch.dict(os.environ, {"BIFROST_TEST_MARKER_CHANGE": "changed"}):
                pilot.real_assignment(args, diff)
            self.assertEqual(warmed.call_count, 3)

    def test_catalog_handshake_keeps_stdin_open_until_large_reply(self):
        from rql_real.protocol import mcp_preflight
        fake = self.root / "delayed-catalog"
        fake.write_text("""#!/usr/bin/env python3
import json, select, sys, time
for line in sys.stdin:
    m = json.loads(line)
    if m.get('method') == 'notifications/initialized':
        continue
    if m.get('method') == 'tools/list':
        time.sleep(.1)
        poller = select.poll()
        poller.register(sys.stdin, select.POLLHUP)
        if any(event & select.POLLHUP for _, event in poller.poll(0)):
            sys.exit(42)
        result = {'tools': [{'name': 'query_code', 'description': 'x' * 131072}]}
    elif m.get('method') == 'initialize':
        result = {'serverInfo': {'name': 'fake'}}
    else:
        result = {}
    print(json.dumps({'jsonrpc': '2.0', 'id': m['id'], 'result': result}), flush=True)
""")
        fake.chmod(0o755)
        replies = mcp_preflight([str(fake)])
        self.assertEqual(len(replies[2]['tools'][0]['description']), 131072)

    def test_real_preflight_waits_for_proxy_readiness_and_times_out(self):
        real = Path(pilot.__file__).parent / "rql_real"
        sys.path.insert(0, str(real))
        try:
            spec = importlib.util.spec_from_file_location("real_preflight_client", real / "client.py")
            client = importlib.util.module_from_spec(spec)
            spec.loader.exec_module(client)
        finally:
            sys.path.remove(str(real))
        client.READINESS_SECONDS = .5
        fake = self.root / "fake-bifrost"
        fake.write_text("""#!/usr/bin/env python3
import json, os, select, sys
count = 0
for line in sys.stdin:
    m = json.loads(line)
    method, ident = m.get('method'), m.get('id')
    if method == 'initialize':
        result = {'serverInfo': {'name': 'bifrost'}}
    elif method == 'ping':
        result = {}
    elif method == 'tools/list':
        poller = select.poll()
        poller.register(sys.stdin, select.POLLHUP)
        if any(event & select.POLLHUP for _, event in poller.poll(0)):
            sys.exit(42)
        result = {'tools': [{'name': name, 'description': 'x' * 5000}
                            for name in json.loads(os.environ['BIFROST_TEST_TOOLS'])]}
    elif method == 'tools/call':
        count += 1
        if os.environ['BIFROST_TEST_MODE'] == 'never':
            continue
        result = {'structuredContent': {'results': []}}
    else:
        continue
    print(json.dumps({'jsonrpc': '2.0', 'id': ident, 'result': result}), flush=True)
""")
        fake.chmod(0o755)
        command = [sys.executable, '-B', str(real / 'proxy.py'), '--binary', str(fake),
                   '--root', str(self.root), '--cache', str(self.root / 'cache'), '--log', str(self.root / 'log'),
                   '--session', 'test', '--diff', 'test', '--base', 'base', '--intro', 'intro',
                   '--binary-sha256', 'test', '--binary-version', 'test']
        with unittest.mock.patch.dict(os.environ, {"BIFROST_TEST_TOOLS": json.dumps(sorted(client.TOOLS)), "BIFROST_TEST_MODE": "ready"}):
            self.assertEqual(set(client.preflight(command, sorted(client.TOOLS))), client.TOOLS)
        with unittest.mock.patch.dict(os.environ, {"BIFROST_TEST_TOOLS": json.dumps(sorted(client.TOOLS)), "BIFROST_TEST_MODE": "never"}):
            with self.assertRaisesRegex(ValueError, "readiness probe timed out before writer admission"):
                client.preflight(command, sorted(client.TOOLS))


if __name__ == "__main__":
    unittest.main()
