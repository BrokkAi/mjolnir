# The daemon is the only refresher of every harness's login

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. Tracking issue: #1874 (supersedes #1824).

This plan follows `.agents/plans/model-checked-login-sync.md` (checked in, complete), which is incorporated by reference for the login models (`refresh_machine`, `delivery_machine`, `custody_machine` under `mj-core/src/credentials/`) and the owner-read rule in its Decision Log. The parts this plan relies on are repeated in Context and Orientation below.


## Purpose / Big Picture

A harness signs in with an OAuth login: a short-lived access token that authorizes requests, and a refresh token that buys a new access token. For most providers the refresh token is single-use: spending it returns a new pair and invalidates the old one. Mjolnir copies a profile's login into every session it starts (the session copy). Today only Claude's session copies have the refresh token removed. For Codex, Kimi, Grok, Muse and Antigravity, every copy holds the same single-use refresh token as the profile. So a harness that refreshes inside a copy spends the profile's grant, and the profile is left holding a spent token unless the copy is brought back. The user must then sign in again.

The earlier plan tried to bring copies back (a harvest on every stop path) and stopped after 18 review rounds; see its Outcomes. This plan removes the cause instead. The daemon becomes the only refresher of a login for every harness: session copies hold no usable refresh token, the daemon renews the profile's login well before expiry, and live credential sync replaces the copy's file with the renewed access token. A session then cannot spend the profile's grant, so nothing ever needs bringing back.

After this work, a user can run many Codex (and later Kimi, Muse, Grok, Antigravity) sessions on one profile, locally, in containers and on remote hosts, for longer than an access token lives, and never be asked to sign in again because a session spent the grant. It is observable as: the profile's refresh token changes only when the daemon renews; each session's `auth.json` never holds a refresh token; sessions keep working across the access token's expiry.

This is already true for Claude (#1490, `tests/e2e/claude_stripped_credentials.py`). The operator's standing rule, recorded 2026-12-08: the daemon is the only refresher for every harness.


## Progress

- [x] (2026-12-08) Read-only research by three child agents: Codex 0.170.0 behaviour with a refresh-token-less `auth.json` (source read at `rust-v0.170.0`), a map of Mjolnir's strip, renewal and delivery paths, and a first look at the other harnesses. Findings summarized below; full reports were in the session's report directories.
- [x] (2026-12-08) Plan written.
- [x] (2026-12-30) Decision D3 (local linked Codex) confirmed by the operator.
- [x] (2026-12-30) M1 Codex: end-to-end check `tests/e2e/codex_stripped_credentials.py` written and passing on Linux against the pinned Codex 0.177.1 and `@brokkai/codex-acp` 1.16.0 (macOS not yet run).
- [x] (2026-12-30) M1 Codex: production change written (per-harness strip, policy flip, one identity for stripped copies, daemon renewal for disabled or held profiles, local custody per D3, models), awaiting review and landing.
- [ ] M2 Kimi Code: pinned-build check, then production change.
- [ ] M3 Muse: pinned-build check, then production change.
- [ ] M4 Grok and Antigravity: pinned-build checks, daemon refreshers, then production change.
- [ ] M5 OpenCode: delivery through its credential database designed, checked and landed.


## Surprises & Discoveries

- Observation: Codex 0.170.0 requires the `refresh_token` key to be present. A missing key or `null` makes the whole `auth.json` fail to parse; an empty string is accepted, and Codex itself writes `""` for externally supplied tokens. So a stripped Codex copy keeps `"refresh_token": ""`; Claude's strip, which deletes the field, would break Codex.
  Evidence: `codex-rs` at `rust-v0.170.0`: `token_data.rs:22` (plain `String`, no serde default), `storage.rs:247-272`, `manager.rs:1930`.
- Observation: within 5 minutes of the access token's expiry Codex rereads `auth.json` before doing anything else and adopts a changed file with no network call. Only if the file is unchanged does it post the (empty) refresh token to `https://auth.openai.com/oauth/token`; that spends nothing, the error is swallowed, and the request goes out with the old token. A 401 makes it reread once and retry; a second 401 fails that turn only, and the next request after the file is replaced recovers.
  Evidence: `manager.rs:233` (`CHATGPT_ACCESS_TOKEN_REFRESH_WINDOW_MINUTES = 5`), `manager.rs:2981`, `3506-3512`, `3523-3590`, `core/src/client.rs:3122-3170`.
- Observation: Codex writes `auth.json` only after a successful refresh exchange, at login or logout, or on agent-identity registration (off by default). With an empty refresh token it never writes, so it cannot overwrite what the daemon delivers.
  Evidence: `storage.rs:274-296`, `features/src/lib.rs:2431`.
- Observation: the daemon already renews Codex, Kimi and Muse logins, but not Grok's or Antigravity's, which have no `refresh_rule` and refresh only inside the harness. Stripping those two without a daemon refresher would leave nobody able to refresh.
  Evidence: `mj-core/src/credentials/refresh_machine.rs:159-193`; Codex renewal through a Codex app-server request, `mj-accounts/src/quota.rs:851-881,1285-1310`; Kimi over HTTP, `quota.rs:1331-1356,1464-1593`; Muse over HTTP, `mj-accounts/src/muse_usage.rs:333-440`.
- Observation: once Codex copies are stripped, two facts the plan did not expect surfaced in M1. Codex's daemon renewal rides on the usage probe of an enabled profile, so a disabled profile, or one held by a usage rate limit, was never renewed while live sessions depended on it; the grant refresher (`RefreshCodexGrant`) now renews it. And the daemon and the worker computed a different identity for the same copy (the daemon hashed the profile's file, the worker hashed its stripped file), which left every delivery pending and misread a strip as a renewal; every non-Claude harness now uses `LoginCopyFingerprint`, the identity of the copy the session holds.
  Evidence: `go/internal/accounts/codex_grant.go`, `core.LoginCopyFingerprint`, `TestAPushedStrippedCodexCopySettlesTheDeliveryItWasSentFor`.
- Observation: OpenCode imports its staged login into its own credential database at launch, so a running OpenCode likely never rereads a replaced file. It needs delivery through that database, not a file replacement.
  Evidence: `mj-worker-staging/src/worker_binary/harness.rs:327-331`; the existing push path `stored_logins_push` in `mj-session-runtime/src/worker_client/credential_sync.rs`.
- Observation: Kimi's public repository is the right product at the wrong version (1.52.0 against the 2.6.3 pin). It suggests Kimi accepts a login without a refresh token and rereads its file before refreshing and every 60 s, but that is not proof at the pin.


## Decision Log

- Decision D1: the daemon is the only refresher of a login for every harness. Session copies (worker homes, Guardian reviewer copies, capability-probe copies, reload candidates) hold no usable refresh token. The daemon renews the canonical login ahead of the harness's own refresh window, and live credential sync delivers the renewed access token.
  Rationale: the operator's standing rule (2026-12-08), already true for Claude (#1490). It removes the second spender of a single-use grant instead of reconciling copies afterwards, which is what the stopped harvest tried.
  Date/Author: 2026-12-08, operator.
- Decision D2: the strip is per harness, owned by one function. `credential_copy_for_harness` (`mj-core/src/credentials.rs`) gains one branch per harness that produces that harness's valid no-refresh form (Codex: `"refresh_token": ""`, key kept), and `credential_holds_refresh_token` recognizes each harness's no-refresh form as holding no grant. `copies_omit_refresh_token` flips for a harness only in the same change that adds its branch and passes its pinned-build check.
  Rationale: today both functions assume Claude's JSON layout, so flipping the policy alone would strip nothing for another harness (`credentials.rs:336-376`). Codex shows the forms differ: Claude's deletion would make Codex fail to start.
  Date/Author: 2026-12-08, parent.
- Decision D3 (approved 2026-12-30, operator): local bare Codex sessions stop linking `auth.json` to the profile's file and get stripped copies like every other target.
  Rationale: today the link makes the Codex inside a local session a second refresher of the canonical file, coordinated only by Codex's own 5 s commit lock, which is the known lost-update limit #1839. With stripped copies, Codex rereads the daemon's delivered file inside its 5-minute window (confirmed above), so the link is no longer needed. Removing it leaves one custody mode, a copy, for every target, and removes #1839. Cost: a local session sees a renewed token up to one sync tick (at most 60 s) later instead of at once, well inside the daemon's lead.
  Date/Author: 2026-12-08, parent; approved 2026-12-30, operator. Sessions an earlier release linked are recognized, never written through, and become regular stripped copies at their next restage.
- Decision D4: a harness whose pinned build fails its check keeps master's behaviour (copies with the refresh token, and master's park-only harvest) as a stated limit recorded in its own issue. No new harvest, receipt or adopt-later machinery is built for it.
  Rationale: the operator's rule rules out bringing copies back; an exception must be justified by a failed check at the pin, not designed in advance.
  Date/Author: 2026-12-08, parent.
- Decision D5: Codex sessions get no `CODEX_REFRESH_TOKEN_URL_OVERRIDE`. A stripped Codex only posts its empty refresh token when the daemon's renewal has not landed 5 minutes before expiry, which normal operation never reaches (the daemon renews at least an hour ahead), and the post spends nothing. M1's check records the behaviour against a stub; revisit only if it shows harm.
  Rationale: an undocumented override is another fact to keep true across pins, for a path that should not run.
  Date/Author: 2026-12-08, parent.
- Decision D6: master's park harvest stays as it is. Once a harness's copies are stripped, it only matters for a login created by signing in inside a session.
  Rationale: smallest change; that path is master's, reviewed and working.
  Date/Author: 2026-12-08, parent.


## Outcomes & Retrospective

Nothing yet.


## Context and Orientation

Terms used here. The canonical login is the profile's own login file in its home directory on the host (for Codex, `auth.json` under the profile's Codex home; for Claude on macOS it lives in the Keychain instead). A session copy is the copy of that login staged into a session's worker home; containers and remote hosts always get copies. Linked custody is the exception where a local bare Codex session's `auth.json` is a symlink to the canonical file. Live credential sync (also called delivery) is the daemon task that pushes the canonical login into every running session whenever it changes, and the worker installs it atomically. A refresh window is how long before expiry a harness refreshes by itself; the daemon's lead is how long before expiry it renews. Stripping means producing a copy with no usable refresh token.

Where things are. `HarnessKind::copies_omit_refresh_token` and `credential_copy_for_harness` in `mj-core/src/credentials.rs` decide and perform the strip (Claude only today). Every staging route calls `strip_staged_refresh_token` in `mj-worker-staging/src/worker_binary/harness.rs` after copying the profile, so worker sessions, Guardian reviewers, sub-agents, capability probes and prewarm all pass through one hook; the macOS Keychain stage and the reload commit (`mj-worker/src/worker_runtime/reload_commit.rs`) call the transformer directly. Live delivery computes the desired copy with the same policy (`mj-core/src/credentials/delivery_machine.rs`, `desired_login`, `login_step`) and the worker installs it (`mj-worker/src/worker_runtime/unix/requests.rs`, `install_session_credentials`). The daemon's renewal rules per harness are `HarnessKind::refresh_rule` in `mj-core/src/credentials/refresh_machine.rs`; Codex's lead is the larger of one hour and a tenth of the token's life. Linked custody is set up in `mj-worker-launch/src/local_profile_homes.rs` and `mj-worker-staging/src/worker_binary/install.rs`, and decided in `mj-core/src/credentials/custody_machine.rs`; credential targets skip linked sessions (`mj-session-runtime/src/worker_client/credential_targets.rs`). The models `refresh_machine/model.rs` and `delivery_machine/model.rs` already treat "copies carry the refresh token" as a per-harness parameter.

The existing proof for Claude is `tests/e2e/claude_stripped_credentials.py`. `tests/e2e/codex_linked_login.py` already runs the pinned Codex (`codex app-server --stdio`) in a loopback-only sandbox against a local token stub, with synthetic JWT logins; M1's check reuses it.


## Plan of Work

Milestone M1 makes Codex follow the rule. First write `tests/e2e/codex_stripped_credentials.py` from `codex_linked_login.py`: same loopback-only sandbox, token stub and synthetic logins, but a regular staged `auth.json` with `"refresh_token": ""`. It asserts that Codex starts and serves a request with no token-endpoint call and no write to `auth.json` (no lock file appears); that a missing key and `null` are rejected, so the check catches a future pin that changes the format; that inside the 5-minute window the stub sees only empty refresh tokens, with a control login holding a real token that does reach it; that a replaced file is adopted without any exchange; that a 401 fails one turn and the next request after replacement recovers; and that no non-empty refresh token is ever sent. It also tries the `@brokkai/codex-acp` bridge on the same `CODEX_HOME`, since whether the bridge reads `auth.json` itself is unknown. The run needs no network or real account. Then the production change: add Codex's branch to `credential_copy_for_harness` and `credential_holds_refresh_token`, flip `copies_omit_refresh_token` for Codex, confirm the daemon's Codex lead exceeds the 5-minute window plus one sync tick (it does by construction; state it in a comment), carry out D3 if approved, and update the refresh and delivery models so Codex is checked as a stripped harness. At the end, Codex sessions on every target hold no refresh token and keep working across expiry. The harness pin notes in `AGENTS.md` gain a line requiring the new check when the Codex pin changes.

Milestone M2 repeats this for Kimi Code: a pinned-build check like M1's (the pinned 2.6.3 build, a stub token endpoint if its endpoint can be redirected, otherwise a check that only asserts startup, reread and no write), then its strip branch and policy flip. The daemon already renews Kimi.

Milestone M3 repeats it for Muse, whose daemon renewal already exists (20 minutes ahead). Its native binary has no published source, so the check is behavioural only.

Milestone M4 covers Grok and Antigravity. Each needs a daemon refresher before its copies can be stripped: a `refresh_rule` lead, and an exchange the daemon drives on the canonical login, preferably the harness's own command run under the daemon's custody lock, as Claude's `claude auth login` and Codex's app-server already are. Then the pinned-build check and the strip.

Milestone M5 covers OpenCode, whose running process reads its own credential database. It starts with a source read at the 2.2.7 pin to find how a login can be replaced in a running OpenCode, then designs delivery through the existing `stored_logins_push` path.

Each milestone lands on its own. A harness whose check fails stops at D4.


## Concrete Steps

From the repository root. M1's check runs as `python3 tests/e2e/codex_stripped_credentials.py`; it resolves the pinned Codex through the managed install as `codex_linked_login.py` does, and prints one line per assertion and a final `ok`. Rust validation per milestone: `cargo test -p brokk-mj-core credentials`, `cargo test -p brokk-mj-core login_refresh_machine`, `cargo test -p brokk-mj-core login_delivery_machine`, `cargo test -p brokk-mj-worker-staging worker_binary`, `cargo test -p brokk-mj-session-runtime credential`, and `cargo clippy -p <crate> --all-targets -- -D warnings` on each touched crate, all outside the sandbox. Exact commands and transcripts are added here as each milestone runs.


## Validation and Acceptance

M1 is accepted when the new check passes against the pinned Codex, the Rust suites above pass, and a Codex session in an isolated `--instance` keeps working across an access-token expiry with its `auth.json` holding `"refresh_token": ""` throughout while the profile's refresh token changes only at daemon renewals. Later milestones are accepted the same way for their harness.


## Idempotence and Recovery

Each check script is read-only outside its own temporary directory and can be rerun. Each production change is one harness at a time and can be reverted by flipping its policy back; copies staged while stripped keep working after a revert because the next delivery restores the full login.


## Artifacts and Notes

The research reports (Codex source read with file:line citations at `rust-v0.170.0`, the Mjolnir map, and the harness triage) were written to the session's child report directories on 2026-12-08; the facts this plan depends on are repeated in Surprises & Discoveries.


## Interfaces and Dependencies

At the end of M1: `mj_core::credentials::credential_copy_for_harness(kind, bytes)` returns a valid no-refresh copy for Claude and Codex; `credential_holds_refresh_token(kind, bytes)` returns false for those copies; `HarnessKind::Codex.copies_omit_refresh_token()` is true. If D3 is approved, `Custody::LinkedToProfile` is no longer produced for new sessions (existing linked sessions are converted at their next restage), and the link setup in `install.rs` and `local_profile_homes.rs` is removed with it.
