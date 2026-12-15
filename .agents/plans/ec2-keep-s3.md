# EC2 `.mj/keep` S3 Snapshot and Restore (Live-Delta Checkpoints Milestone 5)

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This plan is maintained in accordance with `.agents/PLANS.md` and completes Milestone 5 of `.agents/plans/live-delta-checkpoints.md` for the Go implementation under `go/`.

## Purpose / Big Picture

Today, Mjolnir continuously mirrors each running session's Git commits, working-tree delta, and harness native state into the daemon's local `session-mirrors/` store on turn end, commit, worker attach, and Spot interruption notice. However, a session's scratch directory (`$MJ_KEEP_DIR`, located at `<checkout>/.mj/keep/<session-id>/`) is deliberately excluded from checkpoint mirrors because it can hold large evidence archives, benchmark results, and build receipts. On a local or non-EC2 machine, `$MJ_KEEP_DIR` travels only when the user runs `mj move`, and it disappears on `mj suspend`. On an EC2 Spot instance, if AWS reclaims the host before a user moves the session, everything inside `$MJ_KEEP_DIR` is lost when the instance terminates — even when `--auto-replace` automatically provisions a replacement EC2 host and resumes the session from its live mirror.

After this change, EC2 targets automatically sync `$MJ_KEEP_DIR` directly between the EC2 instance and Amazon S3 using short-lived URLs presigned by the daemon, with no IAM instance role or AWS credentials placed on the instance. Spot EC2 targets enable S3 `.mj/keep` sync by default using a zero-config per-account bucket (`mj-keep-<account-id>-<region>`) created lazily on first upload with public access blocked, AES-256 default encryption, versioning off, and a 1-day abort-incomplete-multipart lifecycle rule. Non-Spot EC2 targets default to off and can opt in via a checkbox in the EC2 target's settings (`keep_s3`) or `--keep-s3` on `mj ec2 create`. Any EC2 target can override the destination with `keep_bucket = "s3://bucket[/prefix]"` or disable it with `keep_bucket = "off"` (or `--keep-bucket` on `mj ec2 create`).

On every non-final live-sync trigger (attach, turn end, commit, and the IMDSv2 ~2-minute Spot interruption notice), the daemon reconciles changed and deleted files in `$MJ_KEEP_DIR` and instructs the worker over the existing SSH relay to upload only changed files straight to S3 (multipart above 16 MiB), while the daemon completes multipart uploads and deletes removed keys. When a session is restored after EC2 host loss (either automatically by `--auto-replace` or manually by `mj resume` onto any target), Resume pulls the saved S3 `.mj/keep` files onto the destination target and verifies every SHA-256 before the restored worker starts, structurally preventing a fresh instance from mirroring an empty `$MJ_KEEP_DIR` over saved S3 data. When the user intentionally suspends or destroys a session (or moves it onto a non-S3 target), the daemon deletes the session's S3 prefix behind the existing keep-discard consent flow.

To complete the user's request cleanly, this plan also tracks wiring `.mj/keep` and the EC2 S3 keep model into Mjolnir's checkpointing documentation, localized mirrors (`es`, `fr`, `pt-br`), embedded agent assets (`session-state.md`, `SKILL.md`, `references/configuration.md`), and `AGENTS.md`.

## Progress

- [x] (2026-12-14 15:45Z) Completed read-only reconnaissance of docs/assets (`.mj/agents/8a1620755b4e70c63aee32e2008c1389/map.md`), `.mj/keep`/EC2/config/store (`.mj/agents/fa7bce16f2066bad423ff70266af21a5/map.md`), and live-sync/restore/lifecycle/IMDS watcher (`.mj/agents/a8e450a3d4c547d4bba295520b7f91dc/map.md`).
- [x] (2026-12-14 16:08Z) Authored self-contained ExecPlan `.agents/plans/ec2-keep-s3.md`.
- [x] (2026-12-14 18:47Z) Milestone 1: Pure-Go S3 SigV4 client/presigner (`core/s3_sigv4.go`), EC2 keep policy (`core/ec2_keep_s3.go`), AWS credential export (`targets/aws_credentials.go`), `mj ec2 create --keep-s3/--keep-bucket`, zero-I/O 3-state Settings UI (`keep_s3` / `keep_bucket` + l10n), and Relay Protocol 120 wire types.
- [x] (2026-12-14 18:47Z) Milestone 2: Store schema revision 203 (`session_keep_s3` and `ec2_keep_s3_bucket_setup` tables, FK `sessions(session_id)`, compatible migration directly above rev 202 with floor preserved at 201) and persistence API (`store/database_keep_s3.go`).
- [x] (2026-12-14 19:59Z) Milestone 3: Worker Unix keep-S3 scan/upload relay handlers (`worker_runtime_unix_keep_s3.go` with `openat`+`O_NOFOLLOW` traversal, pre-PUT single-part verification, multipart mutation abort, Windows unsupported stub) and `hel worker restore-keep-s3 --spec -` subcommand (`checkpoint/keep_s3_restore.go`, `worker/checkpoint.go`, `workerbin`, `targets.RestoreKeepS3ViaWorker`).
- [x] (2026-12-14 19:59Z) Milestone 4: Controller S3 sync/restore/delete orchestration (`controller/ec2_keep_s3.go`), `sessionruntime` provider hook (running after `ReleaseSync` under `ProjectMemorySyncGuard`), Resume pull-before-push gate, Suspend/Destroy/Move cleanup, and Spot IMDS watcher flush for all active Spot Podman hosts.
- [x] (2026-12-14 19:59Z) Milestone 5: End-to-end fake-S3 integration tests covering push, multipart upload, deletion, concurrent mutation handling, Spot interruption flush, Resume pull-before-push onto fresh targets, Suspend/Destroy/Move cleanup, and Spot-loss preservation.
- [x] (2026-12-14 18:47Z) Milestone 6: Wired `.mj/keep`, live-delta checkpoints, `--auto-replace`, and EC2 S3 keep into user docs (EN + 15 `es`/`fr`/`pt-br` mirrors), embedded agent assets (`session-state.md`, `SKILL.md`, `references/configuration.md`), and `AGENTS.md`.
- [x] (2026-12-15 02:02Z) Milestone 7: Polish fixes, full validation (`go-dev test`, `-race`, `gofmt`, Linux/Darwin/Windows `go-dev vet`, `sumcheck`, `golangci-lint`, `l10ncheck`, `go/scripts/build.sh`, docs checks), code review, and push to `origin/master`.

## Surprises & Discoveries

- Observation: `go/go.mod` intentionally carries zero AWS SDK dependencies. The existing `mj ec2` control plane invokes the `aws` CLI via `core.CommandExecutor`, AWS credential export uses `aws configure export-credentials --format process` in `go/internal/targets/aws_credentials.go:355` with `SensitiveOutput: true`, and the only S3 SigV4 code in the tree is a small read-only GET helper in `go/internal/microvm/mbx_proxy_s3.go:314`.
  Evidence: Recon map `keep-code-map` §2 (`go/internal/controller/ec2_aws.go:218`, `go/internal/targets/aws_credentials.go:355`, `go/internal/microvm/mbx_proxy_s3.go:314`).
- Observation: EC2 containers never dial the daemon's localhost HTTP server; all daemon-to-worker RPC rides daemon-initiated SSH relay proxies to the worker's Unix control socket. Therefore presigned PUT/UploadPart URLs must travel daemon-to-worker inside a new protocol-gated relay request (version 120), never via a worker-initiated HTTP callback to the daemon.
  Evidence: Recon map `keep-sync-protocol-map` §1 (`go/internal/sessionruntime/worker_client_connect.go:105-143`, `go/internal/worker/worker_runtime_unix.go:2573`).
- Observation: Real EC2 hosts created by `mj ec2 create` are stored as `[machines.<id>]` (`MachineSsh`) plus `[targets.<id>]` (`StoredTargetPodman` or `StoredTargetNitro`, which flattens `ContainerTemplate`), fused in memory into `TargetTemplateSshPodman` / `TargetTemplateSshNitro`. Putting `keep_s3` and `keep_bucket` on `ContainerTemplate` means `Ec2SwapTargetConfigLocked` (`go/internal/controller/ec2_swap.go:102-117`) preserves user overrides automatically across Spot host replacements, and the Settings UI can expose them selectively for EC2-backed targets just as `memory_hard_limit` is shown selectively by kind.
  Evidence: `go/internal/core/config_machines.go:327-465`, `go/internal/controller/ec2_swap.go:97-121`, `go/internal/client/settings_draft.go:149-169`.
- Observation: `go/internal/core/ec2_records.go:49` (`ec2StoredRecord` / `core.Ec2InstanceRef`) currently omits the `spot` boolean that `controller.Ec2Record` already writes to `<config>/ec2/<operation>/resources.json`. Adding `Spot bool` to `core.Ec2InstanceRef` gives every layer one authoritative source for whether an EC2 target is a Spot host.
  Evidence: `go/internal/controller/ec2_record.go:31` vs `go/internal/core/ec2_records.go:29-65`.
- Observation: `go/internal/workerbin/testdata/cli-parse.txt` pins the worker CLI subcommand help listing, and `go/internal/workerstaging/worker_binary_tests_part5_test.go:1147` (`TestSessionStateInstructionsAreAppendedOnceForEveryHarness`) pins exact strings in `go/internal/core/assets/session-state.md` (`## Keeping your work across suspend and move`, `$MJ_KEEP_DIR`, `"Git-ignored files are never kept."`).
  Evidence: Recon map `keep-docs-map` §3 & §5; `go/internal/workerbin/cli.go:860`.
- Observation: `go/internal/daemon/daemon_ec2_replace_imds.go:112` currently gates the IMDSv2 Spot interruption watcher on `record.AutoReplace == true`, meaning non-auto-replace Spot instances never receive a pre-termination live mirror or `.mj/keep` flush.
  Evidence: Recon map `keep-sync-protocol-map` §4 (`daemon_ec2_replace_imds.go:112-166`).

## Decision Log

- Decision: Implement a single pure-Go AWS SigV4 S3 client and presigner in `go/internal/core/s3_sigv4.go` using only the Go standard library (no new `go.mod` dependency and no new Go package).
  Rationale: Avoids pulling the multi-megabyte AWS SDK into both `mj` and `mj-worker` binaries and avoids new package inventory churn (`worker-build-inputs.txt`, `logfmt`), while supporting deterministic local `httptest.Server` testing with real SigV4 verification.
  Date/Author: 2026-12-14, parent.

- Decision: Add `KeepS3 *bool` (`keep_s3`) and `KeepBucket *string` (`keep_bucket`) to `core.ContainerTemplate`, surfaced on EC2-backed `podman` and `nitro` targets in `config.toml`, Settings UI, and `mj ec2 create` (`--keep-s3`, `--keep-bucket`). Resolve all keep-S3 enablement and bucket/prefix policy through one function `core.ResolveEc2KeepS3Policy`.
  Rationale: Matches `.agents/plans/live-delta-checkpoints.md:254,316` ("on by default only for EC2 spot instances; checkbox in EC2 target settings and CLI option on `mj ec2`; `keep_bucket = \"s3://bucket/prefix\"` or `\"off\"`"), preserves overrides across Spot replacements in `Ec2SwapTargetConfigLocked`, and keeps one owner per fact.
  Date/Author: 2026-12-14, parent.

- Decision: Carry keep-S3 scan and presigned-upload instructions over two new protocol-120 relay requests (`keep_s3_scan` and `keep_s3_upload`, `RelayKeepS3Protocol = 120`), piggybacked inside `runLiveSyncInner` after `PublishGeneration` succeeds for non-final live syncs via an injected `KeepS3SyncProvider` on `SessionManagerControl`. Never log presigned URLs or record them in the relay journal.
  Rationale: Reuses `ProjectMemorySyncSlot` and the actor's single serialized sync task with zero new concurrency loops, avoids `sessionruntime -> controller` import cycles, automatically skips older/Windows workers via `RelayRequestSupportedAt`, and keeps credentials on the daemon so no instance role is ever needed.
  Date/Author: 2026-12-14, parent.

- Decision: Enforce the pull-before-push gate structurally by restoring S3 `.mj/keep` via a new worker subcommand `hel worker restore-keep-s3 --spec -` (JSON spec with presigned GET URLs streamed on stdin, never argv) inside `restoreCheckpointIntoFreshWorker` right after `runRestoreCommand` and before `startRestoredWorker`, while `syncExclusion` (`ProjectMemorySyncSlot.Checkpoint`) is held. Any S3 restore failure aborts Resume before the worker starts.
  Rationale: Guarantees by construction that no live-sync push (including `attach`) can run on a fresh instance until the saved S3 `.mj/keep` has been downloaded and SHA-256-verified onto disk, and populates `$MJ_KEEP_DIR` before the harness starts.
  Date/Author: 2026-12-14, parent.

- Decision: Suspend retains existing keep-discard consent and never uploads `.mj/keep` on final suspend sync; instead, the daemon deletes the session's S3 keep prefix (objects + incomplete multipart uploads + `session_keep_s3` row) on Suspend teardown, Destroy, and cross-target Move onto a different bucket/prefix (or non-S3 target). EC2 Spot loss fencing never deletes S3 keep.
  Rationale: Follows `.agents/plans/live-delta-checkpoints.md:252` verbatim ("Suspend is the existing point at which the keep directory disappears") and ensures Spot-interrupted sessions retain their S3 keep for automatic or manual Resume while intentional suspend/destroy/move-off does not leak S3 storage.
  Date/Author: 2026-12-14, parent.

- Decision: Extend `daemon_ec2_replace_imds.go` so active EC2 Spot hosts (both Podman and Nitro) with running sessions (plus disconnected sessions on auto-replace Podman hosts) are watched for IMDSv2 interruption notices even when `AutoReplace == false`, flushing both the live mirror and `.mj/keep` on notice while gating automatic replacement wakes strictly on `AutoReplace == true` and Podman runtime.
  Rationale: Satisfies `.agents/plans/live-delta-checkpoints.md:259` so users running Nitro or manual-resume Spot instances still get the ~2-minute pre-termination mirror and S3 keep flush without triggering Podman-only automatic replacement.
  Date/Author: 2026-12-14, parent.

- Decision: Keep `client.DraftOpen` 100% free of disk I/O by deriving EC2 target visibility purely from `core.IsEc2ManagedIdentityPath` and exposing `targets.<id>.keep_s3` as a 3-state `RowKindChoices` setting (`nil` = "Automatic (on for Spot)", `true` = "On", `false` = "Off") instead of reading `resources.json` inside `DraftOpen`.
  Rationale: `DraftOpen` runs synchronously on the TUI event loop and inside the daemon's `WithConfigOf` owner lock, so reading `resources.json` there violates the no-blocking-I/O rule. The 3-state choice reuses Mjolnir's existing optional-boolean `RowKindChoices` pattern (`build_cache.enabled`), needs zero async UI plumbing, and lets users reset `keep_s3` back to Automatic.
  Date/Author: 2026-12-14, parent.

- Decision: Pass serialized JSON bytes (`specJSON []byte`) to `targets.RestoreKeepS3ViaWorker` (`go/internal/targets/target_operations_worker.go`) rather than importing `checkpoint.KeepS3RestoreSpec` from `targets`.
  Rationale: `checkpoint` transitively imports `targets` (`checkpoint -> launchfence -> targets`), so marshaling in `controller` (which imports both) avoids an import cycle while keeping `WithSensitiveStdin` + `SensitiveOutput` in `targets`.
  Date/Author: 2026-12-14, parent.

- Decision: Buffer and SHA-256-verify single-part uploads (`<= 16 MiB`) in memory before issuing HTTP PUT, while streaming multipart uploads (`> 16 MiB`) and aborting them on `Changed: true`.
  Rationale: Streaming a single-part PUT directly to S3 could overwrite an existing S3 object with mid-mutation bytes before reporting `Changed: true`, leaving S3 inconsistent with the retained `session_keep_s3` hash and breaking Resume verification. Pre-PUT verification makes both single-part and multipart uploads atomic against concurrent writes.
  Date/Author: 2026-12-14, parent.

- Decision: Gate Move's S3 keep cleanup on `retireMoveSourceIfNeeded` (strictly after `CommitMoveDestinationOwns`), retain the old S3 destination across a Move/Resume onto another S3-enabled target until the first live sync uploads to the new bucket/prefix and swaps atomically, unify snapshot retirement across Suspend/Close, already-stopped Suspend, Move/Resume onto non-S3 targets, disabled sync, and empty keep directories via an explicit `Retired: true` flag (`Files: []`, `PrunePending: true`) persisted atomically in SQLite with zero synchronous remote S3 calls inside lifecycle admission, purge retired S3 records asynchronously in one drain-cancellable, `ProjectMemorySyncSlot.StartTurn()`-preemptible daemon background sweeper (`daemon_keep_s3_cleanup.go`, waking on startup, lifecycle completion, drain reopen, and exponential backoff until empty), and run `DeleteSessionKeepFromS3` before local archive deletion during Destroy (routed through `DestroyOutcome.cleanup` so `ForceDestroy` warns instead of getting stuck when AWS is unreachable).
  Rationale: Prevents Move rollback from losing source S3 backups, eliminates the zero-backup window when switching S3 buckets, ensures Suspend/Close/Move/Resume admission and daemon upgrade handoff never block on stalled AWS/S3 I/O while stopped sessions retry failed S3 deletions automatically in the background, prevents Resume from ever resurrecting retired files or racing with background cleanup, and honors `AGENTS.md`'s "Never leave the user stuck" rule for `mj destroy --force`.
  Date/Author: 2026-12-14, parent.

- Decision: Store S3 keep objects under content-addressed keys (`<prefix>blobs/<sha256>`) with publish-before-GC, preserve `Executable` and `CtimeNs` in the manifest/scan, resolve custom bucket regions via `HEAD` `x-amz-bucket-region`, gate S3 restore explicitly via `restoreIntoTarget.RestoreKeepFromS3` (false for in-place swaps), and page scans / batch uploads and restores against `core.MaxFrameBytes / 4` and 64 MiB transfer windows with per-batch credential refresh and presigned URL renewal.
  Rationale: Prevents in-flight syncs from overwriting or deleting blobs referenced by the last committed manifest, preserves runnable scripts and invalidates hash caches across mtime-preserving overwrites, handles cross-region custom buckets without following redirects, preserves live `.mj/keep` during in-place harness swaps, and prevents large keep directories or slow links from exceeding the 8 MiB relay frame cap or the 10-minute presigned URL TTL.
  Date/Author: 2026-12-14, parent.

- Decision: Unify all S3 blob pruning (incremental obsolete-blob GC and full prefix purge on Suspend/Destroy/Move-off/empty) into one `pruneKeepS3Destination` helper gated by a `PrunePending` flag in `manifest_json` (recorded before uploads start and cleared on clean commit when no prior/retried prune or mutation occurred), abort every owned multipart upload under `<prefix>blobs/<64-hex-sha256>` even when a retry already made that hash live, propagate EC2 record lookup failures via `core.LookupEc2HostForLocatorChecked` so unreadable `resources.json` files never trigger false S3 retirement, share one `core.ValidateKeepS3ManifestEntries` validator (canonical UTF-8 paths, unique entries, no file/directory ancestor collisions at any depth, size `< math.MaxInt64`, lower-hex SHA-256) between `commitAndPruneKeepS3` and `RestoreKeepS3`, emit optional `Unreadable` scan markers on child `fs.ErrPermission` (protecting prior saved entries at and below any unreadable file or directory root, continuing to sync readable siblings to the current destination even while a bucket/prefix switch is deferred, and skipping brand-new unreadable entries with a warning without infinite retries), track unfinished default-bucket creation durably in `ec2_keep_s3_bucket_setup` (rev 203) with per-key serialization so interrupted setup retries while genuinely pre-existing default buckets keep their settings, refresh saved AWS profile/account metadata on same-prefix syncs, reject non-UTF-8 filenames alongside backslashes/NULs at scan and restore boundaries, filter every list/version/multipart entry strictly to `<prefix>blobs/<64-hex-sha256>`, preserve explicit version IDs (including `"null"`) and fail visibly when bucket versioning cannot be verified, and surface keep-S3 sync/unstable-file failures to the session actor for backoff retry without overriding urgent Spot triggers or polluting mirror errors.
  Rationale: Eliminates duplicated obsolete-blob GC paths and the double-403/`null`-version fallback, prevents colliding cross-page or merged manifests from ever being published and blocking Resume, prevents unreadable EC2 records from retiring active S3 backups, keeps a single root-owned mode-0600 file or dir replacement from losing prior snapshots, blocking Spot flushes, stalling readable updates during destination switches, or looping quiet sessions indefinitely, avoids clobbering admin-configured encryption/lifecycle/tags on pre-existing default buckets while finishing partially configured newly created buckets, guarantees orphan multipart uploads and stale AWS profiles cannot persist silently, prevents invalid UTF-8 names from collapsing under JSON U+FFFD replacement, ensures daemon crashes mid-upload or retried migrations still prune orphaned blobs without adding list calls to clean additive uploads, keeps one bad filename from blocking the rest of `$MJ_KEEP_DIR`, prevents cross-session deletion under nested custom prefixes, guarantees obsolete blobs and transient keep failures retry automatically on quiet sessions, and keeps clean unchanged syncs at zero AWS calls.
  Date/Author: 2026-12-14, parent.

- Decision: Skip borrowed children in `resolveSessionKeepS3Policy` (`(known && !owns) || core.IsBorrowed(&locator)`), surface allowlisted credential-safe restore failure reasons from `hel worker restore-keep-s3` (keeping `SensitiveOutput = true` and never echoing raw stderr), and reject control/non-XML-1.0 characters in `ParseEc2KeepBucket` prefixes.
  Rationale: Borrowed subagents share their parent's container and cannot independently resume from a mirror, so skipping them structurally prevents `purgeBorrowedDescendantsInTx`'s FK cascade from ever orphaning S3 objects while keeping standalone orchestrator children eligible; allowlisted restore reasons give users actionable failure diagnostics (disk full, HTTP status, hash/size mismatch, case-insensitive collision remedy) without risking presigned URL leakage; rejecting control/non-XML chars in `keep_bucket` prefixes ensures S3 XML listing responses always unmarshal cleanly. Deferred shared cross-OS case-insensitive keep collisions (`#2149`) and adaptive slow-link batch sizing (`#2150`).
  Date/Author: 2026-12-14, parent.

- Decision: Remove the in-memory `ec2KeepS3DefaultBuckets.verified` cache (retaining the per-bucket lock and durable `ec2_keep_s3_bucket_setup` recovery) and return response-only `RootID` (`dev:ino` of the pinned root FD) in `RelayResponsePayloadKeepS3Scanned`.
  Rationale: Eliminates daemon-memory staleness if an operator externally deletes an empty default bucket while keeping clean unchanged syncs at zero AWS calls (1 `HeadBucket` only on upload syncs), and lets multi-page scans reject cross-page `$MJ_KEEP_DIR` root replacements cleanly before committing without adding request fields or DB state.
  Date/Author: 2026-12-14, parent.

## Outcomes & Retrospective

Completed all seven milestones with zero new `go.mod` dependencies and zero new Go packages:
- Pure-Go SigV4 S3 client/presigner (`go/internal/core/s3_sigv4.go`) with China endpoint (`cn-*`) and required `Content-MD5` support across bucket configuration and delete APIs.
- EC2 `.mj/keep` S3 policy (`go/internal/core/ec2_keep_s3.go`), zero-I/O Settings UI (`keep_s3` 3-state choice + `keep_bucket`), `mj ec2 create --keep-s3/--keep-bucket`, Relay Protocol 120 (`keep_s3_scan` with `RootID` + `keep_s3_upload`), and store schema rev 203 (`session_keep_s3` + `ec2_keep_s3_bucket_setup`, floor 201).
- Content-addressed blobs (`<prefix>blobs/<sha256>`), unified `pruneKeepS3Destination`, explicit `Retired` snapshots purged by a single drain-cancellable, `ProjectMemorySyncSlot.StartTurn()`-preemptible daemon background worker (`daemon_keep_s3_cleanup.go`), pull-before-push Resume gate (`hel worker restore-keep-s3 --spec -` with home-relative SSH path resolution and allowlisted credential-safe diagnostics), and IMDSv2 Spot watchers covering Podman and Nitro runtimes across machine-hosted target names.
- Wired `.mj/keep` and EC2 S3 keep prominently into English docs, 15 localized `es`/`fr`/`pt-br` pages, embedded agent assets, and `AGENTS.md`.
- Deferred follow-ups tracked in GitHub issues `#2149` (shared cross-OS case-insensitive keep path collisions) and `#2150` (adaptive slow-link batch sizing). Note: `docs/node_modules` was not installed in this clone, so `cd docs && npm run build` could not run locally (`node docs/scripts/sync-podman.mjs` verified cleanly).

## Context and Orientation

Mjolnir is a Go workspace under `go/` producing `go/bin/mj` (CLI, TUI, daemon, web server) and `go/bin/mj-worker` (deployed as `hel` on target hosts and inside containers). The daemon (`go/internal/daemon` over `go/internal/controller` and `go/internal/sessionruntime`) is the control plane; it owns SQLite (`go/internal/store`, current `schemaVersion = 200`, compatibility floor `193`), configuration (`go/internal/core/config*.go`), EC2 host records (`<config>/ec2/<operation>/resources.json` via `go/internal/core/ec2_records.go` and `go/internal/controller/ec2_record.go`), and live checkpoint mirrors (`session-mirrors/<session-id>/`). Workers (`go/internal/worker`, entry point `go/internal/workerbin`) run on target hosts/containers and serve a Unix control socket that the daemon reaches over SSH (`targets.SpawnSessionProxy`). Workers never connect back to the daemon over HTTP.

A session's `$MJ_KEEP_DIR` lives at `<checkout>/.mj/keep/<session-id>/`, created at harness startup by `core.InstallSessionKeepDir` (`go/internal/core/session_keep.go:188`) with strict symlink refusal on `.mj`, `.mj/keep`, and `<session-id>`, and excluded from Git via `.git/info/exclude` (`/.mj/keep/`). Cross-target Move streams `.mj/keep` directly from source to destination (`go/internal/checkpoint/move_stream.go`), using `ensureNoSymlinkedKeepAncestors` and atomic staged swap (`swapStagedKeepDir`). Live-delta checkpoints run inside `sessionruntime.runLiveSyncInner` (`go/internal/sessionruntime/session_manager_live_sync_run.go:137`), serialized per session by `core.ProjectMemorySyncSlot` (`go/internal/core/recovery_gate.go:240`). Resume acquires `ProjectMemorySyncSlot.Checkpoint(ctx)` in `resumeSessionWithOriginUnderPermit` (`go/internal/controller/controller_resume_session.go:201`) and holds it across archive synthesis, `restoreCheckpointIntoFreshWorker` (`go/internal/controller/controller_resume_restore.go:496`), `runRestoreCommand` (`:643`), and `startRestoredWorker` (`:263`).

All builds and tests use Go 1.27.4 via `go/scripts/go-dev` (working directory: repository root, package paths relative to `go/`) and runnable binaries via `go/scripts/build.sh`.

## Plan of Work

The implementation is structured into six cleanly separated milestones so Milestones 1, 2, and 3 can be implemented in parallel once interfaces are fixed, followed by Milestone 4 integration, Milestone 5 end-to-end tests, and Milestone 6 documentation.

### Milestone 1: Pure-Go S3 SigV4, EC2 Keep Policy, CLI/Settings, and Relay Protocol 120

Create `go/internal/core/s3_sigv4.go` (and `go/internal/core/s3_sigv4_test.go`) implementing a self-contained AWS SigV4 S3 client and presigner over `net/http`. It must provide virtual-hosted-style (for standard AWS endpoints `https://<bucket>.s3.<region>.amazonaws.com/<key>`) and path-style (automatically when a custom `Endpoint` URL is set for tests or non-AWS endpoints, or when a bucket name contains dots) URL construction, canonical RFC-3986 percent-encoding, header-signed control calls (`HeadBucket`, `CreateBucket`, `PutPublicAccessBlock`, `PutBucketEncryption`, `PutBucketLifecycleConfiguration`, `PutBucketTagging`, `CreateMultipartUpload`, `CompleteMultipartUpload`, `AbortMultipartUpload`, `ListObjectsV2`, `ListMultipartUploads`, `DeleteObjects`), and query-string presigning (`PresignGetObject`, `PresignPutObject`, `PresignUploadPart` signing `host`, setting `X-Amz-Security-Token` when present, `UNSIGNED-PAYLOAD`, and capping `X-Amz-Expires` to `[1, 900]` and the credential's remaining lifetime minus a 30-second safety margin). Include `Content-MD5` headers on `PutBucketLifecycleConfiguration`, `PutBucketTagging`, and `DeleteObjects`, and `x-amz-expected-bucket-owner` when `ExpectedOwner != ""`. Never include presigned query parameters or credentials in returned error strings.

Extend `go/internal/core/ec2_records.go` so `Ec2InstanceRef` carries `Spot bool`, populated from `ec2StoredRecord.Spot`. Add `KeepS3 *bool` and `KeepBucket *string` to `ContainerTemplate` in `go/internal/core/config_targets.go` (updating `containerTemplateKeys`, JSON marshal/unmarshal, and `targetTemplateValidate`). Add `ParseEc2KeepBucket(raw string)` and `ResolveEc2KeepS3Policy(template TargetTemplate, ec2Ref *Ec2InstanceRef) (Ec2KeepS3Policy, error)` in a new file `go/internal/core/ec2_keep_s3.go` (with unit tests in `ec2_keep_s3_test.go`) as the single authoritative policy owner. Export `ExportAwsProcessCredentials(ctx context.Context, profile *string, executor core.CommandExecutor)` in `go/internal/targets/aws_credentials.go` reusing the existing `aws configure export-credentials --format process` flow with `SensitiveOutput: true`.

Wire `--keep-s3` and `--keep-bucket` onto `mj ec2 create` in `go/internal/cli/ec2.go` and `go/internal/cli/ec2_create.go`, threading them through `controller.Ec2RegisterHostLocked` (`go/internal/controller/ec2_create.go`) so the created `[targets.<name>]` stores them. Wire `keep_s3` and `keep_bucket` into Settings UI (`go/internal/client/settings_schema.go`, `settings_page.go`, `settings_draft.go`, plus `go/internal/l10n/catalogs/{source,es,fr,pt-BR}.json`), showing them on EC2-backed `podman`/`nitro` targets in `DraftOpen`, defaulting `keep_s3` to `ec2Ref.Spot` and stripping untouched defaults on `ConfigFromDraft`.

Bump `RelayKeepS3Protocol uint32 = 120` and `RelayProtocolVersion = RelayKeepS3Protocol` in `go/internal/core/relay.go`. Add `KeepS3KnownFile`, `KeepS3ScannedFile`, `KeepS3UploadPart`, `KeepS3UploadItem`, `KeepS3UploadedPart`, `KeepS3UploadedItem`, `RelayRequestKeepS3Scan`, `RelayRequestKeepS3Upload`, `RelayResponsePayloadKeepS3Scanned`, and `RelayResponsePayloadKeepS3Uploaded` in `go/internal/core/relay_protocol.go` (wired into `RelayRequestMinimumProtocol`, method registry, and JSON marshaling/unmarshaling; add a redacting helper or avoid formatting URL fields in debug logs).

### Milestone 2: Store Schema Revision 201 (`session_keep_s3`)

Advance `schemaVersion` in `go/internal/store/database.go` to `sessionKeepS3Revision = 201` (keeping the compatibility floor at `193`, commented as Compatible because older daemons ignore the additive table). Add the migration step in `go/internal/store/database_schema.go` creating table `session_keep_s3` with primary key `session_id REFERENCES sessions(id) ON DELETE CASCADE` and columns `bucket`, `prefix`, `region`, `account`, `aws_profile`, `is_default_bucket`, `manifest_json`, `updated_at_ms`. Add `go/internal/store/database_keep_s3.go` and `database_keep_s3_test.go` defining `KeepS3ManifestFile`, `KeepS3Manifest`, `SessionKeepS3Record`, `LoadSessionKeepS3`, `SaveSessionKeepS3`, and `DeleteSessionKeepS3`, plus fresh-create, upgrade-from-200, cascade-on-session-delete, and compatibility-floor tests.

### Milestone 3: Worker Keep-S3 Scan/Upload Handlers and `restore-keep-s3` Subcommand

Add `go/internal/worker/worker_runtime_unix_keep_s3.go` (and `_test.go`) implementing the Unix worker handlers for `RelayRequestKeepS3Scan` and `RelayRequestKeepS3Upload`, dispatched from `go/internal/worker/worker_runtime_unix_requests.go` without writing to the relay journal or logging URLs. Scanning resolves `<checkout>/.mj/keep/<session-id>/` using the same checkout-top-level rules as `core.InstallSessionKeepDir`, refuses symlinked `.mj` / `.mj/keep` / `<session-id>` ancestors, walks regular files only (skipping symlinks and special files while counting skipped symlinks), reuses cached SHA-256 hashes when `{size, mtime_ns, inode}` matches `Known`, and computes SHA-256 on changed files. Uploading re-verifies symlink safety on each file, opens files without following symlinks, streams single-PUT or multipart byte ranges via `net/http` with exact `Content-Length` directly to the presigned S3 URLs, verifies the streamed bytes match `ExpectedSHA256` (returning a per-file `Changed: true` status if the file mutated concurrently so the daemon aborts/skips committing stale state), and returns the S3 `ETag` per object or per part.

Add `go/internal/checkpoint/keep_s3_restore.go` (shared cross-platform spec types `KeepS3RestoreSpec` and `KeepS3RestoreFile` plus `RestoreKeepS3(ctx, spec, httpClient)` using `ensureNoSymlinkedKeepAncestors`, temporary sibling stage dir, exact-size + SHA-256 verified downloads, symlink/traversal rejection, and atomic `swapStagedKeepDir` commit), wire `restore-keep-s3` (`--spec -`) in `go/internal/workerbin/cli.go`, `go/internal/worker/checkpoint.go`, `go/internal/targets/target_operations_worker.go`, and update `go/internal/workerbin/testdata/cli-parse.txt` and `go/internal/targets/target_operations_worker_test.go`.

### Milestone 4: Controller S3 Sync/Restore/Delete, Live-Sync Provider, Resume Gate, Cleanup, and Spot Watcher

Create `go/internal/controller/ec2_keep_s3.go` as the sole control-plane owner of S3 keep operations:
- `SyncSessionKeepS3(ctx, sessionID, config, client)`: resolves policy via `core.ResolveEc2KeepS3Policy`; returns `nil` immediately when disabled or worker protocol `< 120`; loads durable `session_keep_s3` row; calls `RelayRequestKeepS3Scan`; returns `nil` with zero AWS calls when nothing changed or was removed; exports credentials via `targets.ExportAwsProcessCredentials`; ensures default bucket on first upload (creating with public-access-block, AES256 encryption, 1-day abort-incomplete-multipart lifecycle rule, and `mj:managed=true`/`mj:purpose=keep` tags, caching verified default buckets per `(account, region, bucket)` in memory); plans single-PUT (<= 16 MiB) or 16 MiB multipart uploads and aborts any open multipart uploads on error/cancellation; calls `RelayRequestKeepS3Upload`; completes multipart uploads; deletes removed keys under the session prefix; saves (or deletes if empty) the `session_keep_s3` row; if the target's configured bucket/prefix changed from the prior row, best-effort deletes the old prefix after the new row commits.
- `RestoreSessionKeepS3(ctx, sessionID, backend, restoredCwd, executor)`: loads `session_keep_s3` row; if nil or empty manifest, returns `nil`; resolves `destKeepDir` via `resolveMoveKeepDir`; exports credentials for `row.AwsProfile`; presigns short-lived GET URLs; streams `KeepS3RestoreSpec` via stdin to `hel worker restore-keep-s3 --spec -`; returns any error directly so Resume aborts before `startRestoredWorker`.
- `DeleteSessionKeepS3(ctx, sessionID)` and `DeleteSessionKeepS3IfDestinationDiffers(ctx, sessionID, config, destTemplate, destEc2Ref)`: lists and deletes all objects under `row.Prefix`, aborts any incomplete multipart uploads under `row.Prefix`, and removes the `session_keep_s3` row.

Inject `KeepS3SyncProvider` into `SessionManagerControl` (`go/internal/sessionruntime/session_manager_handle.go`, `session_manager_actor.go`, `session_manager_live_sync_run.go`), installed by the daemon (`go/internal/daemon/daemon_runtime.go`), invoked inside `runLiveSyncInner` right after `PublishGeneration` succeeds for non-final live syncs (`!isFinal`), with failures logged clearly (and emitted as a deduplicated session warning without failing mirror publication).

Call `RestoreSessionKeepS3` inside `restoreCheckpointIntoFreshWorker` (`go/internal/controller/controller_resume_restore.go`) right after `runRestoreCommand` (`:643`) when `moveTransfer == nil`, before `startRestoredWorker` (`:263`). After Resume commits `Running` onto a destination target whose resolved S3 keep policy is disabled or points to a different bucket/prefix, best-effort call `DeleteSessionKeepS3IfDestinationDiffers` (logging a warning on failure, never failing the completed Resume).

Hook `DeleteSessionKeepS3` into Suspend teardown (`destroyAfterVerifiedSourceWith` in `go/internal/controller/controller_lifecycle.go`, after `SessionStateStopped` commits — behind existing keep-discard consent), Destroy (`DestroySessionControlled`, `ForceDestroySession`, `CleanupStoppedTarget`), and post-commit Move settlement (`controller_move_session_settle.go` via `DeleteSessionKeepS3IfDestinationDiffers`). Do NOT call it from `daemon_ec2_fence.go`.

Update `go/internal/daemon/daemon_ec2_replace_imds.go` (`imdsEligible` and notice handler) so all active EC2 Spot Podman hosts with running/disconnected sessions are monitored for IMDSv2 Spot notices to flush mirror + `.mj/keep`, while replacement wakes (`s.wakes.wake`) run only when `record.AutoReplace == true`.

### Milestone 5: End-to-End Integration Tests with Fake S3 Server

Add `go/internal/controller/ec2_keep_s3_test.go` (and daemon watcher test updates in `go/internal/daemon/daemon_ec2_replace_imds_test.go`) exercising a real local `httptest.Server` fake S3 implementing SigV4 signature verification (both header and presigned query), bucket creation/settings checks, single PUT, multipart upload/complete/abort, GET, ListObjectsV2, ListMultipartUploads, and DeleteObjects. Verify:
1. Empty `.mj/keep` performs zero AWS/S3 calls and does not create the default bucket.
2. First changed file lazily creates `mj-keep-<account>-<region>` with public access block, encryption, lifecycle rule, and tags, uploads file, persists `session_keep_s3`, and unchanged re-sync performs zero uploads.
3. Large file (> threshold, parameterized cleanly in tests) uploads via multipart, completes with valid ETags, and concurrent file mutation or context cancellation aborts the multipart upload without committing a corrupted manifest.
4. Deleting a file in `.mj/keep` removes the key from S3 and updates the manifest; deleting all files clears the `session_keep_s3` row.
5. Custom `keep_bucket = "s3://custom/pfx"`, `keep_bucket = "off"`, and non-Spot default OFF + `keep_s3 = true` opt-in behave per policy.
6. Resume pulls all files via `hel worker restore-keep-s3 --spec -` before worker start, verifies SHA-256, and aborts Resume visibly before starting the worker if S3 returns 404/corrupt data (proving empty-over-saved overwrites cannot occur).
7. Spot fencing preserves the S3 prefix and row; Suspend teardown, Destroy, and Move onto a non-S3 target delete the S3 prefix and row; Move between two targets sharing the same bucket+prefix preserves it.
8. Non-auto-replace Spot host runs the IMDSv2 watcher and triggers `ec2_spot_interruption` flush on notice without waking replacement.

### Milestone 6: Wire `.mj/keep` into Checkpointing Docs, Localized Mirrors, Embedded Assets, and `AGENTS.md`

Update English sources first:
- `docs/src/content/docs/durability.md`: update checkpoint sections to describe live-delta checkpoints (daemon-held `session-mirrors/` refreshed on turn end, commit, attach, Spot notice, and suspend) and add a dedicated explanation right beside checkpoint contents explaining `$MJ_KEEP_DIR` (`.mj/keep/<session-id>/`) — excluded from checkpoints, travels on Move, discarded on Suspend, and synced directly to S3 via daemon-presigned URLs on EC2 Spot targets (default ON, `mj-keep-<account>-<region>`) or opted-in non-Spot EC2 targets (`keep_s3`, `keep_bucket`) so Resume after Spot loss restores it automatically.
- `docs/src/content/docs/sessions.md`: expand `## Checkpoints` (`:212-216`) and cross-reference live checkpoints + EC2 S3 `.mj/keep`.
- `docs/src/content/docs/cli-reference.md`: document `--auto-replace`, `--keep-s3`, `--keep-bucket` under `mj ec2 create`, and connect Spot reclaim, Move, and Suspend sections to live checkpoints and EC2 S3 `.mj/keep`.
- `docs/AWS.md` (source for generated `aws.md`): document Spot `--auto-replace`, pre-termination IMDSv2 flush, and EC2 `.mj/keep` S3 presigned sync/restore (`mj-keep-<account>-<region>`, `--keep-s3`, `--keep-bucket`).
- `go/internal/core/assets/session-state.md`: keep the exact heading and phrases pinned by `TestSessionStateInstructionsAreAppendedOnceForEveryHarness`, while adding clear guidance connecting `$MJ_KEEP_DIR` to live checkpoints and EC2 S3 backup/restore across Spot replacement.
- `go/internal/core/assets/skills/mj/SKILL.md` and `go/internal/core/assets/skills/mj/references/configuration.md` (source for generated `configuration.md`): document `keep_s3`, `keep_bucket`, `--auto-replace`, live checkpoints, and EC2 S3 keep behavior.
- `AGENTS.md`: add a concise note beside the checkpoint / EC2 rules pointing agents to `.mj/keep` (`$MJ_KEEP_DIR`) and its EC2 S3 presigned sync/restore model.
- Refresh localized mirrors (`es`, `fr`, `pt-br`) for `durability.md`, `sessions.md`, `cli-reference.md`, `aws.md`, and `configuration.md` using `.agents/docs/translation-glossary.md` and stamp each with `node docs/scripts/translations.mjs stamp <locale>/<page>`.

## Concrete Steps

All Go commands run from the repository root with Go 1.27.4 on `PATH`:

    export PATH="/home/jonathan/go/pkg/mod/golang.org/toolchain@v0.0.1-go1.27.4.linux-amd64/bin:$PATH"

1. Focused unit & integration tests across touched packages:

    go/scripts/go-dev test -count=1 ./internal/core -run 'TestS3SigV4|TestEc2KeepS3|TestRelayKeepS3|TestTargetTemplate'
    go/scripts/go-dev test -count=1 ./internal/store -run 'TestSessionKeepS3|TestSchema'
    go/scripts/go-dev test -count=1 ./internal/checkpoint -run 'TestRestoreKeepS3'
    go/scripts/go-dev test -count=1 ./internal/worker -run 'TestKeepS3'
    go/scripts/go-dev test -count=1 ./internal/workerbin ./internal/targets -run 'Test.*Worker|TestCliParse'
    go/scripts/go-dev test -count=1 ./internal/workerstaging -run 'TestSessionStateInstructions'
    go/scripts/go-dev test -count=1 ./internal/client -run 'TestSettings.*Keep|TestSettingsPage'
    go/scripts/go-dev test -count=1 ./internal/controller -run 'TestEc2KeepS3|TestEc2Create|TestMirror'
    go/scripts/go-dev test -count=1 ./internal/sessionruntime -run 'TestLiveSync'
    go/scripts/go-dev test -count=1 ./internal/daemon -run 'TestEc2Replacement'
    go/scripts/go-dev test -count=1 ./internal/cli -run 'TestEc2'

2. Race detector on concurrent/HTTP/actor tests:

    CGO_ENABLED=1 go/scripts/go-dev test -race -p 4 -count=1 ./internal/core -run 'TestS3SigV4'
    CGO_ENABLED=1 go/scripts/go-dev test -race -p 4 -count=1 ./internal/worker -run 'TestKeepS3'
    CGO_ENABLED=1 go/scripts/go-dev test -race -p 4 -count=1 ./internal/controller -run 'TestEc2KeepS3'
    CGO_ENABLED=1 go/scripts/go-dev test -race -p 4 -count=1 ./internal/daemon -run 'TestEc2ReplacementImds'

3. Formatting, cross-platform vet, sumcheck, linter, localization, and binary build:

    gofmt -l go/internal/core go/internal/store go/internal/checkpoint go/internal/worker go/internal/workerbin go/internal/targets go/internal/client go/internal/controller go/internal/sessionruntime go/internal/daemon go/internal/cli
    go/scripts/go-dev vet ./internal/... ./cmd/...
    GOOS=darwin go/scripts/go-dev vet ./internal/... ./cmd/...
    GOOS=windows go/scripts/go-dev vet ./internal/... ./cmd/...
    go/scripts/go-dev vet -vettool=/tmp/mj-sumcheck ./internal/... ./cmd/...
    (cd go && GOLANGCI_LINT_CACHE=/tmp/golangci-lint-cache golangci-lint run --allow-parallel-runners ./internal/core ./internal/store ./internal/checkpoint ./internal/worker ./internal/workerbin ./internal/targets ./internal/client ./internal/controller ./internal/sessionruntime ./internal/daemon ./internal/cli)
    go -C go/scripts/l10ncheck run . ../..
    go/scripts/build.sh

4. Documentation build & link verification:

    (cd docs && npm run build)

## Validation and Acceptance

Acceptance requires all of the following observable behaviors verified by automated tests:
- A Spot EC2 target defaults to S3 `.mj/keep` enabled with bucket `mj-keep-<account>-<region>` and prefix `<session-id>/`; a non-Spot EC2 target defaults to disabled unless `keep_s3 = true` or `keep_bucket = "s3://..."` is set; `keep_bucket = "off"` disables S3 keep even on Spot targets; Settings UI renders the `keep_s3` checkbox and `keep_bucket` field on EC2 targets and hides them on local/non-EC2 targets.
- When `$MJ_KEEP_DIR` is empty, live sync performs zero AWS credential exports and zero S3 requests.
- When files are written to `$MJ_KEEP_DIR`, live sync creates the default bucket lazily with public access blocked, AES-256 encryption, and a 1-day abort-incomplete-multipart rule, presigns short-lived URLs on the daemon, uploads directly from the worker (single PUT for small files, multipart for large files), deletes removed files from S3, and persists the manifest in `session_keep_s3`.
- When Resume runs after EC2 Spot loss (or manual resume onto any target), `hel worker restore-keep-s3 --spec -` downloads and SHA-256-verifies every saved file into the destination `$MJ_KEEP_DIR` before `startRestoredWorker` launches; an S3 download/hash error aborts Resume before worker startup so no empty push can overwrite S3.
- Spot loss fencing preserves the S3 keep prefix; Suspend teardown, Destroy, and cross-target Move onto a non-S3 target (or different bucket/prefix) delete the S3 prefix and incomplete multipart uploads.
- An active EC2 Spot host without `--auto-replace` still runs the IMDSv2 watcher and flushes mirror + `.mj/keep` on interruption notice without triggering automatic replacement.
- All Go tests (including `-race`), cross-platform vets, sumcheck, `golangci-lint`, `l10ncheck`, `go/scripts/build.sh`, and `cd docs && npm run build` pass with zero errors and zero skipped tests.

## Idempotence and Recovery

- Default bucket creation tolerates `BucketAlreadyOwnedByYou` and re-applies idempotent bucket security settings (public access block, encryption, lifecycle rule, tags); `BucketAlreadyExists` (owned by another AWS account) fails visibly with a clear message instructing the user to set `keep_bucket = "s3://<their-bucket>"`.
- Interrupted multipart uploads are aborted immediately on error/cancellation and backed up by the 1-day bucket lifecycle rule and prefix-delete cleanup.
- Interrupted `restore-keep-s3` removes its staging directory without touching any prior destination directory and leaves `session_keep_s3` untouched so retrying Resume succeeds cleanly.
- Prefix deletion paginates all objects and multipart uploads and treats already-missing buckets/keys as success, making retries across Suspend, Destroy, and deferred cleanup idempotent.
- Store migration 201 is additive and compatible; rolling back or opening from revision 200 to 201 requires no data rewrite.

## Artifacts and Notes

- Recon maps from initial investigation:
  - `.mj/agents/8a1620755b4e70c63aee32e2008c1389/map.md` (docs, locales, embedded assets)
  - `.mj/agents/fa7bce16f2066bad423ff70266af21a5/map.md` (`.mj/keep`, AWS/EC2, config, store schema)
  - `.mj/agents/a8e450a3d4c547d4bba295520b7f91dc/map.md` (relay protocol, actor, restore, lifecycle, IMDS watcher)

## Interfaces and Dependencies

In `go/internal/core/s3_sigv4.go`:

    type S3Credentials struct {
        AccessKeyID     string
        SecretAccessKey string
        SessionToken    string
        Expiration      *time.Time
    }

    type S3Client struct {
        Region        string
        Endpoint      string // optional test/custom endpoint; empty uses standard AWS S3 virtual-hosted endpoint
        Credentials   S3Credentials
        ExpectedOwner string // optional AWS account ID for x-amz-expected-bucket-owner on default bucket
        HTTPClient    *http.Client
        Now           func() time.Time
    }

    type S3CompletedPart struct {
        PartNumber int
        ETag       string
    }

    type S3MultipartUpload struct {
        Key      string
        UploadID string
    }

In `go/internal/core/ec2_keep_s3.go`:

    type Ec2KeepS3Policy struct {
        Enabled         bool
        Bucket          string
        BasePrefix      string // normalized, no leading/trailing slash; empty when at bucket root
        IsDefaultBucket bool
        Region          string
        ExpectedAccount string
        AwsProfile      *string
    }

    func (p Ec2KeepS3Policy) SessionPrefix(sessionID string) string
    func ParseEc2KeepBucket(raw string) (off bool, bucket string, prefix string, err error)
    func ResolveEc2KeepS3Policy(template TargetTemplate, ec2Ref *Ec2InstanceRef) (Ec2KeepS3Policy, error)

In `go/internal/core/relay.go` and `go/internal/core/relay_protocol.go`:

    const RelayKeepS3Protocol uint32 = 120
    const RelayProtocolVersion = RelayKeepS3Protocol

    type KeepS3KnownFile struct {
        Path    string `json:"path"`
        Size    uint64 `json:"size"`
        MtimeNs int64  `json:"mtime_ns"`
        Inode   uint64 `json:"inode"`
        SHA256  string `json:"sha256"`
    }

    type RelayRequestKeepS3Scan struct {
        Known []KeepS3KnownFile `json:"known"`
    }

    type RelayRequestKeepS3Upload struct {
        Uploads []KeepS3UploadItem `json:"uploads"`
    }

In `go/internal/store/database_keep_s3.go`:

    type KeepS3ManifestFile struct {
        Path    string `json:"path"`
        Size    uint64 `json:"size"`
        MtimeNs int64  `json:"mtime_ns"`
        Inode   uint64 `json:"inode"`
        SHA256  string `json:"sha256"`
        ETag    string `json:"etag,omitempty"`
    }

    type KeepS3Manifest struct {
        Files []KeepS3ManifestFile `json:"files"`
    }

    type SessionKeepS3Record struct {
        SessionID       string
        Bucket          string
        Prefix          string
        Region          string
        Account         string
        AwsProfile      *string
        IsDefaultBucket bool
        Manifest        KeepS3Manifest
        UpdatedAtMs     int64
    }

In `go/internal/sessionruntime/session_manager_handle.go`:

    type KeepS3SyncProvider func(ctx context.Context, sessionID string, client *RelayClient) error
    func (c *SessionManagerControl) InstallKeepS3SyncProvider(provider KeepS3SyncProvider)

In `go/internal/checkpoint/keep_s3_restore.go`:

    type KeepS3RestoreFile struct {
        Path   string `json:"path"`
        Size   uint64 `json:"size"`
        SHA256 string `json:"sha256"`
        URL    string `json:"url"`
    }

    type KeepS3RestoreSpec struct {
        DestinationKeepDir string              `json:"destination_keep_dir"`
        Files              []KeepS3RestoreFile `json:"files"`
    }

    func RestoreKeepS3(ctx context.Context, spec *KeepS3RestoreSpec, httpClient *http.Client) error

---

Revision note (2026-12-14): Initial self-contained ExecPlan written from the three completed reconnaissance maps and live-delta-checkpoints Milestone 5 decisions.
