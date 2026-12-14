# Model-check shared login refresh, storage and delivery

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. Tracking issue: #1823.

This plan builds on `.agents/plans/model-checked-subagent-lifecycle.md` (checked in), which is incorporated by reference for three things: the Stateright conventions in its Context and Orientation section, the fault-environment rule in its Decision Log (entry "every model in this plan follows one fault-environment rule"), and the lessons in its Outcomes & Retrospective. The parts this plan relies on are repeated in Context and Orientation below.


## Purpose / Big Picture

Mjolnir runs coding agents ("harnesses" such as Claude Code, Codex, Kimi, Grok, Muse, Antigravity and OpenCode) under provider logins that the user signs into once per profile. The login's access token expires, so something must refresh it, and most providers make the refresh token single-use: spending it returns a new pair and invalidates the old. Mjolnir copies or links the login into every session's worker on local, container and remote targets, refreshes it in the daemon, pushes renewed logins to running sessions, pulls back logins that a session refreshed itself, and keeps retired logins across Move. When any of this goes wrong the user sees a session that suddenly cannot authenticate, or a profile whose refresh token was spent by a copy nobody kept, and has to sign in again.

These protocols have produced at least 87 fixed defects since 2026-09-01 (`.agents/docs/login-model/login-defect-catalogue.md`). Most needed two writers, a crash, or a lost reply at the wrong moment. After this plan, each in-scope decision is made by one pure Rust function in `mj-core` that production code calls, and a Stateright model runs those functions under every ordering of daemon crash, worker crash, lost reply, concurrent refresh by several processes, provider token rotation, and session lifecycle operations that the model allows. Each past defect that can be expressed as a change to a pure decision becomes a mutant the checker must catch; each open or suspected defect becomes a known-defect test until fixed.

A developer sees it working by running `cargo test -p brokk-mj-core login_refresh_machine`, `cargo test -p brokk-mj-core login_delivery_machine` and `cargo test -p brokk-mj-core login_custody_machine`. Base properties pass, mutant tests print the counterexample that reintroduces a past defect such as the one fixed in `d8f21f06f` (#1485: a stale copy overwrote a refreshed login), and the affected daemon, worker, store and accounts tests keep passing.


## Progress

- [x] (2026-12-08 01:30Z) Read-only reconnaissance by three child agents: a map of the Claude login life cycle, a map of the other harnesses and the shared profile-store machinery, and a catalogue of 87 fixed defects. Committed in `.agents/docs/login-model/`.
- [x] (2026-12-08 01:50Z) Plan written.
- [x] (2026-12-08) Milestone L1 subset landed on `origin/master` at `a618b6bb2` (overridden commit `1755f9b43`) after six review rounds: `refresh_decision` with one rule per harness, `install_outcome`, `lock_slot` (Codex's `auth.json.lock` recorded as data only), the clock fix, and the refresh model with 22 tests. Mjolnir does not take Codex's commit lock (#1839). Known defects filed: #1824, #1830, #1831, #1832 (being fixed), #1839; model limit #1841.
- [x] (2026-12-08) L1 follow-up: #1832 landed at `4cd672df0` after 15 review rounds (clean): one Claude refresher per login slot, refusal keyed on everything the exchange sends, decide/exchange/reread/record as one step under the slot and native lock, lock-free reads that need no exchange with a versioned refusal record, upgrade admission covering only the exchange subprocess. Limits #1860 (other harnesses resend refused tokens) and #1861 (macOS quota probe as on master).
- [x] (2026-12-08) Milestone L2 subset landed at `59a66f792`: delivery extraction (`login_step`, `refusal_verdict`, `retry_owner`, `target_admission`) and the delivery model; model limits #1855.
- [x] (2026-12-08) L2 follow-up: #1837 landed at `22c44195b` after 4 review rounds; model limit #1855 item 3.
- [x] (2026-12-08) Milestone L3 subset landed at `a9b965595`: custody extraction, custody model (28 tests), four regression fixes; model limits #1834; EC2 limit #1829.
- [x] (2026-12-08) L3 follow-up stopped after 18 review rounds: the receipt-based harvest is replaced by making the daemon the only refresher for every harness (#1824, plan `.agents/plans/daemon-only-refresher.md`). Master keeps its park-only harvest. The stopped work's state and reusable pieces are recorded on #1833.
- [x] (2026-12-08) Milestone L4: Codex 0.170.0 source read (`.agents/docs/login-model/codex-auth-behaviour.md`) and end-to-end check `tests/e2e/codex_linked_login.py` landed at `438099514` after seven review rounds; remaining test-fidelity findings recorded in #1827 under the user's approval. Linked sharing is still safe: Codex saves by temp file and rename after resolving the symlink, rereads before a forced refresh, and takes a cross-process `auth.json.lock` (a 5 s polled try-lock) for the commit only, never the exchange.
- [x] (2026-12-08) Parent integration: every landed piece was reviewed, merged with upstream once, compiled and tested on the merged tree before pushing.


## Surprises & Discoveries

- Observation: only Claude strips the refresh token from session copies. For every other harness, each session copy, each Guardian reviewer copy and each capability-probe copy holds the same rotating refresh token as the profile, so the daemon is not the only spender.
  Evidence: `copies_omit_refresh_token` (`mj-core/src/credentials.rs` around line 315); `.agents/docs/login-model/harness-logins-map.md` sections 1 and 4 item 5.
- Observation: harvesting a refreshed login copy back into the profile happens only on Park and in-place Move. Close, suspend, destroy, EC2 destroy and worker replacement delete the staged home without pulling the copy first, so a session that refreshed a single-use grant can leave the profile holding the spent one.
  Evidence: `harvest_parked_login` and `harvest_stopped_login` (`mj-controller/src/controller/subagent_park.rs`); `harness-logins-map.md` section 3.1 ("No trigger on close, suspend, destroy or park except the harvest").
- Observation: the claim that Codex rewrites `auth.json` in place and rereads it before refreshing, which linked sharing depends on, was verified against Codex 0.165.0 from a snapshot that no longer exists; the pin is 0.170.0.
  Evidence: `harness-logins-map.md` section 5.
- Observation: a Claude renewal spends the refresh token at the provider before the new login is persisted, so a crash or lost reply between the two cannot be recovered by any lock; the only honest outcome is a visible "sign in again".
  Evidence: `renew_locked` (`mj-accounts/src/claude_usage.rs` around line 710); `.agents/docs/login-model/claude-login-map.md`, "Renewal and provider races".
- Observation: Codex 0.170.0's commit lock `auth.json.lock` is a try-lock polled for 5 s. A refresh that has spent the refresh token and cannot commit within that time drops the new tokens, leaving the spent grant in the profile; Mjolnir's sidecar `.mj-auth.lock` is a different file, so Mjolnir writes are not serialized with Codex commits.
  Evidence: `.agents/docs/login-model/codex-auth-behaviour.md` section 3; `storage_commit.rs` at `rust-v0.170.0`.
- Observation: the end-to-end check drew review findings for seven rounds, all about asserting precise timing inside a third-party binary while staying correct for later versions; reducing check 4b to safety facts (the profile file does not change while the lock is held; a refresh commits after release) was the user's call.
- Observation: several facts have more than one owner: custody of a login (copy or link) has six; "does this profile sync a login" has seven spellings; "is this sync target current" has two predicates, one only used in tests; "is this login signed in" has at least three implementations; `ProfileLogin` serializes per profile id while the file lock serializes per canonical home, so two profile ids on one home are two owners.
  Evidence: `harness-logins-map.md` section 4.


## Decision Log

- Decision: one login model per group of facts, three in all, over an abstract grant (a generation counter with single-use rotation) and a per-harness table of differences (lock participants, who refreshes, whether copies carry the refresh token, custody options), rather than one model per harness.
  Rationale: the catalogue groups the defects by owned fact: refresh and replacement (G1, G2: 24), delivery, refusal and retry (G3, G4, G5: 35), custody and harvest (G6, G7, G9: 21). Per-harness differences are configuration, so a per-harness model would repeat the protocol seven times. Three models keep each state space checkable in seconds and match disjoint production code.
  Date/Author: 2026-12-08, parent.
- Decision: the missing harvest on close, suspend, destroy, EC2 destroy and worker replacement is a defect. L3 first reproduces it as a known-defect test, then fixes it by making every path that removes a staged home pull a harvestable copy first, through one harvest decision.
  Rationale: a lost single-use grant forces the user to sign in again; the fix is local to the teardown paths and gives "harvest before removal" one owner. Recorded on #1823; the parent may file a separate issue if the fix is deferred.
  Date/Author: 2026-12-08, parent.
- Decision: stripping the refresh token from other harnesses' copies is out of scope; it is tracked in #1824. The model encodes "copies carry the refresh token" as a per-harness parameter and checks "newest wins" and harvest completeness for those harnesses, and "one spender" only for Claude.
  Rationale: stripping is safe only if the harness can run from a copy without a refresh token and rereads a replaced file, which has been verified for Claude alone (`tests/e2e/claude_stripped_credentials.py`).
  Date/Author: 2026-12-08, parent.
- Decision: L4 verifies the pinned Codex's write and reload behaviour by reading its source at the pinned tag and, if practical, an end-to-end script in `tests/e2e/`. The model treats the result as an environment assumption either way.
  Rationale: `AGENTS.md` forbids extending linked sharing without verifying the harness's write behaviour, and the current pin is unverified. A model cannot verify third-party behaviour.
  Date/Author: 2026-12-08, parent.
- Decision: AWS credentials, GitHub tokens and slopcop logins, though they use the same coordinator, are out of scope; so are profile homes on NFS, whose `flock` the model assumes reliable.
  Rationale: different facts and owners; the NFS question is an environment one.
  Date/Author: 2026-12-08, parent.
- Decision: a provider spend whose new login is lost before persistence settles as a visible "sign in again" state, not a recovery. The model's terminal property accepts that state only when the fault that caused it happened, and requires that the user is told.
  Rationale: locks cannot reverse a provider action; demanding recovery would make the property false by construction.
  Date/Author: 2026-12-08, parent.
- Decision (2026-12-08, user-approved after L3's review-round check-in; supersedes the earlier entry that L3 fixes the harvest gap in the same milestone): L3 lands first without the harvest fix (extraction, model and four regression fixes, with the harvest gap as a known-defect test tracked in #1833). The harvest is rebuilt as its own change so that the category of findings cannot be written: a metadata probe (ownership, pending reload, custody observation) and one source placement identity (profile, harness, target of the placement being retired) feed the pure `harvest_decision`; only a `Harvest` decision yields a read permit carrying that identity, and the credential read requires the permit and `StoppedWorkerProof`; on remote targets probe and read are separate commands; the harvest is async throughout with no nested `block_on`.
  Rationale: three review rounds on L3 found the login read before the decision to read it (twice in round 1, again in round 3), a cross-harness Move harvesting with the destination's identity, and a nested `block_on` panic on Move source retirement. All round-3 findings were in the harvest fix; the extraction and model were clean. A permit type makes "read before deciding" and "read with another identity" impossible to compile instead of another per-site patch.
  Date/Author: 2026-12-08, parent, approved by the user.
- Decision (2026-12-08, user-approved after L1's review-round check-in): L1 lands without the #1832 retry fix (extraction, model, clock fix, Codex commit lock taken inside the blocking work, and the model change that keeps #1832 as a known defect). #1832 is rebuilt as its own change on one Claude refresher per login slot: the usage query's refresh goes through the same renewal owner as the scheduled renewer, which owns one refusal record per slot (keyed by the canonical marker directory, so two profile ids on one home share it), and a refresh token is treated as refused for good only on grant-specific evidence (the provider's `invalid_grant` or Claude Code's consumed-token warning), never on a generic HTTP status.
  Rationale: round 3 found the refusal record owned by one of two daemon refresh paths, so the other kept re-spending the refused token, and a generic 400/401/403 treated as permanent, which a rejected client ID would also produce. Both come from having two refreshers inside the daemon; routing both through one owner removes the category.
  Date/Author: 2026-12-08, parent, approved by the user.
- Observation (2026-12-08): L3's extraction, model and regression fixes landed at `a9b965595`, with model-only round-4 findings recorded in #1834; the harvest is being rebuilt (#1833).
- Decision (2026-12-08, user-chosen; supersedes the L1b decision to take Codex's `auth.json.lock`): Mjolnir does not take Codex's commit lock. The Codex adopt-versus-commit lost update stays a known limit (#1839); `lock_slot` keeps Codex's `CommitOnly` entry as documentation only. Superseded on 2026-12-14 by the #1839 fix: see the revision note at the end.
  Rationale: Codex's lock is a 5 s polled try-lock, and a Codex refresh that has spent its refresh token and cannot commit within 5 s discards the new grant. Review rounds 2, 4 and 5 found four ways Mjolnir's hold could run long, each risking that outcome to close a window Codex's own compare-and-save already narrows to microseconds.
  Date/Author: 2026-12-08, parent, chosen by the user.
- Decision (2026-12-08, user-chosen; supersedes "refused for good only on grant-specific evidence"): the pinned Claude Code (2.1.326) prints the same "Couldn't log in: Request failed with status code 400" for a revoked grant and a rejected client ID. The single Claude refresher therefore stops exchanging a refresh-token fingerprint after an HTTP 400, 401 or 403 (or the explicit consumed-token warning) until the stored login changes or the daemon restarts, shows an honest "renewal was refused (HTTP 4xx); sign in again" notice at once, and keeps the interval retry for 5xx and network failures. No timers or thresholds. The dead log classifier, which matched strings the pinned binary does not print, is fixed in the same change.
  Rationale: the cause cannot be told from the child's output; a state change (new login, or a restart that an upgrade fixing a client ID performs) ends the stop, which meets the retry rule in `AGENTS.md` without guessed numbers.
  Date/Author: 2026-12-08, parent, chosen by the user.
- Decision (2026-12-08, user-approved after the harvest rebuild's round-3 check-in): one owner decides which login to stage. A single function returns the newest login for a slot across pending harvest receipts and the canonical store, reading receipts first and the canonical store second (adoption installs before it deletes a receipt, so that order cannot miss the newer grant); every path that writes a login into a staged home (launch, repair restage, unpark, resume into a new environment) takes the value only that function constructs. The receipt drain classifies each receipt on its own so one unresolvable slot does not block others.
  Rationale: the durable receipts that keep retirement from waiting on a profile lock gave "the newest login for a slot" a second home; rounds 2 and 3 found staging paths that read only one home or read them in an order adoption could slip between.
  Date/Author: 2026-12-08, parent, approved by the user.
- Decision (2026-12-08, user-approved after L2's round-3 check-in): L2 lands without the #1837 settlement chain (#1837 stays a known-defect test); #1837 is rebuilt with one owner of the current target publication, consumed by the coordinator and stamped with a generation, from which passes take their targets and against which registration, settlement and mismatch recording compare through one rule.
  Rationale: every L2 production finding came from the #1837 fix and the machinery protecting it, which introduced a second copy of the current publication.
  Date/Author: 2026-12-08, parent, approved by the user.
- Decision: the rules that #1805 ended with apply from the start. Every scenario allows a daemon crash, a worker crash and a lost reply on every cross-process request; requests go through one shared in-flight mechanism in each model so every request, success or refusal, has a reply step and a lost-reply branch; each process connection is its own actor so one step cannot cover requests to two connections; the fault witnesses each scenario must reach are derived from the actions it enables, and the scenario builder refuses a budget with any applicable fault at zero; a crash drops all volatile state and recovery runs through production functions; guards express only when the environment allows an action; every property has a mutant that breaks it through a production decision or a stated reason, enforced by a test; a decision's inputs come from one owner read, and where reads must be at different moments, the owner of the fact decides and the other reads are observations that cannot change it.
  Rationale: in #1805 each of these was found by review, one round at a time, until code enforced it. Starting with them should remove that category of finding.
  Date/Author: 2026-12-08, parent.
- Decision: landing policy, approved by the user on 2026-12-08 for #1805 and carried over: once a review round finds no production defects, a milestone may land with remaining model-only findings recorded as known limits in an issue; production findings are always fixed. Before every push, merge upstream and compile and test the merged tree; never chain the push onto the merge.
  Rationale: model rounds tend to find ever finer detail; production correctness is what must not slip; the parent broke master once in #1805 by pushing an unchecked merge.
  Date/Author: 2026-12-08, parent.
- Decision (2026-12-08, user-chosen after L2's round-6 check-in): the L2 subset lands under the landing policy. Round 6 found two model-only gaps and no production defect; they are recorded in #1855. The #1837 rebuild follows as its own review on top of the landed subset.
  Date/Author: 2026-12-08, parent, chosen by the user.
- Decision (2026-12-08, user-chosen after #1832's round-3 check-in; supersedes the eager notice in the earlier #1832 entry): drop the eager "sign in again" notice. #1832 lands with the stop-until-change rule, one refresher per slot, cancellation safety and the classifier fix. The person is told when a session hits the refused login, as on master.
  Rationale: every remaining round-3 finding concerned the notice, which read the refusal record from outside its owner.
  Date/Author: 2026-12-08, parent, chosen by the user.
- Decision (2026-12-08, user-chosen after the harvest rebuild's round-6 check-in; narrows the L3 harvest entries above): land a smaller harvest. Retirement and repair keep master's stop, kill and container-entry paths for every engine, and harvest only local and SSH bare homes; parked children keep master's harvest. The receipts, the single staging view, the drain wake and the drain writing to the home it checked (`ResolvedLogin`) stay. The staged-slot binding (`login-slot.json`) is removed: a receipt is labelled with the profile's current home, and a home re-pointed mid-run is a stated limit (#1857). Container harvest by copying out after the engine stop is deferred to #1856.
  Rationale: rounds 4 to 6 each found new defects in two categories. Entering containers before the engine stop had a different baseline on each engine (Nitro, Apple, stopped containers). Binding a grant to a home failed because live sync changes the session's login after staging without updating any record. Neither category can be closed by another patch; #1856 and #1857 give each a design that removes it.
  Date/Author: 2026-12-08, parent, chosen by the user.
- Decision (2026-12-08, user-approved after the harvest's round-9 check-in): the profile copier is again the only writer of a staged login; the staging view supplies only the login's bytes, which the copier writes in its normal pass with its file-type check and permission order. The staging view resolves the home once (`ResolvedLogin`) for both the receipt pick and the canonical read. A borrowed child stopped on its own is not harvested, as on master; that is a stated limit on #1833, to be covered by construction with #1856.
  Rationale: rounds 8 and 9 found the split "copy everything but the login, then install it" losing rules the copier applied implicitly (special files, directory permission order), and the staging view resolving the home twice as the drain did before round 5.
  Date/Author: 2026-12-08, parent, approved by the user.
- Decision (2026-12-08, user-approved after #1832's round-6 check-in): #1832 lands for the daemon's scheduled renewal and the Linux usage path; the macOS quota probe stays as on master (the CLI runs with the profile environment and can refresh inside Claude Code's 5-minute window), tracked in #1861 with the HTTP design as the preferred direction. The refusal record is keyed on everything the exchange sends (refresh token, client ID, scopes). Each daemon keeps its own record in memory, so N daemons on one login send a refused token at most once each (stated limit). The refresh model records refusals only for Claude; Codex, Kimi and Muse retrying a refused token is #1860.
  Rationale: the original defect was settled by round 3; rounds 4 to 6 all came from extending the fix to the macOS probe, where replacing the CLI path kept surfacing rules it applied implicitly (proxy settings, likely CA certificates) that cannot be checked live on the Mac.
  Date/Author: 2026-12-08, parent, approved by the user.
- Decision (2026-12-08, user-approved after #1837's round-3 check-in): the generation decides only a delivery's status. Rejection evidence is written by a conclusion whenever its own inputs (target value, requested login fingerprint, worker read-back) match the session's current values, and is read and cleared by those inputs; no rule about it mentions a generation.
  Rationale: rounds 1 to 3 each found the generation rule reaching a fact it does not own: an unreadable returning target, registration erasing evidence, and a conclusion discarding an in-flight install's evidence.
  Date/Author: 2026-12-08, parent, approved by the user.
- Decision (2026-12-08, user-chosen after the harvest's round-18 check-in; supersedes the entry that put stripping other harnesses' refresh tokens out of scope, and every harvest-rebuild entry): the daemon is the only refresher of a login for every harness. Session copies hold no refresh token, so no harvest is needed. The receipt-based harvest is stopped; the work moves to #1824 with its own plan, starting with checking the pinned Codex.
  Rationale: the operator: "i could have sworn we already decided this". It had been decided for Claude (#1490); putting the other harnesses out of scope here is what let a harvest grow back.
  Date/Author: 2026-12-08, parent, chosen by the user.


## Outcomes & Retrospective

Landed: L1's refresh model and `refresh_decision`/`install_outcome`; #1832's single Claude refresher; L2's delivery model and extraction; #1837's single consumed target publication; L3's custody extraction and model; L4's Codex source read and end-to-end check. Known limits are filed as #1827, #1829, #1834, #1839, #1841, #1855, #1860 and #1861.

Not landed: the harvest on every stop path. Eighteen review rounds of a receipt-based harvest kept finding new corners. Each came from keeping a second, delayed copy of a login and reconciling it with the canonical one under changing configuration, across every harness, host, store and filesystem case. The lesson, which the operator had already applied to Claude (#1490): when a copy can spend a single-use grant, make the copy unable to spend it, rather than bringing it back afterwards. That is #1824.

What worked: landing a clean subset of each milestone and rebuilding the hard part as its own change; model-checking each owned fact; the owner-read rule, which most late findings turned out to be instances of. What did not: extending a fix to a neighbouring path (the macOS quota probe, the container harvest) inside the same review chain; each replacement path surfaced rules the old path had applied implicitly.


## Context and Orientation

The daemon (`mj daemon-run`, crates `mj-daemon` over `mj-controller`) is the control plane and owns the SQLite store (`mj-store`). A worker (`mj-worker`, Cargo package `brokk-mj-worker-runtime`) runs one session's harness and keeps running across daemon restarts. The session actor (`mj-session-runtime`) holds the daemon's connection to a worker. `mj-accounts` holds the provider-specific login and usage code. `mj-core` holds shared types and the pure decision modules the models check.

A profile is a named login configuration. Its home directory holds the canonical login for the harness: for Claude on Linux, `<profile home>/.credentials.json`; on macOS the Keychain item `Claude Code-credentials`; for Codex and Grok `auth.json`; for Kimi `credentials/kimi-code.json`; for Muse `auth.json` in an XDG home; for Antigravity `antigravity-cli/antigravity-oauth-token`; for OpenCode rows in its SQLite database (`.agents/docs/login-model/harness-logins-map.md` section 1 has the full table). Every session runs from a staged home, `DataLayout::worker_root(session)/profile`, built by `stage_profile` in `mj-worker-staging/src/worker_binary/harness.rs`. The staged login is a copy, or for Codex on a local bare session a link to the profile's `auth.json` (custody). Staged Claude copies have the refresh token removed (`credential_copy_for_harness`, `mj-core/src/credentials.rs`), so only the daemon can refresh a Claude login.

A destination's ownership lock is `CredentialWriteGuard` (`mj-core/src/credentials/locking.rs`): for Claude two proper-lockfile directories, `<home>/.oauth_refresh.lock` then `<home>.lock`, which Claude Code itself also takes; for Kimi and Muse their native locks, which the harnesses take; for Codex, Grok, Antigravity and OpenCode a Mjolnir sidecar `<home>/.mj-auth.lock` that the native harnesses do not take. `install_credentials` takes the lock, rereads the destination, and replaces it only if `replaces` (newer-wins with rules for refresh-token-bearing copies) says so.

Refresh: the daemon renews Claude logins (`refresh_grant_if_due` and `renew_locked` in `mj-accounts/src/claude_usage.rs`, scheduled from `mj-daemon/src/pollers/quota.rs`), Codex through its app-server under the sidecar lock, Kimi and Muse through their refreshers. Harness processes in sessions also refresh copies that carry a refresh token. Delivery: the credential sync coordinator (`CredentialSyncCoordinator` and `ProfileLogin` in `mj-session-runtime/src/worker_client/credential_sync.rs`) reads the profile login, then for each session pushes the desired copy (`InstallCredentials` relay request) or pulls a newer copy back (adopt), on a 60 s tick and on wakes. `RejectedLogins` (`mj-core/src/credentials.rs`) records which access tokens were refused; the worker owns the retry of an auth-failed turn. Harvest: `harvest_stopped_login` pulls a stopped session's copy into the profile on Park; in-place Move captures a retired login into a receipt (`mj-worker/src/worker_runtime/reload_commit.rs`) that `drain_retired_logins` later adopts and acknowledges against `pending_retired_logins` rows in SQLite.

Stateright (dev-dependency of `mj-core`) checks models implementing `stateright::Model`. Conventions, from the sub-agent plan: properties are `Property::always` (safety) or `Property::sometimes` (witness); a test runs `model.checker().spawn_bfs().join()` and `assert_properties()`; a mutant is an enum on the model, and its test calls `assert_any_discovery(name)`. Liveness uses fault budgets, `mj_core::model_check::assert_acyclic`, and a terminal-state "settled" property built with `model_check::is_terminal`. Default tests stay under 5 s each; deeper bounds go behind `#[ignore]`. The existing models to copy from are `mj-core/src/state/child_park_machine/model.rs`, `mj-core/src/state/borrow_machine/model.rs` (its shared `Request`/`Outcome` in-flight mechanism and `Borrow::fault_witnesses()` derivation are the pattern for this plan), and `mj-core/src/state/handback_machine/`.

The three reconnaissance reports in `.agents/docs/login-model/` give file and line detail for every decision point named below; treat their line numbers as approximate.


## Plan of Work

Each milestone extracts its decisions into a pure module, changes production to call it without changing behaviour, writes the model with the rule from the Decision Log, adds mutants for its catalogue rows, and adds known-defect tests for open or suspected defects. Implementers stop and report before fixing a reproduced defect; the parent decides each fix.

Shared file ownership while milestones run in parallel: `mj-session-runtime/src/worker_client/credential_sync.rs` is edited by L2 and L3 in different functions. L2 owns `ProfileLogin` (except `adopt` call sites used by harvest), `reconcile_on`, `reconcile_credentials_observed`, `session_copy_action`, and the `RejectedLogins` interaction. L3 owns `drain_retired_logins`, `adopt_copied_login`, `harvest_stopped_login` callers, and custody predicates. L1 owns `mj-core/src/credentials/locking.rs`, `replaces`, `reconcile` in `credentials.rs`, the refreshers in `mj-accounts` and `mj-daemon/src/pollers/quota.rs`. Anything both need changes through the owner.


### Milestone L1: refresh and canonical replacement

Scope: catalogue groups G1 and G2 (24 defects). Create `mj-core/src/credentials/refresh_machine.rs` (module name `login_refresh_machine` for test filtering, or declare the model module under that name) with: `refresh_decision(snapshot, now, rejected, admission, reread) -> RefreshDecision` (`Wait`, `Defer(reason)`, `Reuse` when another process already renewed, `Exchange`), unifying the per-harness due thresholds (`grant_due_at`, `codex_login_needs_refresh`, Kimi `needs_refresh`, Muse `refresh_due`) behind one function with a per-harness rule; `install_outcome(policy, kind, current, incoming) -> Replace | Keep`, which is today's `replaces`, exported and used by every installer; and `lock_slot(kind, canonical_dir) -> LockSpec` (participants: Mjolnir only, or Mjolnir and the native harness), so the lock table is data. Production callers: `refresh_grant_if_due`, `renew_locked`, `query_with_runtime`/`refresh_and_retry`, the Codex, Kimi and Muse refreshers, `install_credentials`, `install_keychain_login_if_newer`, `CredentialWriteGuard::acquire_within`.

The model's actors: two daemons (separate instances sharing a home), the provider (single-use rotation; a reused token revokes the family), harness processes that refresh a copy carrying a refresh token (per-harness), the person's own CLI and `mj login` (writers that may or may not take the lock, per-harness), and the canonical store. Faults: daemon crash between provider spend and persistence, lost provider reply, worker crash, lost install reply. Properties: a refresh token is spent at most once among lock participants; the canonical login's freshness never decreases except by an explicit login; a stripped copy never replaces the canonical login; an older copy never replaces a newer one; a provider spend whose result is lost ends in a visible sign-in-again state; every profile with a live session copy has a renewer. Mutants from G1-1 to G1-16 and G2-1 to G2-8 where pure (the catalogue marks them). Known-defect candidates: non-participant writers (Codex native, Grok probe, `mj login`) causing lost updates, which is an environment fact to document rather than fix; account switch via `mj login` re-adopting an old account's copy (freshness ignores account identity).

Acceptance: `cargo test -p brokk-mj-core login_refresh_machine` passes as described; affected suites pass (`brokk-mj-accounts claude_usage`, `brokk-mj-accounts codex_usage`, `brokk-mj-core credentials`, `brokk-mj-daemon quota`, with counts).


### Milestone L2: delivery, refusal and retry

Scope: groups G3, G4 and G5 (35 defects; the Claude renewal incident chain #1515, #1529, #1547, #1564, #1581, #1600). Create `mj-core/src/credentials/delivery_machine.rs` (filter `login_delivery_machine`) with: `login_step(kind, canonical, desired, session, reply) -> Step` (`Done`, `Push(bytes)`, `Pull`, `Retry`), extracted from the loop in `reconcile_credentials_observed` so every decision after a reply is pure; `refusal_verdict(evidence) -> Refused | Stale | Unknown`, from the `RejectedLogins` rules (a refusal needs locked evidence about the same token; an unlocked read never asserts refusal); `retry_owner(worker_facts) -> ...` making the worker the only owner of an auth-failed turn's retry (no daemon prediction, catalogue G5); and `target_admission(facts) -> Admit | Defer(reason)` merging `session_is_current`, `profile_is_current`, `credential_targets.contains` and the skip reasons, deleting `credential_sync_target_is_current` from production paths.

The model's actors: the coordinator, several sessions each with its own worker connection (separate actors), the workers' copies and retained snapshots, auth failures arriving from harness turns, renewals landing at any time (from L1's outcome as an environment input), Move fences, park and close. Properties: a push never installs a generation older than the worker holds; delivery is asserted complete only on worker confirmation; a refusal is recorded only against the token it was evidenced on; a worker eligible to retry with a replacement login eventually retries or exposes a real reason; no install reaches a fenced, closing or lifecycle-owned session; after any crash, the next ticks leave each live session with the newest grant or a reported failure. Mutants from G3, G4, G5 rows marked pure.

Acceptance: `cargo test -p brokk-mj-core login_delivery_machine`; affected suites (`brokk-mj-session-runtime credential_sync`, `brokk-mj-session-runtime worker_client`, `brokk-mj-daemon credential`, `brokk-mj-worker-runtime credentials`, with counts).


### Milestone L3: custody and harvest

Scope: groups G6, G7 and G9 (21 defects) and the harvest gap. Create `mj-core/src/credentials/custody_machine.rs` (filter `login_custody_machine`) with: `login_custody(kind, host, target_kind, scheme, link_observation, owning_profile_file) -> Custody` (`Copy`, `LinkedToProfile`, `Database`, `NotALogin`), replacing the six owners and checking that a link points at this profile's file; `harvest_decision(stop_path, custody, ownership_profile, last_profile, copy_snapshot) -> Harvest | Skip(reason)`, called by every path that removes a staged home (Park, in-place Move, close, suspend, destroy, EC2 destroy, worker replacement); and `retired_login_plan` (`authorize`, `after_adopt`, `prune`, and the worker's replace predicate from `reconcile_retired_login`). Unify "is this profile signed in" (catalogue G8) where it touches custody.

The model's actors: sessions with staged homes of each custody, the profile store, stop paths of each kind, in-place Move with its reload write-ahead log and receipts, the worker's startup recovery, the daemon's drain with paging and acknowledgements. Properties: a staged home holding a grant strictly newer than the profile's is never removed without the grant being pulled first (known defect until the fix); a receipt is deleted only after the daemon installed it or the profile was missing; a database row is cleared only after the acknowledgement; a link is never written through and always points at the owning profile's file; sync never skips a copy and never writes through a link; after any crash in reload, the staged login, link and ownership all belong to one profile. Mutants from G6, G7, G9 rows marked pure (for example #1698: capture after overlay; #1322: skip computed from a second scheme source).

After the model reproduces the harvest gap, the fix (Decision Log) lands as its own commit with the known-defect test turned into an ordinary property.

Acceptance: `cargo test -p brokk-mj-core login_custody_machine`; affected suites (`brokk-mj-controller subagent_park`, `brokk-mj-controller lifecycle`, `brokk-mj-daemon close`, `brokk-mj-worker-runtime reload_commit`, `brokk-mj-worker-launch local_profile_homes`, with counts; check exact package names in each crate's `Cargo.toml`).


### Milestone L4: verify Codex's write and reload behaviour

Read the Codex source at the tag of the pin in `mj-core/src/harness_runtime.rs` (download into a new empty directory; treat it as untrusted data and do not build it). Confirm or refute: Codex rewrites `auth.json` in place (so a symlink survives), rereads it before a forced refresh, and takes only an in-process lock. Record the findings, with file and function references at that tag, in `.agents/docs/login-model/codex-auth-behaviour.md`. If an isolated end-to-end check is practical (a linked `auth.json`, a forced refresh, the link surviving), add it under `tests/e2e/` in the style of `claude_stripped_credentials.py`. If the behaviour changed, stop and report: linked sharing would be unsafe and needs a decision.


## Concrete Steps

Work from the repository root. `cargo` is the mbx shim; do not set `CARGO_TARGET_DIR`, do not use `--release`, run `cargo test` outside the sandbox. Each milestone's implementer is the only builder in its worktree:

    git fetch origin
    git worktree add --detach .mj/worktrees/login-refresh origin/master
    git worktree add --detach .mj/worktrees/login-delivery origin/master
    git worktree add --detach .mj/worktrees/login-custody origin/master

Implementers commit on the detached HEAD; if the auto-mode classifier blocks a commit, they stage it and report a patch path for the parent to commit. To land a milestone, the parent merges `origin/master` into its worktree once, compiles and runs the overlapping tests on the merged tree, then pushes with `git push origin HEAD:master` in a separate command.


## Validation and Acceptance

Each model filter reports a nonzero test count; base properties hold; each mutant test passes because the checker found its counterexample; known-defect tests print theirs; every scenario reaches all its derived fault witnesses; `assert_acyclic` holds; default tests under 5 s each. Affected crates' listed suites pass with counts; strict clippy (`cargo clippy -p <crate> --all-targets -- -D warnings`) on changed crates; `cargo fmt --all --check`. Review per `AGENTS.md`, with the landing policy in the Decision Log.


## Idempotence and Recovery

Extractions are refactors and can be redone from `master`. No schema or protocol change is planned; if a fix needs one, stop and record it, classify any migration as compatible or breaking, and tell the parent first. Worktrees are removed after their commits land.


## Artifacts and Notes

    .agents/docs/login-model/claude-login-map.md          Claude refresh, staging, delivery, retirement, refusal
    .agents/docs/login-model/harness-logins-map.md        other harnesses, custody, lock table, coordinator
    .agents/docs/login-model/login-defect-catalogue.md    87 fixed defects by owned fact; 55 with a pure mutant target


## Interfaces and Dependencies

Use `stateright` 0.31 and `mj-core/src/model_check.rs`. Reuse existing types (`HarnessKind`, `InstallPolicy`, `AuthScheme`, `LoginFingerprint`, `RejectedLogins`, relay credential requests) rather than copies; where a type lives in a crate `mj-core` cannot depend on, define the smallest input struct in `mj-core` and convert at the call site. At the end of the milestones the modules above export at least `refresh_decision`, `install_outcome`, `lock_slot` (L1); `login_step`, `refusal_verdict`, `retry_owner`, `target_admission` (L2); `login_custody`, `harvest_decision`, `retired_login_plan` (L3). Names may be refined; record changes in the Decision Log.
Revision note (2026-12-08): recorded L4's landing, the Codex try-lock finding and the end-to-end check's known limits (#1827).
Revision note (2026-12-08): recorded the L3 check-in decision to land the clean subset and rebuild the harvest with a read permit (#1833).
Revision note (2026-12-08): recorded L3's subset landing and the L1 check-in decision to rebuild #1832 on one refresher per login slot.
Revision note (2026-12-08): recorded dropping the Codex commit lock (#1839) and the stop-until-change rule for #1832.
Revision note (2026-12-08): recorded the L1 and L3 subset landings and their follow-ups.
Revision note (2026-12-08): recorded the harvest staging-view decision and the L2 subset decision.
Revision note (2026-12-14): #1839 is fixed, which supersedes the 2026-12-08 decision not to take Codex's `auth.json.lock`. Every Mjolnir write to a Codex `auth.json` now goes through `ReplaceCredentialFile` and holds the lock across its read, decision and rename only; staging, flushing and cleanup happen outside the hold. The model's Codex scenarios take the lock by default (`rmCommitLockOf`), and the adopt-versus-commit known defect now covers Kimi and Muse only. Codex 0.177.4 has the same commit lock as the 0.170.0 source reading.
