# Harness logins other than Claude, and the shared machinery: reconnaissance map for #1823

Read-only. Master at `de44a8ad3`, clean, not behind `origin/master`. No builds or tests were run.

Confidence tags: **[confirmed]** I read the code or the cited text. **[likely]** follows from code I read plus a comment or commit message I did not independently check. **[possible]** a hypothesis the model could settle.

Crossings into other slices:
- Claude (`ClaudeLoginIdentity`, access-token fingerprints, `RejectedLogins` verdicts, `claude_usage`, the Keychain, `.credentials.json` stripping): the Claude child owns them. I mention them only where they share a function with other harnesses.
- Defect catalogue: I list the past fixes I met in this slice as mutant candidates (section 7). The catalogue child owns the full list.
- AWS credentials, the GitHub token and the slopcop login ride the same coordinator (`credential_sync.rs`, `reconcile_on`). I did not map them. They are separate "facts" with the same actors and could be separate models.

---

## 0. Corrections to the brief

Two of the named plans are not about provider logins:
- `profile-home-refresh-watch.md` watches `config.toml`, `models.json` and `settings.json` to refresh the model catalog (`ProfileCatalog`). It never reads a credential file. **[confirmed]** There is **no file watcher for logins**. Logins move by the 60 s coordinator tick, target publication, actor wakes, auth-failure signals, and quota reports that say `credentials_changed` (section 3.1).
- `persistent-viewer-login.md` is the phone viewer's cookie login (#1030). It is not a provider login. **[confirmed]**

`acp-login.md` and `in-tui-login-modal.md` are the interactive sign-in drivers (section 3.8).

---

## 1. Per-harness table

Marker = `HarnessKind::credential_file_name` (`mj-core/src/config/harness.rs:877`), joined to a home by `harness_authentication_marker` (`:537`).

| Harness | Login store | Freshness (`credential_freshness_ms`, `mj-core/src/credentials.rs:373`) | Native lock Mjolnir joins (`credentials/locking.rs:33`) | Refreshers of the **profile** file | Session copies carry refresh token? | Link-capable (`shares_local_login`) |
|---|---|---|---|---|---|---|
| Codex | `auth.json` | `last_refresh` | none native. Mjolnir sidecar `<home>/.mj-auth.lock` (OS file lock). Native Codex does not take it | daemon quota probe's `codex app-server` (`quota.rs:834-950`, proactive, holds sidecar); `mj login`; sync adopt; linked local sessions | yes | **yes** (LocalBare only) |
| Kimi | `credentials/kimi-code.json` (name varies by endpoint, `kimi_auth.rs`) | `expires_at` s | proper-lockfile dir `<home>/oauth/kimi-code.lock` + sentinel (60 s wait, 10 s stale, 1 s beat) | daemon (`quota.rs:1476`, `ensure_fresh_kimi_token`, half-life); `mj login`; sync adopt | yes | no |
| Grok | `auth.json`, map of grants | max `expires_at` | none native. Sidecar only | **the quota probe runs real `grok agent stdio` with `GROK_HOME` = profile home and takes no Mjolnir lock** (`quota.rs:1075`, `grok_usage.rs`); `mj login`; sync adopt | yes | no |
| Muse / MuseNative | `auth.json` (XDG home `<root>/muse`) | `providers.meta.expires_at` s | native OS lock `<home>/.auth.json.lock` (5 s native wait, Mjolnir 10 s) | daemon (`muse_usage.rs:329-380`, ahead of expiry); `mj login`; sync adopt | yes | no |
| Antigravity | `antigravity-cli/antigravity-oauth-token` | `token.expiry` | none native. Sidecar only | none refresh the profile file. The quota probe copies the file to a temp HOME and runs `agy -p /usage` there (`antigravity_usage.rs:63-95`), so any refresh `agy` does is discarded | yes | no |
| OpenCode (2.x) | SQLite `opencode.db` `credential` rows. Staged as export `.data/opencode/mjolnir-credentials.json` | none (`None`) | none; sidecar only for the export file | none. Mjolnir only reads rows read-only (`opencode_logins.rs`) | export is push-only | no |
| DSH, Mcode | none (API key in environment, `api_key_variable`) | none | none | none | n/a | n/a |

Facts:
- The auth scheme (`AuthScheme`, `harness.rs:2703`) decides whether a profile syncs: `syncs_login = NativeLogin | NativeLoginStore`. Codex custom providers (env key, inline key, Bedrock, local) become `ApiKey`, `InlineApiKey`, `AwsCredentialChain` or `NoAuthentication` by parsing `config.toml` (`auth_scheme`, `:2162`). **[confirmed]**
- Only Claude strips the refresh token from copies (`copies_omit_refresh_token`, `credentials.rs:315`). `issue-1698…` Decision Log: "Do not strip refresh tokens for non-Claude harnesses… not verified". So for every harness in this slice **a session copy is a second holder of a rotating grant** and the daemon is not the only spender. **[confirmed]**
- Daemon refreshers hold a Mjolnir lock only for Codex, Kimi, Muse (Claude is the other slice). Grok and Antigravity have no daemon refresher: their grants are refreshed only by the harness in a session or by the user's own CLI. **[confirmed]**

---

## 2. Shared machinery, structure

### 2.1 Where logins live

- Managed profile home: `ConfigLayout::profiles_dir()/<id>/<product_leaf>` (`harness.rs:640-652`, `config/layout.rs:555`). Unmanaged profile homes are the person's own (`~/.codex` etc.). The profile home **is** the canonical login file for non-Claude harnesses. **[confirmed]**
- Staged home for a session: `DataLayout::worker_root(session)/profile` (for Muse/OpenCode `profile/<leaf>`; `harness.rs:748`). Built by `stage_profile` (`mj-worker-staging/src/worker_binary/harness.rs:251`). Every session runs from its staged home on every target. **[confirmed]**
- `stage_profile` copies the login with the allowlist (`profile_configuration_entries`, `harness.rs:~160-215`: `auth.json`, Kimi `credentials`, Antigravity token), then `strip_staged_refresh_token` (Claude only), then for OpenCode writes the export. It takes **no credential lock** (no `CredentialWriteGuard` in `mj-worker-staging` or `mj-worker-launch`). **[confirmed by grep]**
- Capability probes (`mj-profile-catalog/src/profile_config.rs:624`) and Guardian reviewer homes (`mj-worker/src/acp/guardian/reviewer_profile.rs:20-130`, `copy_file` of the credential file into a temp home; Kimi gets a **symlink to the session's `credentials` dir**) make more copies. **[confirmed]** Whether a probe or Guardian harness refreshes inside such a copy is **[possible]**. If it does, a rotating token is spent in a copy nobody pulls back.

### 2.2 Custody of a login on a target ("copy", "link", "database", "env")

The same question, "how does this session hold its login and does sync touch it", is decided in these places. **More than one owner.**

1. `HarnessKind::shares_local_login` (`harness.rs:990`): Codex only.
2. `shared_profile_login` (`mj-worker-staging/src/worker_binary/install.rs:237`): link only when `HOST_RUNS_WORKERS && LocalBare && shares_local_login && NativeLogin`, and the absolute marker path resolves.
3. `ReloadCandidateManifest.shared_login` built from the same function (`mj-worker-launch/src/worker_launch.rs:443-466`); applied by `apply_committed_reload` (`mj-worker/src/worker_runtime/reload_commit.rs:300-318`).
4. On-disk fact: `session_shares_profile_login` (`mj-worker-launch/src/local_profile_homes.rs:268`) = `shares_local_login() && login path is a symlink`. It does **not** check the link points at **this** profile's file. **[confirmed]**
5. SSH host-bare variant: remote `sh` probe `[ -L "$2" ]` → `OwnedSharedLogin` (`:171-260`). Nothing in this release creates such a link on SSH targets (`shared_profile_login` is LocalBare only). The state exists for sessions staged earlier and for `mj migrate`. **[confirmed for creation sites; likely for origin]**
6. `skips_login_file_sync` (`mj-session-runtime/src/worker_client/credential_targets.rs:158`) = `!scheme.syncs_login() || ownership == OwnedSharedLogin || session_shares_profile_login(...)`. Three predicates OR-ed.
7. `ProviderAuthCache::refresh` (`mj-daemon/src/pollers/provider_auth.rs:19`) supplies the scheme map to the poller. Re-validation (`credential_sync_target_is_current`, `credential_targets.rs`) recomputes it with `credential_sync_targets` from `auth_scheme()` instead. Two sources for one predicate; they agree only because both read the same `config.toml` (the #1322 defect was exactly this, fixed in `provider_auth.rs:196`).
8. `credentials::copied_login_relative_path` and `harvestable_login_bytes` (`credentials.rs:1790-1855`) decide which copies are harvestable. They skip symlinks (`:1818`).
9. `profile.auth_scheme().uses_native_login_file()` appears in launch (`worker_launch.rs:~500`), `adopt_copied_login` (`credential_sync.rs:3280`), `current_profile_login` (`pollers/credential_sync.rs:130`), `harness_is_authenticated_with` and `profile_login::status`. "Is this profile logged in" has at least three implementations (`profile_login::status` `:30-130`, `harness_auth.rs:30-80`, `harness_is_authenticated_with_executor`). They differ (Kimi also accepts `credentials` as a file, Claude asks the CLI).

Where each custody holds, and which writers go through it:
- **Copy** (containers, Podman, EC2, SshBare, SshHostBare staged homes, every non-Codex local session): the staged file is private to the worker. Writers: the harness in the session, worker `InstallCredentials` (sync push), `reconcile_retired_login`.
- **Link** (Codex, LocalBare only): `<staged>/auth.json -> <profile home>/auth.json`. Writers to the single file: sessions' Codex processes (through the link), the daemon's Codex quota probe, sync adopt, `mj login`, the person's own Codex. `refuse_symlinked_token` makes any Mjolnir **write through the link refuse** (`credentials.rs:170`, called by `write_credential_file:587` and `install_credentials`). **[confirmed]**
- **Database** (OpenCode): staged export file, imported at each bridge start, reconciled per integration; sync only pushes (`stored_logins_push`, `credential_sync.rs:3688`), never pulls.

### 2.3 The ownership lock

`CredentialWriteGuard` (`mj-core/src/credentials/locking.rs:21-95`). The slot is the canonicalized directory of the marker (symlinks and aliases resolve to one owner; test `:614` pins it; Kimi uses marker dir's parent):

| Kind | Lock | Participants |
|---|---|---|
| Codex, Grok, Antigravity, OpenCode, Dsh, Mcode | `<home>/.mj-auth.lock`, `flock` via `FileLock`, no wait limit | Mjolnir only. The native harness never takes it |
| Muse | `<home>/.auth.json.lock`, 10 s budget | Muse itself and Mjolnir |
| Kimi | `<home>/oauth/kimi-code.lock` dir, 60 s budget, 10 s stale, 1 s heartbeat | Kimi itself and Mjolnir |
| Claude | two proper-lockfile dirs | other slice |

Every taker (all in non-test code):
1. `install_credentials` (`locking.rs:171-215`) for `install_credentials_if_newer` (canonical, policy `Canonical`) and `install_session_credentials` (policy `SessionCopy`). Called by:
   - daemon `LoginAccess::install_if_newer` (`credential_sync.rs:2381`), reached from `ProfileLogin::adopt` (pull) and `adopt_copied_login` (park harvest, retired logins);
   - worker `apply_install_credentials` (`mj-worker/src/worker_runtime/unix/requests.rs:629-672`) for pushes. OpenCode skips it and uses plain `write_credential_file`.
2. Codex quota probe (`quota.rs:862`, re-acquired at `:909` after a failed rotation). It holds the guard across the expiry decision and every app-server RPC.
3. Kimi refresher (`quota.rs:1476`), Muse refresher (`muse_usage.rs:353`), Claude paths (other slice).
4. `read_login_under_native_lock` (`credentials.rs:747`), used by `ProfileLogin::read` only for Claude when an auth failure triggered the pass.

**Non-takers that read or write the same file:** `stage_profile`, `harvest_stopped_login`'s plain read, `capture_retired_login`, `reconcile_retired_login`'s write (`atomic_private_write`, `reload_commit.rs:942`), `ReadCredentials` and `CredentialState` on the worker, `mj login`/`acp_login` (the harness CLI writes), `detach_codex_auth_symlink` (`mj-controller/src/migrate/rewrite.rs:7`), Grok quota probe, Antigravity probe, the person's own CLIs, and each session's harness for harnesses without a native lock Mjolnir joins (Codex, Grok, Antigravity).

In-process serialization on top of the file lock: `ProfileLogin.decide` mutex (`credential_sync.rs:2462`), keyed by **profile id**, not by slot. Two profiles that share one home (a Codex profile and a `codex-ds` overlay profile, or two profile ids on one home) have separate mutexes and separate cached readings and share only the file lock. **[confirmed]** The sync's per-session `SessionSteps` serialize delivery results per session (`:431-500`).

### 2.4 Actors

| Actor | Durable | Volatile |
|---|---|---|
| Daemon (control plane) | `pending_retired_logins` DB rows; profile files it wrote; session records (`last_profile`, target) | `ProfileLogin.current` (last reading), `RejectedLogins` (verdicts, delivery registry, held logins: `credentials.rs:1163`, in memory, **lost on daemon crash**), `CredentialWakes` (epoch, probe cache), coordinator queue and `scoped`, `JobHold`, `SessionSteps`, `previous_targets`, published `credential_targets` |
| Worker (data plane) | staged `auth.json` (or export), `retired-logins/<op>.json`, `pending-reload.json`, `launch.json`/`ownership.json` | `ClaudeLoginIdentity` observation (`observe_file`), in-flight request state |
| Harness process in session | its own credential file and native lock files | its in-memory token cache |
| Other daemon (separate `--instance`) | shares profile files if its profile home path is the same | its own volatile state; nothing is shared except the file lock |
| Person's own CLIs | the profile file, native locks | |

Daemon crash drops every volatile entry above. The 60 s tick rebuilds the passes. A refusal verdict recorded in `RejectedLogins` is lost and becomes "unknown". **[confirmed]**

---

## 3. Decision points (what each reads, writes, locks; who can interleave)

Interleavers key: **D** daemon crash/restart; **W** worker crash; **H** harness rewrites its own file; **S** two sessions share one login; **M** Move between profiles; **I** another daemon instance sharing the login home.

### 3.1 Coordinator pass (the sync)

Entry: `CredentialSyncCoordinator::spawn_with_registry` loop (`credential_sync.rs:568-870`). Triggers: 60 s tick (`SYNC_INTERVAL`, `credentials.rs:50`); target list publication changes (queues only the changed sessions via `scoped`); `CredentialWakes::take` (an actor refused a job while leased or reconnecting); `sync_profile_now` from quota reports with `credentials_changed` (`pollers` → `delegation/policy.rs:659,681`) and from auth-failure signals (`pollers/credential_sync.rs:90`); `PassEvent::Pulled`. **No trigger on close, suspend, destroy or park** except the harvest below.

Per pass, `reconcile_profile_observed` (`:1075`):
1. `ProfileLogin::refresh` (`:2487`): under `decide`, read the profile login **without** the Mjolnir lock (`read_canonical_login`, `:2633`, plain `read_credential_file`); publish. (Claude-only: reads under native lock when an auth failure triggered the pass.)
2. `begin_delivery`: record fingerprint in `RejectedLogins`.
3. For each target, concurrently (`FuturesUnordered`): `reconcile_target` (`:1505`) → `reconcile_session` → queue `CredentialSyncJob` on the session actor → inside the actor's connection: `hold.start()`, `target_is_current` (`:1477`, production = `RuntimeState::credential_target_is_current`, `mj-daemon/src/daemon/owner.rs:909`), `run_work` (`:2782`):
   - drain retired logins for this session (section 3.5);
   - `reconcile_on` (`:2847`): batched reads (`CredentialState`, skills, GitHub, slopcop), then `reconcile_credentials_observed` (`:3426`).
4. `reconcile_credentials_observed` loop (the login state machine; **impure**):
   - read session snapshot (relay `CredentialState`; a lost reply is an `Err`, no state change);
   - `session_copy_action` (`:3639`) = `reconcile` (`credentials.rs:546`) refined for Claude;
   - **Push**: `InstallCredentials` RPC → worker takes lock, reread, `replaces`, `write_credential_file` (temp+rename), read-back, reply. If the reply fingerprint differs: loop with the observed snapshot if a Pull is now right, else `login_install_mismatch` (records delivery concluded).
   - **Pull**: `ReadCredentials` RPC (unlocked read on the worker) → validate → (Claude: refuse a stripped copy) → `ProfileLogin::adopt` (`:2614`): `decide` mutex → `install_if_newer` (lock, reread, `replaces`, atomic write) → if changed, re-read and republish, `PassEvent::Pulled` → coordinator enqueues a full pass (fan-out to other sessions).
   - on every repeat the loop rereads the profile after a changed snapshot. No lock spans an RPC.
5. Results go to `RejectedLogins::end_delivery` and `finish_pass`.

Write order for a pull, and its crash points:
- (a) worker has the newer copy; daemon reads it; **D** before adopt → nothing lost; the next tick repeats.
- (b) daemon writes the profile file (rename) → crash before `PassEvent::Pulled`/fan-out → **other sessions keep the old grant until the next tick (≤60 s)**. With a single-use rotating refresh token, any other copy that refreshes in that window spends a spent token. Window exists by design. **[confirmed code; the consequence is an environment assumption, section 6c]**
- (c) a **H** rewrite of the profile file between the daemon's reading and its adopt is caught by the reread under lock (`replaces`), and the `installed.snapshot != current || incoming != session` ensure at `credential_sync.rs:3532-3538` forces progress.

Push crash points: worker rename happens after validation; **W** during `atomic_write` leaves a temp file and the old file (assumed from `atomic_write`; I did not read it); **D** after the worker applied but before the reply → the next pass sees `session == desired` and returns `None`.

Concurrency facts:
- **S**: two sessions of one profile both refresh their copies. Pass reads the profile once, then races pulls. Order among pulls is decided by `adopt` under the lock plus freshness. A session that holds the pre-rotation grant while the other session's rotated grant is not yet pulled is the exposure window (see 6c).
- **M**: `target_is_current` uses `PollableWorkerInputs::session_is_current` (`owner.rs:34-80`): session in id list, `!worker_is_owned`, no close in progress, the move record unchanged, **`!move_fences_in_place_credentials`** (`owner.rs:29`: `op.in_place && fenced && !handoff_complete`), environment-owner and ancestor records unchanged, config unchanged for this profile; plus `CredentialWakes::profile_is_current` (remote ownership probe fresh) and `credential_targets.contains(target)`. The check runs once at job start. The actor connection then belongs to the job, so a Move's own lease waits for it; the canonical reading may be older than the push, which the worker's newer-wins install tolerates. **[confirmed]**
- **I**: the other instance's coordinator is independent; the file lock is the only shared fact. Codex native processes and the person's CLI are not on that lock.
- The pass reads the canonical login **before** the job reaches the actor's connection, so a long queue makes the reading stale. Safe only because installs are newer-wins and pulls reread under lock. **[confirmed]**

Second predicate for target currency: `credential_sync_target_is_current` (`credential_targets.rs`, reloads config and DB) is used by `target_is_current` only when `runtime` is `None` (tests, `spawn()`). In production only the daemon-owned one runs (`CredentialSyncCoordinator::spawn_guarded`, `delegation/policy.rs:297`). **[confirmed]** The first of the two could be deleted or made test-only; it is a second predicate for the same question.

### 3.2 Install policy

`replaces(policy, kind, current, incoming)` (`locking.rs:118-136`) is pure and has the policies `Canonical` and `SessionCopy`. `reconcile(canonical, session)` (`credentials.rs:546`) is pure. Rule: equal fingerprint = none; both fresh and different = later wins; one lacks freshness = the other wins; neither = none. Ordering uses **freshness only, never account identity**. **[confirmed]** If `mj login` switches the account of a profile and a session's copy of the old account has a later freshness field, the sync would pull the old account back over the new login. Whether this is reachable depends on each provider's freshness field: Codex `last_refresh` from `mj login` is "now", later than any older copy. **[possible]** for Grok and Kimi (expiry-ordered fields). Ask the model.

### 3.3 Daemon-owned refreshers (Codex, Kimi, Muse)

- **Codex** (`quota.rs:834-950`): environment is `CODEX_HOME=<profile home>` (`configure_profile_home_environment`). Under the sidecar lock: read file; `codex_login_needs_refresh` (`quota.rs:1279-1315`: margin = max(1 h, a tenth of the token's life)); if due, `codex_usage::refresh_login_with_cache_root` (the app-server refreshes and **Codex writes `auth.json` itself**); then the usage RPC; lock released; the report's `credentials_changed` triggers `sync_profile_now`. A **H** write (Codex's own save) happens while the sidecar is held. Native Codex processes elsewhere (linked sessions, the person's CLI) do not wait for it. A failed rotation drops the client and retries without the old cached process (#1224 path).
- **Kimi** (`quota.rs:1476`, `ensure_fresh_kimi_token`): native-compatible lock, reread under lock, post: single-use refresh; on 401/403 re-read once after 100 ms. Writes the file via its own save.
- **Muse** (`muse_usage.rs:329-380`): native lock, reread, `refresh_grant`, `save_login`.
- **Grok, Antigravity**: none. The Grok probe runs the harness against the profile home without a Mjolnir lock (so Grok may rewrite `auth.json` while an adopt holds `.mj-auth.lock`). **[confirmed no lock; the write behavior of Grok is unknown]**
- Cross-daemon: two daemons' refreshers contend on the same file lock; the reread after the lock is the correctness argument (#1485, tested `quota/tests.rs:489`).

### 3.4 Staging and delivery to targets

`prepare_worker_files_for` (`mj-worker-launch/src/worker_launch.rs:190-640`):
1. `stage_profile_with_catalog` into a temp dir (login copied unlocked, Claude stripped, OpenCode export written).
2. Claude Keychain staging (other slice).
3. `shared_login = shared_profile_login(profile, backend)` (`:443`).
4. By `WorkerFilePreparation`:
   - Every kind below except `StageCandidate` installs the current worker binary before any live file, unless the caller already did (#2185).
   - `Install`: LocalBare = `mkdir`, `install_local_profile_stage` (copy every entry, **then** `link_shared_login`: `remove_file` then `symlink`), `cp` launch/ownership/peer. Container and SSH targets: upload via tar over `podman cp` / SSH, no link. A **D** or **W**-equivalent crash between the copy and the link leaves the session with a private copy that sync will then treat as a copy (stale vs profile), until the next staging; between `remove_file` and `symlink` the staged home has **no login** (a harness start in that window sees none). **[confirmed]**
   - `RefreshProfile`: clear allowlisted paths, then install; records `staged_profile.login` (`LoginFingerprint::read_file`) only when it is a copy.
   - `StageCandidate`: see 3.5.
5. Remote and container targets get later logins only through the sync push (`InstallCredentials` over the relay) and carry the grant out only through the sync pull or park/Move harvest.

Takeaway: the profile file is read by staging, probe staging and Guardian staging with no lock. Whether a Codex quota probe's truncating save can produce a short copy is **[possible]**: Codex's save mode is **[likely]** `OpenOptions::truncate(true).write` in place (the code comment at `harness.rs:984-990` asserts "rewrites the file in place"), and stage copies with `std::fs::copy` and no JSON validation (`copy_profile_entry_within`). I did not read the Codex source for 0.170.0.

### 3.5 In-place Move, restart, reload (#1698, #1699, #1700)

Daemon side `mj-controller/src/controller/move_session.rs:~4700-5120`, worker side `mj-worker/src/worker_runtime/reload_commit.rs` and `unix/dispatch.rs:1470-1530`. Write order with crash points:
1. Daemon: `prepare_worker_files_for(StageCandidate)` uploads `reload-candidates/<id>/{profile,launch.json,ownership.json,manifest.json}` (no live file touched).
2. Daemon: `record_pending_retired_login(session, {operation_id, source_profile_id, harness, store_id})` (**durable DB row; written only when `copied_login_relative_path(previous harness)` is some**). This row is the only authority for adopting a worker-supplied receipt.
3. Daemon: `RestartHarnessInPlace` RPC. Worker: retire the source bridge (process group reaped; a failure refuses the reload).
4. Worker `commit_pending_reload` (`reload_commit.rs:124`): `sync_tree(candidate)` → **`capture_retired_login`** (read source harness home login, if harvestable, write `retired-logins/<op>.json` with `atomic_private_write`) → write `pending-reload.json` (the commit point; atomic) → relay `mark_in_place_harness_committed`.
5. Worker `apply_committed_reload` (`:203-360`): validate candidate; read the receipt; clear paths; copy overlay; **relink shared login** (`remove` then `symlink`); `reconcile_retired_login` (replace the staged login with the retired grant when it is a regular file and the retired grant is not older: `credential_copy_for_harness` for Claude; skipped when `shared_login` is set or a path component is a symlink); write `ownership.json` and `launch.json` (atomic); `remove_file(pending-reload.json)`; retire the candidate.
   - Crash anywhere after 4: boot roll-forward `roll_forward_pending_reload_if_any` (`:464`) replays step 5 from the candidate (idempotent per the plan; the candidate is only renamed away after `pending-reload.json` is gone).
6. Daemon: after `Started`, `drain_retired_logins` (`credential_sync.rs:3313`, also from `run_work`): page `ReadRetiredLogins` (empty while `pending-reload.json` exists, `reload_commit.rs:793`), authorize each receipt by `(operation_id, source_profile_id, harness, store_id)`, `adopt_copied_login` (`install_if_newer`, ordered by `reconcile`), **ack** (worker verifies fingerprint then deletes), then clear the DB row. `may_prune` deletes rows whose receipts never appear only when the scan was not deferred (worker protocol ≥ 93, no RPC failure, no active Move with that op).
7. Same-profile reload with the link: `manifest.shared_login` makes `reconcile_retired_login` a no-op; the session keeps the link, no receipt is needed.

Interleavers: **D** between any two daemon steps (the DB row and the worker's WAL are the recovery state); **H** between harvest and bridge exit: closed by "reap before capture" and the receipt being captured once, pre-WAL; two Moves of sessions sharing one profile are separate operations with separate receipts; adoption is newest-wins so order is not important.

What is **not** covered by a harvest: `harvest_stopped_login` (`subagent_park.rs:322`) runs only on the **park** path (`:280`) and `Move`. Close, suspend, destroy, EC2 host destroy, crash recovery and worker replacement have no pull of the copied login. **[confirmed by grep: the only callers are `subagent_park.rs:280` and the Move drain]** So for Codex, Kimi, Grok, Muse and Antigravity a refreshed copy that has not been pulled by the 60 s tick is lost when its home is removed. Claude's stripping avoids this; the others rely on the tick.

### 3.6 Quota-driven moves

`pollers/quota.rs` and `profile_scheduler` pick a destination and run an in-place or full Move (`weekly-quota-profile-move.md`, `quota-move-child-safety…`). For the login they reduce to 3.5 (same harness or cross harness) plus a Move to a profile on a different home: staging reads the **destination** profile's file, links (Codex LocalBare) to the destination file, and the sync's `skips_login_file_sync` is recomputed from the new `last_profile` (the fence in 3.1 covers the window). The Claude load-balancing the user approved (`mj move` across `claude*`) is the Claude slice. For non-Claude harnesses a quota move to another account has the same effect as any profile change: the old copy is retired (harvested into the **source** profile, correct), the new profile's login is staged.

### 3.7 Park harvest

`harvest_stopped_login` (`mj-controller/src/controller/subagent_park.rs:322-470`): after the worker stops, reads the staged file (local read; or remote `sh` that reads ownership + file, refusing symlinks), checks `ownership.json.profile_id == last_profile`, then `adopt_copied_login`. Failures are logged and Park proceeds (`:474-490`). Needs the worker stopped, which is why it is safe to read unlocked. **[confirmed]**

### 3.8 Interactive login (`mj login`, TUI modal)

`mj-accounts/src/harness_login.rs:19` `login`: reads a fingerprint before, runs the ACP login (`acp_login.rs`) or the pinned CLI, or `store_claude_setup_token`, then prints whether the fingerprint changed. The harness CLI writes the profile file directly with `<HOME_ENV>=<profile home>`. **No Mjolnir lock.** No push to the daemon. Live sessions take the new login at the next sync tick (≤60 s) "while the daemon is running" (message at `:225-243`). Cancellation kills the child (`kill_on_drop`, `preparation_cancellation`). The TUI modal and the daemon's terminal operations run the same function in a terminal process. **[confirmed]** Interleavers: sync adopt (holds sidecar) vs `mj login` (not on it) on Codex, Grok, Antigravity. The reread-under-lock argument does not cover a write by a non-participant.

### 3.9 `mj migrate` link detachment

`detach_codex_auth_symlink` (`mj-controller/src/migrate/rewrite.rs:7`) replaces a session's Codex link by a copy of the link target after cutover (temp file + persist, no lock, no refresh-token stripping). After it, two machines hold copies of the same Codex grant. **[confirmed]** It is a third writer of the "link ↔ copy" transition (with install and reload).

---

## 4. Facts with more than one owner or predicate

1. **Link vs copy** (2.2): six owners; the on-disk symlink test ignores link target.
2. **"Does this profile sync a login"**: `AuthScheme::syncs_login`, `uses_native_login_file`, `ProviderAuthCache.schemes`, `credential_sync_targets`' own default, `skips_login_file_sync`, `harvestable_login_bytes`, `harness_is_authenticated_with`. Seven spellings.
3. **"Is this login present / signed in"**: `profile_login::status`, `harness_is_authenticated_with`, `current_profile_login`, `LoginFingerprint::read_file`, `read_credential_file`.
4. **"Is this sync target current"**: daemon `session_is_current` + `profile_is_current` + `credential_targets.contains`; and `credential_sync_target_is_current` for the no-runtime path.
5. **Who spends the refresh token**: the daemon refresher (Codex, Kimi, Muse, Claude), each session copy's harness, each Guardian reviewer copy, each capability-probe copy, Grok probe, the person's own CLI. For non-Claude harnesses that is ≥ 3 independent spenders of one rotating grant. **[confirmed by code; rotation semantics are an assumption]**
6. **Who decides "which copy is newer"**: `reconcile` (daemon sync), `replaces` (install), `reconcile_retired_login` (worker, calls `reconcile` against its own staged copy), `harvestable_login_bytes`, `session_copy_action`. They share `reconcile`, which is good, but the worker-side retired-login rule has its own extra clauses.
7. **Profile identity vs slot identity**: `ProfileLogin` is per profile id, `CredentialWriteGuard` is per canonical directory, native locks are per config directory. Two profile ids on one home are two owners of one fact except at the file lock.
8. **Credential target validity** during a Move: DB `moves`, `in_place_state.is_fenced`, `worker_is_owned`, remote ownership cache epoch. These are re-evaluated at job start only.
9. **Refresh due** thresholds: Codex (`codex_login_needs_refresh`), Kimi (`needs_refresh`, `max(300, expires_in/2)`), Muse (`refresh_due`, `REFRESH_AHEAD`), Claude (`GRANT_REFRESH_LEAD`). One per harness, no shared function.

---

## 5. What has been verified, and where

| Claim | Evidence | Status |
|---|---|---|
| Codex reloads `auth.json` before a forced refresh; its only lock is in-process (so two processes can still spend one token) | `shared-login-refresh.md` Progress/Surprises: read `openai/codex` tag `rust-v0.165.0`, `manager.rs::refresh_token_with_reason`. Local snapshot dir `.mj/agents/d366…/codex-0165` **no longer exists** | verified at **0.165.0**. The pin is now **0.170.0** (`harness_runtime.rs:739`). Not rechecked |
| Codex rewrites `auth.json` **in place** (keeps a symlink) | comment `harness.rs:984-990`, commit `039633bb6` message. No test, no e2e, no source citation. `reload_commit` and `install` tests use synthetic files | **assumed**; unverified at 0.170.0 |
| Codex refresh tokens are single use | commit `c94c68c0f`, `4e5d6566e` messages ("Claude and Codex refresh tokens are single use") | asserted, no captured exchange |
| Freshness fields per harness | commit `4e5d6566e`: "verified against real credential files"; docs at `credentials.rs:259-282` | verified for the pins of Aug 2026 |
| Kimi lock protocol (proper-lockfile `oauth/kimi-code`, 5 s native stale) | comments at `locking.rs:~250` | from source reading, no test against the real CLI |
| Muse lock (`.auth.json.lock`, 5 s) | comment at `locking.rs:~66` | same |
| Claude stripping works | `tests/e2e/claude_stripped_credentials.py` | the only real-harness login e2e under `tests/e2e/` |
| OpenCode export/import and per-integration reconcile | `opencode-2-pin-and-login-staging.md`: live tests against **2.1.2**, ignored live tests `live_opencode_*`. Pin now **2.2.7** | verified at 2.1.2 |
| Antigravity project grant file | `antigravity_owned_mcp_grants.py` | covers MCP grants, **not** the credential file |
| Grok, Antigravity, Kimi refresh/write behaviour (atomic vs truncate, locking) | none found | **unknown** |
| `AGENTS.md`: "Do not copy Codex's local linked `auth.json` sharing to other harnesses without verifying their write behavior" | `shares_local_login` doc comment: "Other harnesses are unverified and keep their copies" | consistent; no harness other than Codex is verified |

No e2e script exercises Codex, Kimi, Grok, Muse or Antigravity credential rotation against a real harness. All sync tests use synthetic JSON.

---

## 6. Proposed pure-function boundary and the rest

### (a) Pure boundary and production call sites

Existing pure pieces to **keep as-is and make the model call**: `reconcile` (`credentials.rs:546`), `replaces`/`canonical_login_is_replaced_by` (`locking.rs:118,142`), `credential_copy_for_harness`, `credential_freshness`/`credential_expiry`, `stored_logins_push` (`credential_sync.rs:3688`), `session_copy_action` (`:3639`), `RejectedLogins`'s methods (Claude slice), `reconcile_retired_login`'s replace predicate (inline at `reload_commit.rs:915-935`, extract).

New or extracted functions (one module `mj-core/src/credentials/machine.rs`, patterned on `delivery_machine.rs`):

1. **`login_custody(kind, host, target_kind, scheme, link_observation) -> Custody`**, with `Custody = Copy | LinkedToProfile | Database | NotALogin`, and `LinkObservation = Absent | Regular | LinkTo(path)`. Replaces the six owners in 2.2. Call sites: `shared_profile_login` (`install.rs:237`), `worker_launch.rs:443`, `credential_targets.rs:158` (`skips_login_file_sync`), `local_profile_homes.rs:171,268`, `harvestable_login_bytes`, `provider_auth.rs:19`, `adopt_copied_login:3280`, `harvest_stopped_login:322`. The link-target equality (does the link point at this profile's file) joins the decision.
2. **`login_step(kind, canonical, desired, session, reply: Reply) -> Step`** where `Reply = Fresh(snapshot) | Lost | ...` and `Step = Done | Push(bytes) | Pull | Retry`. Today the loop in `reconcile_credentials_observed` (`:3426-3596`) interleaves these decisions with RPCs. Extract the decision after each reply (`after_push(installed)`, `after_pull(install_result)`, the progress `ensure!` at `:3532`), leave the RPCs in the caller. Call site: the same function.
3. **`install_outcome(policy, kind, current, incoming) -> Replace | Keep`** = existing `replaces`, exported. Call sites: `install_credentials` (worker and daemon), `canonical_login_is_replaced_by` (macOS Keychain, Claude slice).
4. **`lock_slot(kind, canonical_dir) -> LockSpec`**, with `Participants = MjolnirOnly | MjolnirAndNative`, so the model has the lock table and its takers as data. Call site: `CredentialWriteGuard::acquire_within` (`locking.rs:33`).
5. **`retired_login_plan`**: `authorize(receipt, pending_rows) -> Option<Row>`, `after_adopt(...)`, `prune(seen, deferred, rpc_failed, active_move)`, `reconcile_retired_login`'s replace predicate. Call sites: `drain_retired_logins` (`credential_sync.rs:3313-3400`), `reconcile_retired_login` (`reload_commit.rs:881`), `ack_retired_login` (`:856`).
6. **`reload_recovery(root_state) -> Action`** for the worker's startup (what exists on disk: candidate, `pending-reload.json`, `retired-logins/<op>`, ownership/launch versions). Call sites: `roll_forward_pending_reload_if_any` (`reload_commit.rs:464`), `apply_committed_reload`. Defers to the Move model's own work (`model-checked-move.md`, `move_machine/model.rs`) for the Move state; this plan only owns login custody across it.
7. **`target_admission(facts) -> Admit | Defer(reason)`** merging `session_is_current`, `profile_is_current`, `credential_targets.contains` and `credential_sync_skips`' reasons (`owner.rs:826`). Delete `credential_sync_target_is_current` from the production path.
8. **`refresh_due(kind, snapshot, now) -> bool`** unifying Codex/Kimi/Muse due decisions. Call sites: `quota.rs:1279,1401`, `muse_usage.rs:320`, Claude's.
9. **`harvest_decision(op, session_state, custody, ownership_profile, last_profile)`** for the park/Move harvest and the decision "does this stop path pull the copy" (today only Park and Move). The model needs this as an explicit table so a missing harvest on close or destroy is a property violation, not an omission.

Model shape (patterned on the sub-agent plan): durable = profile file bytes + freshness, per-session staged file + custody, `pending_retired_logins` rows, worker receipts and WAL; volatile = coordinator queue, `ProfileLogin.current`, `RejectedLogins`, job holds, lock holders. Every RPC is request and reply with a lost-reply branch (`CredentialState`, `ReadCredentials`, `InstallCredentials`, `RestartHarnessInPlace`, `ReadRetiredLogins`, `AckRetiredLogin`, `Park`'s harvest read). Environment actions (fault budgets): daemon crash, worker crash, harness refresh in a copy, harness refresh in the profile file (probe or CLI), another daemon's refresh/adopt, `mj login` write, Move. Fault witnesses per scenario as in the plan's decision.

Boundary suggestion on scope: **one login model** over the abstract "grant" (generation counter, single-use rotation semantics) with a per-harness profile (lock participants, custody options, who refreshes) rather than one model per harness. Per-harness differences are configuration, as `Mutant`/profile on the model struct.

### (b) Candidate properties

Safety (always):
1. **Newest grant wins:** the profile file's freshness is non-decreasing across every transition except an explicit `mj login` / logout. (Catches #1485 lost update.)
2. **No spent grant delivered:** a push never installs a generation older than what the worker holds (newer-wins).
3. **Lock-protocol property:** two writers that both participate on the lock never overlap; writers who do not participate (Codex native, Grok probe, `mj login`) may. The model flags a lost update **only** for non-participants, and the property is stated for participants. A scenario that shows non-participant loss without a control documents the assumed environment (section c).
4. **Link never written through:** no Mjolnir writer ever replaces or truncates the profile file via a link (`refuse_symlinked_token`), and the link, once made, always points at the **owning profile's** file; after a Move the custody matches `last_profile`.
5. **Skip implies sharing:** `skips_login_file_sync` is true only when the session's login is the profile's file (so sync can never overwrite a copy it thinks it need not manage), and false whenever the file is a copy.
6. **Harvest completeness:** if a session's staged home is destroyed (close, suspend, destroy, move off, EC2 destroy) while it holds a grant strictly newer than the profile's, then either the grant was pulled first or the model records the loss. Expect this to **fail today for every stop path except Park and in-place Move** (3.5). Known-defect test, filed as an issue per the user's rule.
7. **Retired receipt:** a receipt is deleted from the worker only after the daemon installed it or the profile was missing; the DB row is cleared only after the ack; a row with no receipt is pruned only when the scan was not deferred.
8. **Reload recovery:** from every crash point of 3.5, boot reaches a state where `launch.json`/`ownership.json`/staged login/link are all of one profile (never a mix), and the retired grant is either installed or still pending.
9. **Target admission:** no `InstallCredentials` or `ReadCredentials` reaches a worker whose session is in a fenced in-place Move, closing, or owned by a lifecycle operation, and none is made for the profile the session no longer has.
10. **One decision:** the model uses exactly one predicate for custody, for target validity and for "refresh due"; mutants that add a divergent second predicate must be detected.
11. **Database login (OpenCode):** the session's export is never pulled into the profile, and a push changes nothing unless the export differs.
12. **Daemon crash:** after any crash and restart with no new faults, the next tick leaves every session's login equal to the newest grant or reports a failure (a settled-state property with `assert_acyclic` and `is_terminal`).

Liveness: with bounded faults, every run reaches a state where every live session holds a login equal to the profile's newest grant (settled), via `model_check::assert_acyclic`.

### (c) Environment assumptions the model must take from third parties

Per harness, as a parameter table, not hard-coded:
- **Refresh semantics:** single-use rotating refresh token (Codex, Kimi per code comments; Muse; Grok and Antigravity unknown). A reuse revokes the family (assumed for Codex; observed failures `refresh_token_reused` / "access token could not be refreshed" per `039633bb6` and #1224). If a harness does not rotate, copies cannot diverge and several properties become vacuous.
- **Write mode of the harness on its own file:** in-place truncate (Codex, assumed), atomic rename (unknown for Kimi, Grok, Muse, Antigravity). Decides whether a link survives (rename replaces the link with a regular file) and whether a concurrent reader can see a torn file.
- **Native lock protocols:** Muse OS lock and Kimi proper-lockfile participate; Codex, Grok, Antigravity do not take Mjolnir's sidecar.
- **Reload-before-refresh:** Codex rereads the file before a forced refresh (verified at 0.165.0).
- **Refresh timing:** when a harness refreshes (Codex at last_refresh age; Kimi at half-life; Claude 5 min before `expiresAt`). Model as "a refresh may happen at any time after a threshold", without timing.
- **Freshness field semantic:** later is newer, monotone within one account (not across accounts).
- **Account identity:** not part of ordering; a login for a different account can appear (`mj login`).
- **OpenCode import semantics** (`auth import` skips existing ids and does not activate; selection rules; reconcile per integration). Verified at 2.1.2 only.
- **Filesystem:** atomic rename within a directory; `flock` semantics across processes on the same host; **NFS/morannon** `flock` may be unreliable (`morannon-nfs-recovery-storm` runbook). Profile homes on NFS would invalidate the lock as the one shared fact. Open question 6.
- **Concurrent instances:** another daemon sharing the home is an arbitrary writer that follows the lock protocol and the same install rule.
- **Time:** the 60 s tick is a bound for "eventually", not a timing guarantee.

### (d) Open questions

1. Scope: one login model with a per-harness table, or one model for the shared machinery (sync + custody + reload recovery) and a small per-harness model for lock/refresh/rotation? I recommend the first, with Claude included as one row so the Claude child's facts plug in.
2. **Verification of Codex in-place write at 0.170.0.** AGENTS.md requires verifying write behavior before extending linked sharing. Nothing in the repo proves it for the current pin. Does the plan include re-reading the pinned Codex source (and an e2e that links, refreshes and asserts the link survives), or does the model treat it as an environment assumption and add a mutant?
3. **Harvest on stop paths.** Close, suspend, destroy, EC2 destroy and worker replacement do not pull a copied login. Is that intentional (rely on the tick) or a defect to file? The harvest property will fail until decided. Related: `mj migrate` detach creates a second copy of a Codex grant with its refresh token.
4. `skips_login_file_sync` ignores whether the link points at **this** profile's file. Does a Move (or a failed Move) ever leave a link to another profile's file? `reload_commit` rewrites it, and the in-place fence covers the window, but this is not checked by a property today.
5. Guardian reviewer copies, capability-probe copies and the Antigravity usage probe copy a login that carries a rotating refresh token (non-Claude). Is a refresh inside them reachable? If so the "spender" count in section 4 item 5 is higher and a mutant "no copy outside sync" is needed.
6. Profile homes on NFS (morannon): is the flock-based sidecar a supported configuration? Out of scope or an environment assumption?
7. Two profile ids on one home: should `ProfileLogin` be keyed by slot (canonical marker dir) instead of profile id? The #1485 plan says "identify synchronization by the actual credential slot". The coordinator keys by profile id (`profiles: BTreeMap<String, Arc<ProfileLogin>>`, `:600`).
8. Relay protocol versions: the model could fix the current protocol and add a boolean "old worker" (newer-only install rule, no retired-login RPC, no held login). Old-worker behaviour is part of the compatibility rule in `AGENTS.md`. Which versions must be modelled?
9. Account switch via `mj login` with a session copy of the old account: freshness-only ordering could re-adopt the old account. Is account identity (the quota's `account_identity_hash`) meant to join `reconcile`?
10. Where do the model and the Claude child's Keychain/refresh rows meet: the profile file for non-Claude harnesses and the Keychain for Claude are both `HarnessLoginStore` (`harness.rs:183`). Share `LoginAccess` as the abstraction?
11. AWS credentials, GitHub token and slopcop login use the same coordinator and relay requests. Separate model or out of scope?

---

## 7. Past defects in this slice, as mutant candidates

(Hard-won markers I met; the catalogue child owns the full table.)

| Ref | Defect | Mutant on |
|---|---|---|
| #1485 (`locking.rs:518`, `worker_client/tests.rs:3014`, `requests.rs` test) | pull and push wrote without rechecking; stale snapshot overwrote a refreshed login | install without reread under lock; adopt without `replaces` |
| #1485 (`locking.rs:614`) | aliases of one home took different locks | lock slot keyed by path, not canonical dir |
| #1485 / c94c68c0 (`quota/tests.rs:431,489`) | host and container (or two daemons) spent one Codex refresh token | refresher without the sidecar; no reread after lock |
| 4e5d6566 (`credentials/tests.rs:265`) | stale copies after another copy consumed a single-use token | no pull path, or pull ignores freshness |
| 039633bb6 | per-session Codex copies and a sync that decided from a snapshot | custody always Copy; sync does not skip a link |
| #1322 (`provider_auth.rs:196`) | poller pulled an OpenCode session's staged export into the profile | `skips_login_file_sync` false for `NativeLoginStore` |
| #1698, #1699 (`issue-1698…`) | in-place Move discarded a copied login refreshed before the bridge exited; Codex-only harvest | capture after overlay; capture only for Codex |
| #1564, #1600, #1581 (`worker_client/tests.rs:5520,5623,5766,5815`) | credential delivery blocked by holds, background slots or a slow RPC; repeated installs after read-back mismatch | sync behind the recovery gate; no mismatch memory |
| #1515, #1385 (`relay_tests.rs`) | install awaited under coordinator loop; credential not delivered after auth failure | install under the relay lock |
| d633dfdbd | custom Antigravity home used the default account | `home_cli_args` omitted |
| 1b077959, #1581 | child reused a profile after its login was refused | RejectedLogins (Claude slice) |

Properties with **no obvious mutant**: the property that harvest is complete (section 6b.6) has no past fix; it is a known gap. The "lock participants" property needs a mutant that makes a native writer participate or not; that is a model parameter, not a production decision.

---

## 8. Not covered

- I did not read `atomic_write` (`mj-core/src/config`), so "temp + rename, no torn file" for Mjolnir writes is **[likely]**.
- I did not read the worker's ACP login-failure classification (`relay_event_credential_sync_reason`, `credentials.rs:829`) or `RejectedLogins` beyond its shape. They belong to the Claude and catalogue slices.
- The remote `OwnedSharedLogin` probe's origin for SshHostBare sessions (open question 4/`mj migrate`) needs the migrate plan, not read in full.
- GitHub/slopcop/AWS steps in `reconcile_on`.
