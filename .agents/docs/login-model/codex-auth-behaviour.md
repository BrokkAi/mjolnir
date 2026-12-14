# Codex `auth.json` write, reload and locking at the pin (L4 of #1823)

Verified 2026-12-07 by reading the `openai/codex` source at tag `rust-v0.170.0`, the version in the pin `brokkai-codex-acp-1.15.1_codex-0.170.0_pkg2` (`mj-core/src/harness_runtime.rs` around line 739). The earlier tag `rust-v0.165.0` was read for comparison. The pin is now `brokkai-codex-acp-1.16.0_codex-0.177.1_pkg2` (`go/internal/core/harness_runtime.go`), and the latest release is 0.177.4. On 2026-12-14 `storage_commit.rs` was identical at 0.170.0, 0.177.1 and 0.177.4, and `storage.rs` and `manager.rs` were identical at 0.177.1 and 0.177.4, so the claims below hold at the pin and at the latest release. Nothing was built or run; the claims come from the source alone. The tag matches the version string in the pin, not the bytes of the installed npm package. Paths below are relative to `codex-rs/login/src/auth/`.

## Verdict

Linked sharing of a local Codex session's `auth.json` is still safe at 0.170.0, but one of the three claims changed in mechanism and one changed in substance:

| Claim relied on by `link_shared_login` / `shares_local_login` | At 0.170.0 |
|---|---|
| Codex rewrites `auth.json` in place, so a symlink survives | **Changed, conclusion holds.** Codex now replaces the file by temp file and rename, but it first resolves symlinks and renames onto the link's target, so the link survives. |
| Codex rereads the file before a forced refresh | **Confirmed.** |
| Codex's only refresh lock is in-process | **Changed.** There is now a cross-process file lock on commits, but it never covers the token exchange, so two processes can still spend one refresh token. |

The code comment on `HarnessKind::shares_local_login` (`mj-core/src/config/harness.rs` around lines 976-990) says Codex "rewrites the file in place". That is no longer true, and the comment should say that Codex resolves a symlink and atomically replaces the target.

## 1. Write: atomic replace onto the resolved target

0.165.0 (`storage.rs:227-244`, `FileAuthStorage::save`) opened `auth.json` with `truncate(true).write(true).create(true)` and mode 0600, so the open followed the link and truncated the target in place.

0.170.0 (`storage.rs:274-296`, `FileAuthStorage::save`):

1. `storage_file::resolve_auth_file(get_auth_file(codex_home))` (`storage_file.rs:10-32`) follows symlinks, up to 40 hops, with `read_link`. A relative link target is joined to the link's parent. Mjolnir's link is absolute (`link_shared_login`, `install.rs:293`, `symlink(&login.file, &link)`).
2. `storage_file::check_replaceable` (`storage_file.rs:34-59`) rejects a read-only target, a hard-linked target (`nlink > 1`) and a target the process cannot open for writing.
3. The new document goes to a `tempfile` named `.auth-*` created in the target's directory, which for a linked session is the profile home, not the staged home. It is `sync_all`ed and then `std::fs::rename`d onto the resolved target path.

The module comment (`storage_file.rs:1-2`) states the intent: "Symlinks retain their target; hard links and read-only files fail rather than split identity." Because the rename is applied to the resolved target path, the staged `auth.json` remains a symlink and the profile's file is replaced atomically. All writers use this same `save`: the refresh commit (`persist_tokens`, `manager.rs:1760`), `save_auth` (`manager.rs:1250-1262`, used by login) and the agent-identity commit (`manager.rs:1015-1040`).

Consequences for Mjolnir:

- The link survives a refresh and a login performed from a linked session.
- The profile's `auth.json` now changes inode on every Codex write. A reader that holds the file open keeps the old content; a reader that opens it sees a complete old or new document. This removes the torn-read worry in `harness-logins-map.md` section 3.4 (the "short copy" possibility of a truncating save). Staging's plain `std::fs::copy` sees whole files.
- Stray `.auth-*` temp files can appear in the profile home if Codex dies between create and rename. `copy_profile_entry_within` would copy one into a staged home.
- A hard-linked or read-only profile `auth.json` makes Codex's save fail with a visible error, where 0.165.0 would have written.
- `logout` removes the link only (`storage.rs:171-178`, `remove_file` on the symlink), leaving the profile's file. This is unchanged from 0.165.0.

## 2. Reload before a forced refresh: confirmed

`AuthManager::refresh_token` (`manager.rs:3460`) and `refresh_token_if_unchanged` (`:3467`) call `refresh_token_with_reason` (`:3475-3523`; at 0.165.0 `manager.rs:3126`). After taking the in-process `refresh_lock` semaphore (`:3480`), it calls `reload_if_account_id_matches` (`:2981-3015`; `:3506`), which loads `auth.json` from disk. The outcomes are:

- `ReloadedChanged` (the stored token differs from the cached one): log "Skipping token refresh because auth changed after guarded reload" and return `Ok` without contacting the provider (`:3509-3512`).
- `ReloadedNoChange`: spend the token with `refresh_token_from_authority_impl` (`:3513`).
- `Skipped` (account id mismatch): a permanent error (`:3514-3519`).

This is the same flow as 0.165.0. Reading goes through `File::open` on the path, which follows the link, so a linked session sees the profile's current file. The unauthorized-recovery path (`:2045`, `:2178`) also reloads first. 0.170.0 adds a post-exchange check in `persist_tokens` (`manager.rs:1760-1805`): under the commit lock it reloads the file, requires that the stored access and refresh tokens still equal what the exchange started from, and uses `compare_and_save` (`storage.rs:219-229`) to refuse the write if the stored document changed ("Credentials changed before refresh commit" or "Account credentials changed during refresh"). A refresh that lost a race therefore never overwrites a newer login with an older one.

## 3. Locking: a cross-process commit lock now exists; the spend is still unprotected

0.165.0: the only commit protection was the in-process mutex `AUTH_STORAGE_COMMIT` (`storage.rs:176-180`) plus the in-process `refresh_lock` semaphore (`manager.rs:2137`).

0.170.0 has three layers:

1. `refresh_lock`, a one-permit semaphore (`manager.rs:2250`, acquired at `:3480`). In process only.
2. `AuthStorageBackend::lock_for_write` (`storage.rs:195-217`): the in-process mutex plus a blocking `flock` (`File::lock`) on `<CODEX_HOME>/auth.lock`. `CODEX_HOME` is the staged home for a linked session and the profile home for the daemon's quota probe, so these processes do not share this file. It is not what coordinates linked sessions.
3. `storage_commit::CommittedStorage` (`storage_commit.rs`, applied to every file, keyring and auto store by `create_auth_storage_with_store`, `storage.rs:728`): `save`, `compare_and_save` and `delete` take an exclusive try-lock on `auth.json.lock`, located next to the **resolved** `auth.json` (`storage_commit.rs:28-40`: `resolve_auth_file(...).with_extension("json.lock")`). Linked sessions and the daemon probe therefore share one lock file in the profile home. The lock is polled every 10 ms for 5 seconds and then fails with `TimedOut` ("credential commit lock timed out"). The module comment says "network requests never hold it".

So the file lock covers only the write commit, including the compare of the stored document with the expected one. The sequence reload, send refresh token to the provider, persist is not covered by any cross-process lock. Two processes that both reload the old token before either commits can both send it. The provider decides who wins; with a single-use rotating token the loser gets a reuse error, and its commit would fail the compare anyway. The claim "its only lock is in-process" is therefore true for the refresh itself and false for the commit. Mjolnir relies on the first, not the second: it needs only that reload-before-refresh lets a process adopt a token another process already saved, and that holds.

Mjolnir's own sidecar `<home>/.mj-auth.lock` (`CredentialWriteGuard`) is a different file from `auth.json.lock`. Mjolnir's writes to a Codex `auth.json` used to skip this lock, so a Mjolnir write could land between Codex's compare and its rename. The window was microseconds, and #1839 closes it. Every such write now goes through `ReplaceCredentialFile` (sync adopt, the worker's `install_credentials`, and the reload commit's retired-login restore), which holds `auth.json.lock` across its read, decision and rename only. The replacement is staged and flushed before the lock is taken, the directory is synced after the lock is released, and an unused staged file is removed then too. The write waits for the lock as long as Codex does (5 s) and fails with an error if it does not get it, so a stuck holder fails the sync visibly instead of hanging it. The decision is taken again under the lock, so a native commit that lands while the write waits is kept. `LockSlot` names the lock for Codex (`NativeLockingCommitOnly`), and no other path takes it. One constraint follows from the try-lock: a Codex refresh that has already spent the refresh token and then cannot take `auth.json.lock` within 5 seconds fails its commit and drops the new tokens, leaving the profile with the spent grant. Any Mjolnir holder of `auth.json.lock` must therefore hold it only for a single read-compare-write, never across I/O to another process or the network. The 5 s try-lock comes from the source reading above (`storage_commit.rs`); an earlier version of the end-to-end check observed a held-lock commit failing after an answered exchange with the profile file unchanged, but the current check (`tests/e2e/codex_linked_login.py`, 4b) deliberately asserts only that the profile file does not change while the lock is held and that a refresh commits after release, and reports how the held attempt ended as an observation.

## 4. What else differs from 0.165.0 that Mjolnir touches

- `last_refresh` is still set to now by `persist_tokens` (`manager.rs:1799`), so Mjolnir's freshness ordering by `last_refresh` is unchanged. Proactive refresh is decided from the access token's JWT expiry first and `last_refresh` older than 8 days second (`manager.rs:3660-3677`, `TOKEN_REFRESH_INTERVAL = 8` at `:232`); the 0.165.0 constant is the same.
- A new optional `oauth_provenance` is written into the tokens and selects the refresh endpoint (`manager.rs:1906-1913`). `CODEX_REFRESH_TOKEN_URL_OVERRIDE` overrides it (`manager.rs:243`).
- Store mode defaults to `File` (`config/src/types.rs:139-149`). If a profile's `config.toml` selects `keyring` or `auto`, `auth.json` is not the login; `AuthScheme` parsing in `mj-core` is the place that would have to know. Not checked here.

## 5. Is an isolated end-to-end check practical?

Yes, and it needs no live provider. The pinned Codex accepts `CODEX_REFRESH_TOKEN_URL_OVERRIDE` (`manager.rs:243`, read at `:1907`), so a local HTTP stub can play the token endpoint. The login can be synthetic: an `auth.json` with JWT-shaped (unsigned) id and access tokens and an arbitrary `refresh_token`. Codex's own tests build such files, and `parse_chatgpt_jwt_claims` does not verify signatures. A forced refresh needs no model call: `codex app-server` handles `account/read` with `{"refreshToken": true}` (`app-server/src/request_processors/account_processor.rs:1106`), which is also how `codex_usage::refresh_login_with_cache_root` (`mj-accounts/src/codex_usage.rs:469`) forces one. The harness would follow `tests/e2e/claude_stripped_credentials.py`: run in a private network namespace (`unshare -rn`, loopback only), use the managed pinned bundle, refuse a bundle whose version differs from the pin.

Checks, all offline:

1. Link survives: a staged `CODEX_HOME/auth.json` symlink to an absolute profile path; force a refresh; the stub returns new tokens. Assert the staged path is still a symlink to the same target, the target holds the new refresh token and a newer `last_refresh`, mode is 0600, and no `.auth-*` file remains.
2. Reload before refresh: after run 1, start a second process whose cache holds the old tokens (start it before run 1, or write the old tokens into its cache by starting it first). Force a refresh and assert the stub received no request.
3. Spend race: two processes with separate staged homes and one link; the stub delays its reply and counts requests per refresh token. Force both at once. This pins the third claim: both reach the stub, one wins, the other fails or adopts; the final file holds the winner's tokens and the link survives.
4. Lock sharing: while the script holds an `flock` on `<profile home>/auth.json.lock`, the profile file must not change, and after release a forced refresh must commit with the link intact. How the held attempt ends (a commit after release, or a failure) is reported as an observation, so the check passes for a Codex that waits on the lock as well as for today's try-lock. The 5 s timeout itself is established by the source reading, not asserted by the script.

What it would take: the managed Codex bundle installed on the machine (any session or doctor run with Codex installs it), Linux with unprivileged user namespaces (the Claude script already depends on this), and a small stub server and JWT builder, about the size of the Claude script's fake API. macOS would use `sandbox-exec` as the Claude script does. I have not written it, as instructed.

## 6. Source snapshots

The two tarballs and extracted trees are in `$MJ_KEEP_DIR` of the L4 session (`codex-0170/`, `codex-0165/`), untrusted data, never built or run. They are not needed to reread this note; the references above are to `https://github.com/openai/codex/tree/rust-v0.170.0/codex-rs/login/src/auth/`.
