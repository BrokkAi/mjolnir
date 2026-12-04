# Record child spawn provenance through the shared Git observer

This living ExecPlan follows `.agents/PLANS.md`.

## Purpose / Big Picture

Child benchmark tasks need their starting checkout, not their parent's previous turn or their own finished checkout. Record HEAD SHA, branch, dirty counts, repository root, linked-worktree status and capture time, plus the resolved task type, before a spawn request leaves the parent's target. Failure must be explicit and must not fail spawning. No patch contents are saved.

## Progress

- [x] Read issue and traced worker collection, MCP spawn, controller registration and store compatibility.
- [x] Extract shared Git reader and subprocess ownership into mj-core.
- [x] Carry immutable capture and resolved task type through spawn request and durable child record.
- [x] Validate Git fixtures (2), MCP serialization (41), controller registration (1), metadata preservation (1) and schema upgrades (78).
- [x] Final fixture reruns pass (2 Git, 20 worker observations).
- [x] Validate reviewed path handling and timeout cleanup (2), and daemon API propagation (1).
- [x] Complete final review, merge upstream without conflicts, and prepare publication on master.

## Context and Orientation

`mj-worker/src/work_facts.rs` collects turn-end facts using cancellable Git subprocesses. `mj-core/src/work_facts.rs` defines their serialized shape. `mj-worker-mcp/src/subagent_mcp.rs` resolves the requested child directory on the parent's target before sending a request. `mj-daemon/src/server_runtime/api.rs` converts it into `mj-session-types::RegisterSubagentRequest`; `mj-controller/src/controller/subagents.rs` stores `SubagentRecord` in `subagent_sessions.record_json`.

## Plan of Work

Move the existing reader and observer-child registry into `mj-core/src/worktree_observation.rs`, retaining worker process-scan exclusion. Reuse the exact reader for spawn, beside repository-location discovery, under a two-second total budget. Capture before submitting the durable request and retain it on retries. Add optional provenance fields to the spawn action, registration request and record. Missing capture from old workers is explicitly unavailable. Keep provenance out of mutable control-surface metadata so metadata edits preserve launch intent. Advance the store revision and compatibility floor because older strict JSON readers reject the added record field.

## Milestones

First share collection with turn-end observations and verify existing Git tests. Then wire capture from the MCP target into registration and test real Git repositories and persisted JSON. Finally commit, request review, address findings, push current branch to origin/master and inspect CI.

## Concrete Steps

From the repository root, use `mbx test -p brokk-mj-core worktree_observation` and targeted tests in brokk-mj-worker-runtime, brokk-mj-worker-mcp and brokk-mj-store outside the sandbox. Run format and compilation checks for changed crates. Never install or migrate the live instance.

## Validation and Acceptance

Real Git fixtures must show clean and dirty counts, a linked worktree's independent HEAD, and explicit non-repository failure. A deliberately stalled Git process must return timeout and be terminated. Existing turn-end Git tests must continue passing. Store tests must prove provenance survives registration and reload and older revisions are refused by the new compatibility floor.

## Idempotence and Recovery

Capture is read-only and skips optional Git index locks. Cancellation owns and terminates each subprocess. Existing records deserialize with absent provenance. Tests use temporary directories and isolated stores. No live installation is authorized.

## Interfaces and Dependencies

Use existing `Observed<WorktreeFacts>` and shared `run_bounded_observed`; `SpawnWorktree` adds capture time and `Observed<RepositoryFacts>`. Both worker and MCP depend on mj-core already. No crate is added.

## Surprises & Discoveries

The existing turn-end worktree structure has no repository root or linked-worktree flag. Preserve its format and put those extra facts in spawn provenance. Strict stored record decoding requires a breaking compatibility revision even without SQL table changes.

## Decision Log

Capture in the parent's MCP process because it has direct access to the child's requested directory on local, remote and container targets. The daemon's filesystem is not authoritative. The issue explicitly requires bounded capture; use a two-second spawn latency budget without changing unlimited turn-end observation.

## Outcomes & Retrospective

Implementation complete. Shared collection supplies spawn and turn-end SHA/branch/dirty facts without reading subjects; resolved category supplies task type. Validation has passed the Git, MCP, controller, preservation and migration checks; all targeted checks pass (144 tests across Git, worker, MCP, controller, store and API); final review is clean and publication follows this receipt.

Revision note: user additionally requested task type. Store the existing resolved accounting category in the immutable record, without a second classifier.

Updated 2026-12-04T16:55:39.489210+00:00: record validation receipts and dispatcher-based fixture correction.

Review follow-up: preserve newline-containing Git paths by reading each path as its own output, stripping only the terminator. Refuse invalid UTF-8 explicitly. Retain explicit unavailable provenance for HTTP and independent orchestrator creation, outside the spawn_worker capture scope.

Review validation: separate path outputs preserve embedded newlines and reject invalid UTF-8. Boxing pipe-draining futures keeps the four concurrent Git reads within ordinary worker stacks; the normal-stack Git tests pass.

Final review correction: canonicalize both sides of repository-path assertions so Git for Windows drive paths and Rust verbatim paths compare as the same filesystem location.

User scope correction: remove commit subjects from both turn-end and spawn observations. New HeadCommit observations contain only SHA; Git status supplies it without a log subprocess. A private optional legacy subject field preserves the exact serialized bytes of old relay events for digest verification; new captures emit only a fixed unavailable marker so older parent workers can decode completion reports, and current reports never render that field. Update report goldens and remove subject-specific concurrency tests; cover historical decoding and a large-subject commit with actual Git. This supersedes the earlier subject requirement and resolves #1748 at its source.

Subject-removal validation: 2 real-Git/path/timeout cases, 1 mailbox golden, and 18 remaining worker observation cases pass. Exact historical HEAD serialization is preserved for journal digest verification. Daemon test-fixture compilation and review are the remaining checks before publication.

Rolling-upgrade review: keep a fixed unavailable wire marker for older parent workers that require the historical subject field on child-finish mail. The shared constructor owns this compatibility representation. Extend the real-Git capture regression through the former strict HEAD decoder; no Git subject collection or subject rendering returns.

Final receipt 2026-12-04T17:22:25.471671+00:00: subject-removal checks passed (2 real-Git/compatibility/timeout tests, 1 report golden, 18 worker observation tests), affected daemon fixtures compile, and review of the subject-removal delta is clean. Historical journal content and older-parent completion admission remain compatible. Upstream history merged without conflicts; its Rust changes concern parking/replacement ownership, not the changed observation or serialization paths. Publication to master and platform CI follow this documentation commit. #1748 is resolved by eliminating subject collection; #1749 remains a separate shared-collector submodule follow-up.
