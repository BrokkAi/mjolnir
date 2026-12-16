# Unify Decisions Inbox, Dashboard `IdleFor`, and Question Attention

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This repository keeps its ExecPlan standard in `.agents/PLANS.md`. Maintain this document in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Today, Mjolnir splits "is this session done?" and "does this session need my answer?" across inconsistent predicates and surfaces. The daemon's dashboard verdicts and attention projection still rely on raw `core.Classify` / GLiDE inferred-idle state instead of the shared `core.IdleFor` quiescence verdict, and `core.IdleFor` has no visibility into daemon-managed sub-agents while `SessionVerdict.Idle` does not fold in sub-agents. Meanwhile, the Decisions inbox shows only explicit `propose_decision` cards and live permission/elicitation forms: it omits plain GLiDE-detected questions (`NeedsInput` / `?`) and gives no actionable inbox card when an agent finishes a piece of work and becomes ready to suspend or take follow-up instructions. In the reverse direction, an open `propose_decision` card does not set the daemon's `SessionAttentionNeedsInput` (`?`) status, so TUI patched it locally, Desktop mapped it to `important`, and Web session summaries did not show it as needing input at all.

After this change, a single daemon-owned `IdleFor`-based subtree-idle decision drives dashboard idle/busy status and Decisions work-complete notices across Go TUI, Web, and Electron Desktop. Whenever a live top-level session finishes agent work (transitions from known-busy to known-idle with no running descendants, active reviews, pending classification, `Expecting` wait, open question, or failure), a "Work complete" card appears in the Decisions inbox with **Quick Reply**, **Suspend**, **Dismiss**, **Go to Session**, and **Skip**. If the session resumes progress (from a user reply, delivered mail, or unnoticed background activity), the card automatically disappears from Decisions, and unexpected resumptions (not caused by user input, waking mail, or a user shell) are logged as `false-idle` records in the daemon's `jev-decisions` log for offline mining. In the same Decisions inbox, GLiDE has-question (`NeedsInput` / `?`) cards now appear alongside Decision Cards and elicitations with **Quick Reply**, **Dismiss** (without **Suspend**), **Go to Session**, and **Skip**, and dismissing a `?` without answering logs a `question-dismissed` record in `jev-decisions` so false positives can be mined directly. Finally, open visible `propose_decision` cards and live elicitations both produce daemon-owned `SessionAttentionNeedsInput` (`?`) on the session summary across TUI, Web, and Desktop without synthesizing duplicate empty notification cards or phone pushes.

## Progress

- [x] (2026-12-15 19:05Z) Completed read-only reconnaissance across `core`, `worker`, `store`, `daemon`, `server`, `tui`, `web`, and `desktop`, plus independent two-oracle architecture audit.
- [x] (2026-12-15 19:10Z) Authored ExecPlan `.agents/plans/decisions-work-complete-and-idlefor.md`.
- [x] (2026-12-15 19:32Z) Milestone 1: Core & daemon unified `IdleFor` dashboard idle, `SubtreeIdle`, `TurnImminent` deadline timer, and daemon-owned `?` attention for open Decision Cards.
- [x] (2026-12-15 19:50Z) Milestone 2: SQLite `session_work_complete` migration (revision 205), atomic `ReconcileWorkComplete`, supervised work-complete tracker, `false-idle` logging, and GLiDE `?` `question-dismissed` logging.
- [x] (2026-12-15 19:52Z) Milestone 3: Go TUI Decisions inbox parity (work-complete + GLiDE `?` with Quick Reply, Dismiss, Suspend on work-complete, Skip), removal of local-`?` overlay, and `IdleFor`-driven rendering.
- [x] (2026-12-15 20:00Z) Milestone 4: Web & Electron Desktop Decisions inbox parity (work-complete + GLiDE `?`, Quick Reply, Dismiss, Suspend on work-complete, ephemeral Skip, `?` summaries, and rebuilt `go/internal/server/data/web/dist`).
- [x] (2026-12-15 20:29Z) Addressed Review Round 1 & Round 2 findings: coalesced/downtime completion baselines, older parent cancellation isolation, shared `SessionActivity.WithDaemonIdle` for TUI & Web non-idle labels, older-worker question dismissal hiding and distinct keys, mixed stack rendering, and stable Decision session-group React keys.
- [x] (2026-12-15 21:15Z) User selected `fix_in_place` on Round-3 check-in (`dec_eb768518ebb993c7797b75df8161fa56`): simplified Work Complete baseline invariant (`!exists` on idle always baselines; migration 205 creates an empty table; brand-new `Provisioning` sessions seed ordinal 0 at first insert), added subtree-member `false-idle` attribution (`resumed_session_ids`), and aligned `server_api_wait.go` onto `operational.DashboardIdle`.
- [x] (2026-12-15 21:45Z) Addressed Review Rounds 4–6 (`dec_ace3cb55746dfbb8fddbc6fcad42f556` selected `fix_three_attention_bugs`) and Round 7: preserved descendant idle blockers across `server_api_wait.go` live refresh, kept pre-episode completion ordinals when arming, attributed held descendants in `false-idle`, seeded ordinal-0 baselines in `saveNewSessionWithPreferencesTo`, preserved retained pre-stack worker question and important assessments during `DashboardIdleUnknown`, kept user shells and pending assessments non-agent-busy during unknown inventory, lifted suspended sessions with open visible Decision Cards to `NeedsInput` while clearing stale legacy dismissal targets, and unified work-complete cards into `selectPriorityEntries` for Activity and Desktop Send & Next.
- [x] (2026-12-15 22:05Z) Addressed Review Round 8 findings: shared a single `now` reading between `buildObservationAt` and `turnImminentEnd` (with immediate wake if already expired) in `server_api_wait.go`, and simplified Decision Card `NeedsInput` lift in `daemon_attention.go` to preserve `?` during checkpointing and live moves.
- [x] (2026-12-15 22:27Z) User selected `fix_clock_and_rereview` on Round-9 check-in (`dec_7b40fcae04f0dc6a74a6a809d71c0438`; 2/2 oracles agreed): moved `nowMs := core.EpochMillis()` after `r.feed.Lock()` and `withOwner2` in `go/internal/daemon/daemon_feed.go` with regression test `TestCaptureRuntimeReadsClockAfterLockAndWorkerCapture`.
- [x] (2026-12-15 22:55Z) Completed Review Rounds 10–12 (open decisions/questions ordered ahead of Work Complete in TUI preview/deck and Web Decisions; session-keyed Web Work Complete quick-reply drafts; Round-12 baseline advanced at `4c8cb850cb` via `dec_0c2283badde31bdebfbb46c397753442`), merged `origin/master` (`d6eb2877f8`, Waterfall Activity feed `60e5f0d2a9`) with Decisions-first Priority band & Desktop chrome, deduplicated `subagentWaitingForBackground`, removed the enum `CHECK` constraint from unpushed revision 205, and resolved Merge Review Rounds 1–3 (`dec_bb2e0a36464455ea10d94440cf42a5bb` selected `fix_two_ui_bugs_and_rereview`: TUI click/hitbox fixes, Web `activitySinceViewed.ts` evicted/unmuted Work Complete retention, Desktop titlebar bell count alignment, unused `(*CardIdentity).episodeID` cleanup, and rebuilt `go/internal/server/data/web/dist`).
- [x] (2026-12-15 23:28Z) Milestone 5: Resolved Round 4 findings (Decisions ordinary card header clicks in `priority_cards.go`, hidden fallback `needs_input` identity preservation in `activitySinceViewed.ts`), filed `BrokkAi/mjolnir#2164` and cleared Round 5 review, passed full validation (`golangci-lint`, `build.sh`, Go core/wiretypes/store/server/client/tui/sessionruntime/daemon, Web 623/623, Desktop 42/42), and pushed `0f28edd85c` to `origin/master`.

## Surprises & Discoveries

- Observation: `SessionVerdict.Idle` (`is_idle` on the HTTP API) is explicitly documented and tested as *own-worker idle*, separate from `subtree_idle`. `go/internal/daemon/daemon_verdicts_test.go:339-390` asserts that a parked intermediate and its parent remain `Idle == true && Working == true` while a grandchild works, and `go/internal/server/server_api_types.go:131-134,937-939`, `go/internal/cli/api_commands.go:3016-3045`, `go/internal/cli/acp_serve.go:870`, and `go/internal/server/server_api_wait.go:627-638` rely on that distinction.
  Evidence: Direct source inspection and both oracle audits confirmed that folding descendants into `SessionVerdict.Idle` would break existing API contracts and tests. Adding `SessionVerdict.SubtreeIdle` beside `SessionVerdict.Idle` preserves every caller while giving one shared subtree-idle owner.

- Observation: `core.WorkerReplacementAutomaticUpgrade` is `iota == 0`, so a zero-valued `core.IdleContext{Harness: h}` asks the automatic-upgrade question and treats legacy Antigravity workers as permanently non-idle (`go/internal/core/activity.go:802-811,1108-1121`).
  Evidence: Direct read of `go/internal/core/activity.go`. Adding a named `core.NewDashboardIdleContext(harness)` constructor with `WorkerReplacementOther` avoids accidental zero-value upgrade semantics.

- Observation: Worker `activeMonitors` are already exported in `RelayOperationalState.BackgroundCommands` with the `"monitor:"` ID prefix (`go/internal/worker/relay_background.go:427-435`), just like `"antigravity:"` tasks (`go/internal/core/relay_snapshot.go:728-755`). Today, `BackgroundNeeded == false` could wrongly release monitors when the daemon calls `RelayOperationalState.IdleFor` without `ActiveMonitors`.
  Evidence: Direct read of `go/internal/worker/relay_background.go:427-435` and `go/internal/core/relay_snapshot.go:718-755`. Counting `"monitor:"` entries inside `RelayOperationalState.IdleFor` gives accurate monitor blocking on the daemon with zero worker protocol changes.

- Observation: `core.TurnImminent` expires 60 seconds after `TaskSettledAtMs` purely by wall clock (`go/internal/core/activity.go:155-170`). `daemon_feed.go:773-775` short-circuits identical inputs and `daemon_verdicts.go:606-659` only recomputes changed session IDs, so without a deadline timer a session whose last event arrived inside the 60-second window would stay non-idle until an unrelated change occurred.
  Evidence: Direct read of `go/internal/daemon/daemon_feed.go:773-775` and `go/internal/core/activity.go:155-170`.

- Observation: `web/src/features/notifications/notificationsLogic.ts:154-176` turns any row with `row.attention === 'needs_input'` into an Activity `InboxItem` even when `row.notification_card` is absent, and three Web components (`DecisionCardItem.tsx:54`, `NotificationsView.tsx:426`, `InlineElicitationCard.tsx:143`) check `row.attention === 'working'` instead of `row.verdict.working` for the live working/idle label.
  Evidence: Direct read of those files. Making `daemon_attention.go` set `needs_input` for open Decision Cards requires updating both so Decision Cards neither create phantom Activity rows nor mislabel working sessions as Idle.

- Observation: `core.NotificationStackEntry.IsUnread` panics on any unknown `NotificationKind` (`go/internal/core/attention.go:53-61`), and `NotificationStack` is worker-owned and checkpoint-archived (`ArchiveSchemaVersionNotificationStack = 12`). Adding a third stack kind would break older readers, mix daemon-owned subtree transitions with worker-owned turn stacks, and trigger unwanted Web Push phone notifications (`go/internal/store/web_push.go:486-574`).
  Evidence: Direct read of `go/internal/core/attention.go` and `go/internal/store/web_push.go`.

## Decision Log

- Decision: Keep `SessionVerdict.Idle` as own-worker idle (computed via `core.IdleFor` + `DashboardIdle`) and add `SessionVerdict.SubtreeIdle` (own idle and no non-idle live descendants and not `ReviewWorking` and not `held`) plus `SessionVerdict.WorkComplete *core.WorkCompleteNotice`.
  Rationale: Preserves the documented and tested `is_idle` vs `subtree_idle` API contract while giving dashboard attention, `mj wait`, TUI, Web, and Desktop one daemon-owned subtree-idle verdict and carrying work-complete notices over the existing `SessionVerdict` delta transport without extra metadata-map plumbing.
  Date/Author: 2026-12-15 / Parent

- Decision: Define a three-valued dashboard idle state (`DashboardIdleUnknown`, `DashboardIdleBusy`, `DashboardIdleIdle`) driven by `core.NewDashboardIdleContext(harness)` (`WorkerReplacementOther`, `Suspend: true`, `IgnoreCheckpointBarrier: true`) combined with `ActivityState().IsIdle()` (which covers `Expecting`, `Goal`, `Retry`, and `CheckingQuota`) and `Assessment.Status != StatusPending`.
  Rationale: A two-valued bool makes disconnects, restarts, transitions, routine checkpoints, and unsynchronized provider inventories look like busy→idle edges and triggers spurious work-complete notices and `false-idle` logs. Requiring `ActivityState().IsIdle()` and non-Pending assessment prevents turns ending with unseen background work (`Expecting`/`Wait`) or mid-classification from flashing idle while still letting `IdleFor` veto GLiDE's `InferredIdleSinceMs` override of visible needed background work and keeping `StatusFailed` retries from wedging idle forever (matching `wait_policy.go:286-320`).
  Date/Author: 2026-12-15 / Parent

- Decision: Keep `core.Classify` unchanged in the worker and move dashboard consumers (`ownVerdict`, `daemon_attention`, `semanticQuestion`, TUI `render_sessions`) onto the daemon verdict / `DashboardIdle`.
  Rationale: Changing `core.Classify` directly affects worker-side `DriverPresentAt`, command dispatch, and mixed worker versions. Moving dashboard consumers onto `IdleFor` satisfies the requirement safely without unintended dispatch regressions.
  Date/Author: 2026-12-15 / Parent

- Decision: Persist work-complete tracking in a dedicated SQLite table `session_work_complete` (schema revision `workCompleteRevision = descendantInterruptsRevision + 1`, revision 205) managed by a supervised daemon follower loop modeled on `runAlerts` (`daemon_push_delivery.go`) rather than writing SQLite inside `captureRuntime`. Track four states (`absent`, `armed`, `open`, `dismissed`) keyed by `episode_id`.
  Rationale: `AGENTS.md` forbids daemon-only memory that the database and workers cannot rebuild across restarts, and `captureRuntime` runs read-only under `r.feed.Lock()`. Persisting `armed` as well as `open` and `dismissed` preserves open notices across daemon restarts, catches busy→idle transitions that complete during a daemon handoff, guarantees never-busy sessions and pre-upgrade already-idle sessions stay `absent` (no upgrade flood), prevents user-shell open/close or cancelled/failed/question turns from emitting bogus finishes, and lets Dismiss atomically compare-and-update by exact `episode_id` via `NotificationDismissalWorkComplete` on the existing `/sessions/{id}/notifications/dismiss` endpoint.
  Date/Author: 2026-12-15 / Parent

- Decision: Keep general parent Suspend behavior unchanged in this plan; Work-Complete Suspend invokes the existing preflight and consent flow (`CommandIdSuspendSession` in TUI, `SuspendDialog` / preflight in Web).
  Rationale: Existing Suspend preflight already surfaces `ChildrenNotHandedBack`, untracked files, and active-work refusals cleanly, and Work-Complete cards are gated on `SubtreeIdle` so running children only arise by race. Changing parent Suspend's child-cascade contract is an independent lifecycle change outside this plan's scope.
  Date/Author: 2026-12-15 / Parent

- Decision: Apply open visible `DecisionCard` → `SessionAttentionNeedsInput` (`?`) in `daemon_attention.go` for active running/parked sessions (`!card.HiddenInPriority`, so muted sessions only lift for review check-ins) after `notificationCard` construction so no empty `NotificationCard` or duplicate Web Push is synthesized.
  Rationale: Matches `countsDecisionCard` and `HiddenInPriority` visibility consistently across TUI, Web, and Desktop while preserving `Failed`/`Unreachable`/`Archived`/transition precedence and allowing non-blocking `propose_decision` cards to show `?` while `verdict.Working` stays true.
  Date/Author: 2026-12-15 / Parent

- Decision: Log GLiDE `?` Dismiss-without-answer (`kind: "question-dismissed"`) in `daemon_actions.go` only after the worker accepts `RelayCommandDismissQuestion` or `RelayCommandClearNotifications`, keyed deterministically by command ID and entry ordinal, attaching assessment/GLiDE probabilities only when `Assessment.CompletedOrdinal` matches the dismissed entry's ordinal and flagging `explicit_handoff_or_cancellation` (`PromptCompletionInputRequired`) and mixed stacks separately. Log unexpected idle→busy resumptions (`kind: "false-idle"`) from the work-complete follower loop into the same daemon `DecisionLog` (`core.ControllerLogDir()`) plus `slog.Info`.
  Rationale: Only the daemon action knows whether a notification was explicitly dismissed without an answer versus cleared by user input. Writing to `core.DecisionLogOpen(core.ControllerLogDir())` uses the existing rotating JSONL infrastructure (`jev-decisions/decisions.*.jsonl`) already mined by offline scripts.
  Date/Author: 2026-12-15 / Parent

## Outcomes & Retrospective

All four implementation milestones are implemented across `go/` (core, wiretypes, store, daemon, server, tui), `web/`, and `desktop/`, with the embedded web bundle rebuilt under `go/internal/server/data/web/dist`.

- Dashboard idle and busy/subtree states now flow from `core.IdleFor` (`RelayOperationalState.DashboardIdle` + `"monitor:"` recognition + `TurnImminent` deadline timer) while keeping `SessionVerdict.Idle` own-worker-scoped and adding `SessionVerdict.SubtreeIdle` alongside it.
- Work-complete notices persist in SQLite (`session_work_complete`, revision 205), reconcile atomically against concurrent dismissals via `store.ReconcileWorkComplete`, auto-remove on renewed progress, and write `kind: "false-idle"` diagnostics to daemon `jev-decisions` on unexplained resumptions.
- GLiDE `?` (`NeedsInput`) notifications appear in the Decisions inbox across TUI, Web, and Desktop with Quick Reply, Dismiss (without Suspend), and Skip; accepted dismissals without an answer write deterministic-ID `kind: "question-dismissed"` records to daemon `jev-decisions` with matching-ordinal GLiDE context.
- Open visible `propose_decision` Decision Cards now set daemon-owned `SessionAttentionNeedsInput` (`?`) and `Verdict.NeedsPerson` without synthesizing empty `NotificationCard`s or duplicate pushes, removing TUI and Desktop workarounds.

Lessons learned during implementation:
- Testing whether `ActiveUserShells` is the sole blocker by re-evaluating `IdleFor` / `Classify` with `ActiveUserShells = 0` avoids fragile blocker-string matching and catches coexisting needed background work or `Expecting` states.
- `TurnImminent` uses inclusive `<=`, so the feed wake deadline must be `settled + ImminentTurnWindowMs + 1`.
- Exported `core.DecisionLog.Record` allows single-line deterministic-ID diagnostic records (eliminating noisy `pending` + `finished` pairs and giving clean last-line-wins retry deduplication in `core.JevRead`).
- Sharing `client.SessionActivity.WithDaemonIdle` between the daemon viewer projection and TUI `SessionRowFacts.clock` guarantees both surfaces suppress misleading raw `"Idle"` labels when `IdleFor` sees live monitors, agent terminals, or non-idle blockers, while preserving specific labels (`Checking response`, `Quota limit`, `Provider unavailable`).

Updated 2026-12-15 after addressing Review Round 1 and Round 2 findings prior to Round 3 review and final validation.

## Context and Orientation

Mjolnir is a Go workspace under `go/` (control-plane daemon `go/cmd/mj`, data-plane session worker `go/cmd/mj-worker`, terminal UI under `go/internal/tui/`) paired with a TypeScript/React web frontend under `web/` (compiled into `go/internal/server/data/web/dist`) and an Electron desktop wrapper under `desktop/` that mounts the same web `NotificationsView` and session store.

Key packages and files involved in this work:

- `go/internal/core/activity.go` defines `ActivityFacts`, `ActivityState`, `Classify`, `QuietAt`, `IdleContext`, `IdleVerdict`, and `IdleFor`. `IdleFor` returns ordered `SuspendBusyReason` blockers explaining why a worker cannot be stopped or held.
- `go/internal/core/relay_snapshot.go` defines `RelayOperationalState` (the worker's published live state), `BackgroundCommand` (including `"antigravity:"` and `"monitor:"` prefixed task IDs), and `RelayOperationalState.IdleFor`.
- `go/internal/core/attention.go` defines `SessionAttention` (`needs_input`, `important`, `unread`, `failed`, `unreachable`, `working`, `idle`, `inactive`, `unknown`), `NotificationKind` (`needs_input`, `important`), `NotificationStackEntry`, and `NotificationDismissal` (`failure`, `question`, `read_through`, `stack`).
- `go/internal/core/jev.go` implements the non-blocking rotating JSONL decision log (`DecisionLogOpen`, `JevDecision`, four 8 MiB `decisions.*.jsonl` segments). The daemon's controller log directory is `core.ControllerLogDir()`.
- `go/internal/store/database.go` and `go/internal/store/database_schema.go` own SQLite schema migrations (`schemaVersion` is currently `descendantInterruptsRevision`, revision 204).
- `go/internal/wiretypes/runtime_feed.go` defines `SessionVerdict`, `NotificationCard`, `RuntimeMetadata`, and `RuntimeProjection`, with value-equality checks in `sessionVerdictsEqual` and `runtime_metadata_equal.go`.
- `go/internal/daemon/daemon_verdicts.go` computes per-session `ownVerdict` and rolls up descendant/child activity in `projectActivityWithChildren`.
- `go/internal/daemon/daemon_attention.go` computes `SessionAttention`, `NotificationCard`, `NotificationDismissal`, and form holders from the projected runtime state (`update` and `projectStates`).
- `go/internal/daemon/daemon_feed.go` serializes runtime capture and publication (`captureRuntime`), reading open `DecisionCard`s before calling `projectActivityWithChildren` and `update`.
- `go/internal/daemon/daemon_push_delivery.go` and `go/internal/daemon/daemon_process_run.go` run supervised background observers subscribed to runtime revisions with `UpgradeActivityUnlessDraining` admission.
- `go/internal/daemon/daemon_actions.go` handles `dismissNotification` (`POST /sessions/{id}/notifications/dismiss` in `go/internal/server/server_api_dashboard.go`).
- `go/internal/daemon/server_runtime_snapshot.go`, `go/internal/server/server_viewer_types.go`, `go/internal/server/server_api_types.go`, and `go/internal/server/server_api_wait.go` project daemon state to HTTP/SSE clients and CLI commands.
- `go/internal/tui/priority.go`, `go/internal/tui/priority_cards.go`, `go/internal/tui/priority_view.go`, `go/internal/tui/notifications_pane.go`, `go/internal/tui/decision_cards.go`, `go/internal/tui/dashboard_sessions.go`, `go/internal/tui/render_sessions.go`, and `go/internal/tui/actions.go` implement the Go TUI dashboard and Priority (Activity / Decisions) pane.
- `web/src/api/types.ts`, `web/src/stores/useUiStore.ts`, `web/src/stores/useSessionStore.ts`, `web/src/stores/selectors.ts`, `web/src/features/notifications/notificationsLogic.ts`, `web/src/features/notifications/NotificationsView.tsx`, `web/src/features/notifications/DecisionCardItem.tsx`, `web/src/features/notifications/InlineElicitationCard.tsx`, `web/src/features/notifications/NotificationItem.tsx`, `web/src/features/dashboard/SessionCard.tsx`, and `web/src/features/lifecycle/SuspendDialog.tsx` implement the Web UI, shared with Electron Desktop (`desktop/src/app/model.ts`, `desktop/src/app/Sidebar.tsx`, `desktop/src/app/Conversation.tsx`, `desktop/src/app/Away.tsx`, `desktop/src/app/App.tsx`).

Terms used in this plan:

- **Decisions inbox**: The `Decisions` tab inside the Priority view (in Go TUI, Web, and Electron Desktop) that gathers actionable items awaiting a user's choice or follow-up.
- **Work-complete notice**: A daemon-owned Decisions item emitted when a live, unmuted, top-level session finishes agent work (transitions from known-busy to known-idle across its entire subtree with no open question or failure).
- **GLiDE has-question (`?`)**: A completed-turn `NotificationCard` with `NeedsInput` badge and no live elicitation form, produced either by the GLiDE end-of-turn classifier or by an explicit `PromptCompletionInputRequired` turn stop.
- **Subtree idle**: A session whose own worker is dashboard-idle and that has no busy/unknown live descendants, no active review work, and no held subagent background wait.
- **False-idle**: A diagnostic `jev-decisions` record logged when a session with an open or dismissed work-complete episode resumes agent progress on its own (without a new user prompt, waking mailbox delivery, or user-shell-only activity).

## Plan of Work

### Milestone 1: Unified `IdleFor` Dashboard Idle, `SubtreeIdle`, `TurnImminent` Expiry, and Decision-Card `?` Attention

In `go/internal/core/relay_snapshot.go`, add `BackgroundCommandMonitorCount(commands []BackgroundCommand) int` recognizing the `"monitor:"` ID prefix (matching `worker/relay_background.go:430`), and in `RelayOperationalState.IdleFor` populate `adjusted.ActiveMonitors = max(adjusted.ActiveMonitors, BackgroundCommandMonitorCount(s.BackgroundCommands))` so daemon-side `IdleFor` calls never release active monitors via `BackgroundNeeded == false`.

In `go/internal/core/activity.go`, add an `IgnoreCheckpointBarrier bool` field on `IdleContext` (honored alongside `BarrierIsOurs` in `IdleFor`), a named constructor `NewDashboardIdleContext(harness HarnessKind) IdleContext` setting `Replacement: WorkerReplacementOther`, `Suspend: true`, and `IgnoreCheckpointBarrier: true`, and a three-valued `DashboardIdleState` enum (`DashboardIdleUnknown`, `DashboardIdleBusy`, `DashboardIdleIdle`) plus `DashboardIdleResult` carrying `State`, `AgentBusy` (whether the non-idle cause includes actual agent/provider work rather than a bare user shell), `Blockers []string`, and `TurnImminentUntilMs *int64`. Implement `(s *RelayOperationalState) DashboardIdle(harness HarnessKind, nowMs int64) DashboardIdleResult` in `go/internal/core/relay_snapshot.go`:

- Return `DashboardIdleUnknown` when `s == nil`, `s.HarnessPreparationFailed()`, `s.CheckpointOnly`, `s.Execution == RelayExecutionStateClosed || s.Execution == RelayExecutionStateClosing`, `s.ACPReady != nil && !*s.ACPReady`, or when `IdleFor(&ctx, nowMs)` returns only provider-inventory-unsynced blockers (`SuspendBusyReasonUnknownBackgroundWork` — i.e., Kimi/Antigravity `BackgroundWorkKnown == false` or Codex `!GoalSynchronized`) and no other active work.
- Compute `verdict := s.IdleFor(&ctx, nowMs)`, `activity := s.ActivityState()`, and `assessmentPending := s.Assessment != nil && s.Assessment.Status == StatusPending`.
- Also inspect `TurnImminent`: when `TurnImminent(&facts, nowMs)` is true, populate `TurnImminentUntilMs = *facts.TaskSettledAtMs + ImminentTurnWindowMs` so the daemon feed can schedule a deadline wake.
- If `verdict.IsIdle() && activity.IsIdle() && !assessmentPending`, return `DashboardIdleIdle`.
- Otherwise return `DashboardIdleBusy`, setting `AgentBusy = true` whenever the non-idle cause is anything other than `ActiveUserShells > 0` alone (so opening/closing a user shell keeps `IdleFor` non-idle without arming work-complete or triggering a false-idle log).

In `go/internal/core/attention.go`, add `WorkCompleteNotice` (`EpisodeID string`, `CompletedOrdinal uint64`, `CompletedAtMs int64`, `IdleSinceMs int64`) and the `NotificationDismissalWorkComplete` variant (`{"work_complete":{"episode_id":"..."}}`) to `NotificationDismissal` and `unmarshalNotificationDismissal`.

In `go/internal/wiretypes/runtime_feed.go`, add `SubtreeIdle bool` (`json:"subtree_idle"`) and `WorkComplete *core.WorkCompleteNotice` (`json:"work_complete,omitempty"`) to `SessionVerdict`, updating `sessionVerdictsEqual` to compare both by value.

In `go/internal/daemon/daemon_verdicts.go`, pass a consistent capture timestamp `nowMs int64` into `ownVerdict` and `projectActivityWithChildren` (plus a `forcedIDs map[string]struct{}` set for `TurnImminent` deadline expiries):

- Compute `ownDashboard := core.DashboardIdleResult{State: core.DashboardIdleUnknown}` when disconnected/transitioning/checkpointing; for `SessionStateParked` treat own state as locally idle (`DashboardIdleIdle`, never arming new completion by itself); for connected `SessionStateRunning`, call `live.DashboardIdle(record.HarnessKind, nowMs)`.
- Set `ownVerdict.Idle` from `ownDashboard.State == core.DashboardIdleIdle` (preserving the documented own-worker meaning while moving it completely off raw `Classify`!). Keep `ownVerdict.Working` driven by actual computation (`live.IsComputing(form) || neededBackgroundHiddenByInference || held || launching || reviewIsWorking`) so pending forms, unknown inventory, `Expecting`, and `CheckingResponse` do not show spurious spinners, while needed visible background that GLiDE's `InferredIdleSinceMs` hid still counts as working.
- In `projectActivityWithChildren`, track descendant non-idle states (`descendantBusy` / `descendantUnknown`, covering Mjolnir workers, orchestrators, reviewers, oracles, and running native agents, walking through parked intermediates without treating retired children as blocking) and set `verdict.SubtreeIdle = verdict.Idle && !descendantBusy && !descendantUnknown && !verdict.ReviewWorking && !held`. Also record `SubtreeState` (`Unknown`/`Busy`/`Idle`) and `SubtreeAgentBusy` (whether own `AgentBusy`, any busy descendant, or `ReviewWorking` is active) internally for the work-complete tracker, and track the earliest upcoming `TurnImminentUntilMs` across all sessions.

In `go/internal/daemon/daemon_feed.go`, pass one `nowMs` per capture, schedule a wake timer for the earliest `TurnImminentUntilMs` (mirroring `sessionruntime/session_manager_delegation.go:48-63`), and when that timer fires, bypass `lastInputs.same` and pass the expired session IDs (and their ancestors) as forced dirty IDs into `projectActivityWithChildren` and `update`.

In `go/internal/daemon/daemon_attention.go`:

- Include `verdict.Idle`, `verdict.SubtreeIdle`, and `full.DecisionCards` changes (both added/changed and removed session IDs, including last-card removal) in `update`'s dirty-ID calculation.
- Replace raw `live.ActivityState().IsIdle()` in `projectStates` (`:768`) and `semanticQuestion` (`:380-427`) with the daemon verdict / `DashboardIdle` check, and fix the hardcoded parked (`:731-736`) and clean-review (`:750-752`) branches so a parked/clean-review session with busy descendants shows `Working` rather than `Idle`.
- Lift any active (`Running` or `Parked`) session with an open visible `DecisionCard` (`!card.HiddenInPriority` in `full.DecisionCards`) to `SessionAttentionNeedsInput` **after** `notificationCard` construction and unread/dismissal calculation (preserving `Archived`, `Failed`, `Unreachable`, transitioning, and failed-review precedence, and never synthesizing an empty `NotificationCard` or touching `NotificationDismissals`). Run `stampNeedsPerson` afterwards so `SessionVerdict.NeedsPerson` reflects it automatically.

In `go/internal/server/server_api_types.go` (`:937-938`) and `go/internal/server/server_api_wait.go` (`:627-638`), read `Verdict.SubtreeIdle` as the single subtree-idle source (retaining the fresher live-actor own-idle override in `server_api_wait.go`).

At the end of Milestone 1, `go/scripts/go-dev test ./internal/core ./internal/wiretypes ./internal/daemon ./internal/server` passes, including new tests proving: `IdleFor` monitors are never released by `BackgroundNeeded == false`; `Verdict.Idle` stays own-worker idle while `Verdict.SubtreeIdle` folds descendants and reviews; `TurnImminent` expiry flips `SubtreeIdle` without another worker event; and open visible `DecisionCard`s set `SessionAttentionNeedsInput` and `Verdict.NeedsPerson` without creating empty `NotificationCard`s or Web Push duplicates.

### Milestone 2: Durable Work-Complete Tracker, False-Idle Logging, and GLiDE `?` Dismiss FP Logging

In `go/internal/store/database.go` and `go/internal/store/database_schema.go`, add schema revision `workCompleteRevision = descendantInterruptsRevision + 1` (revision 205) with a forward migration creating table `session_work_complete`:

    CREATE TABLE session_work_complete (
        session_id TEXT PRIMARY KEY REFERENCES sessions(session_id) ON DELETE CASCADE,
        state TEXT NOT NULL CHECK(state IN ('armed', 'open', 'dismissed')),
        episode_id TEXT NOT NULL,
        completed_ordinal INTEGER NOT NULL,
        completed_at_ms INTEGER NOT NULL,
        idle_since_ms INTEGER NOT NULL,
        armed_at_ms INTEGER NOT NULL,
        updated_at_ms INTEGER NOT NULL
    ) STRICT;

Add `go/internal/store/database_work_complete.go` with helpers:

- `LoadWorkCompleteStates() (map[string]WorkCompleteRow, error)` and `LoadOpenWorkCompleteNotices() (map[string]core.WorkCompleteNotice, error)` (read inside `captureRuntime` cached by `storeRev`, mirroring `readOpenDecisionCards`).
- `ApplyWorkCompleteTransitions(updates []WorkCompleteMutation) (bool, error)` writing changes in one SQLite transaction and bumping the store revision only when rows actually change.
- `DismissWorkComplete(sessionID, episodeID string, nowMs int64) (bool, error)` performing an atomic compare-and-update (`WHERE session_id = ? AND episode_id = ? AND state = 'open'` → `state = 'dismissed'`).

In `go/internal/daemon/daemon_work_complete.go`, implement a supervised revision-subscribed follower loop `runWorkCompleteTracker` (started alongside `runAlerts` in `go/internal/daemon/daemon_process_run.go`, waiting for startup recovery and holding `core.UpgradeActivityUnlessDraining` during each DB reconciliation step). On each runtime revision:

- Evaluate only top-level sessions (`!Subagents.ContainsKey(id)`). Ignore managed subagents and archived/stopped/destroyed sessions (deleting any stale row for stopped/archived/destroyed sessions).
- Use the three-valued subtree state (`Unknown`, `Busy`, `Idle`) plus `SubtreeAgentBusy` (true when own `AgentBusy`, any busy descendant, or `ReviewWorking` is active; false for bare user-shell-only blocks or lifecycle transitions like `Starting`/`Resuming`/`Moving`/`Checkpointing`):
  - **Unknown** (disconnected, transitioning, checkpointing, unsynced inventory): make **no** state transition and emit **no** `false-idle` log.
  - **Busy with real agent work (`SubtreeAgentBusy == true`)**:
    - If current stored row is `open` or `dismissed`: transition to `armed` (auto-removing `open` from Decisions!), and determine whether resumption was caused by user input (session's `PersonInputThrough` or latest user prompt ordinal advanced beyond the episode's `completed_ordinal`, or a newly accepted user command) or waking mailbox delivery (new waking mailbox event / continuation provenance). If resumption was **not** caused by user input, waking mailbox delivery, or a user shell, write a `kind: "false-idle"` `JevDecision` record to the daemon's `DecisionLog` (`core.ControllerLogDir()`) and emit a structured `slog.Info` line recording `session_id`, `episode_id`, `idle_duration_ms`, `blockers`, `working_descendants`, `review_working`, `harness`, `assessment_action`, `assessment_status`, and `cause` (`"unnoticed_activity"` or `"unknown"`).
    - If current stored row is `absent`: transition to `armed` (recording `completed_ordinal` and `armed_at_ms`).
  - **Idle (`SubtreeState == DashboardIdleIdle`)**:
    - If the session is muted (`NotificationsIgnored`), or has `NeedsInput` (open Decision Card, live elicitation, GLiDE `?`), or `Failed` / `Unreachable`, or the latest turn ended via cancellation/interruption (`TurnOutcomeKindInterrupted` / `TurnOutcomeKindRejected` or `Assessment.Reason == "explicit_handoff_or_cancellation"` with no newer normal completion): clear any `armed`/`open` row to `absent` so clearing a question or cancelling a turn never fabricates a "work complete" card.
    - Otherwise, if stored row is `armed` (or if stored row is `open`/`dismissed` and a coalesced completion advanced `LastTurnOutcome.CompletedOrdinal` past the stored `completed_ordinal` for a non-cancelled completion): create a new `episode_id` (derived deterministically from `completed_ordinal`, `completed_at_ms`, and `nowMs` so child-only or review-only cycles at the same ordinal get a distinct ID) and transition to `open`.
    - If stored row is `absent` (never-busy session or pre-upgrade already-idle session): stay `absent` (baseline, never fires!).
- In `go/internal/daemon/daemon_feed.go` (`captureRuntime`), read committed `open` notices (cached by `storeRev`) and stamp `verdict.WorkComplete` onto `SessionVerdict` only when the session is currently live, top-level, unmuted, `verdict.SubtreeIdle == true`, and attention is neither `NeedsInput` nor `Failed`/`Unreachable` (so temporary blockers like an open user shell or reconnect hide it immediately without deleting the episode, and live `Idle → Busy` hides it before the async DB follower even commits!).

In `go/internal/daemon/daemon_actions.go` (`dismissNotification`):

- Handle `core.NotificationDismissalWorkComplete`: verify the target matches the session's current `WorkComplete.EpisodeID` (returning `notification is no longer current` on mismatch) and call `store.DismissWorkComplete(sessionID, target.EpisodeID, core.EpochMillis())` (never advancing `ViewedThroughEventOrdinal` or touching `NotificationStack`).
- After `handle.Submit` succeeds for `core.NotificationDismissalQuestion` or `core.NotificationDismissalStack` (and before optional read-receipt persistence), collect each dismissed `NeedsInput` entry (`NotificationDismissalQuestion` target, or every `NotificationKindNeedsInput` entry in the cleared `NotificationStack`) and log one `JevDecision` record per dismissed entry to the daemon's `DecisionLog` (`core.ControllerLogDir()`) plus `slog.Info`:
  - `id`: deterministic per command and ordinal (`question-dismissed-<session>-<commandID>-<completedOrdinal>`) so command retries dedupe cleanly.
  - `kind`: `"question-dismissed"`.
  - `status`: `"dismissed_without_answer"`.
  - `action`: `"dismissed"`.
  - `technical`: structured JSON containing `session_id`, `command_id`, `dismissal_kind` (`"question"` vs `"stack"`), `mixed_stack` (whether `Important` entries were cleared alongside `NeedsInput`), `completed_ordinal`, `completed_at_ms`, `question_message` (stable message ID if found), `source` (`"glide"` vs `"explicit_handoff"` when matching `Assessment.Reason == "explicit_handoff_or_cancellation"` vs `"unknown"`), and — only when `live.Assessment != nil && live.Assessment.CompletedOrdinal == entry.CompletedOrdinal` — `turn_id`, `assessment_revision`, `assessment_action`, `assessment_reason`, and `glide` probabilities.
- Expose a shared lazily-opened daemon `DecisionLog` handle on `RuntimeState` (closed cleanly on daemon shutdown) so both `daemon_actions.go` and `daemon_work_complete.go` (and `daemon_continuation.go`) write cleanly through `core.DecisionLogOpen(core.ControllerLogDir())`.

At the end of Milestone 2, unit and integration tests in `store` and `daemon` verify forward migration from revision 204, restart persistence of `open` and `armed` rows, never-busy suppression, user-shell non-arming and non-false-idle, cancelled-turn suppression, `NeedsInput` suppression, coalesced completion detection, atomic `episode_id` dismissal, `false-idle` `jev-decisions` logging, and `question-dismissed` `jev-decisions` logging (including matching-vs-stale assessment attachment, explicit-handoff tagging, mixed-stack flagging, and retry deduplication).

### Milestone 3: Go TUI Decisions Inbox Parity and `IdleFor`-Driven Status

In `go/internal/tui/dashboard_sessions.go` and `go/internal/tui/render_sessions.go`:

- Remove the duplicate Go-only `decisionSessions` `?` overlay in `presentationAttention` (`dashboard_sessions.go:158-167`), relying on the daemon's `SessionAttentionNeedsInput` instead, and guard `servedPresentationAttention` (`:179-182`) so a locally pending stack dismissal does not temporarily clear `?` when the session also holds an open visible Decision Card.
- Update `render_sessions.go` (`:752`, `:1022`, `:2101`) so idle checks use the daemon verdict (`verdict.Idle` / `verdict.SubtreeIdle`) instead of raw `detail.activity.IsIdle(...)`, keeping detailed clocks/labels ("expecting the agent to continue", "Checking quota", "%d subagents") accurate when non-idle.

In `go/internal/tui/notifications_pane.go`, `go/internal/tui/priority.go`, `go/internal/tui/priority_cards.go`, and `go/internal/tui/actions.go`:

- Extend `priorityCandidate`, `NotificationEntry`, `CardIdentity`, and `SkippedCard` to represent four distinct entry kinds cleanly: Decision Card, Live Elicitation, GLiDE Has-Question (`NotificationCard` with `NeedsInput` badge and no elicitation form), and Work-Complete (`verdict.WorkComplete != nil`, keyed by `episode_id`, with `NotificationDismissalWorkComplete{EpisodeID}` as its dismissal target).
- Guard the legacy no-published-card fallback in `buildPriorityCandidates` (`notifications_pane.go:806-829`) so a session whose served attention is `NeedsInput` solely because of an open Decision Card (and has no `NotificationCard` and no pending elicitation) does not synthesize a duplicate Activity/Decisions notification entry.
- Update `entryIsDecision` / `candidateIsDecision` (`notifications_pane.go:496-505`) to include Decision Cards, live elicitations, GLiDE has-question entries, and work-complete entries, and update `priority.go` (`:309-348,402-510`) so non-card Decisions entries do not assume every non-card entry is an elicitation (supporting per-kind tie-breaking, skip identity, and removal cleanly).
- In `priority_cards.go`:
  - For **GLiDE has-question (`?`)** cards: render the existing message + **Quick Reply** row + Send, and buttons **Go to Session**, **Dismiss** (`CommandIdNotificationClear`, wired to its `NotificationDismissal` target), and **Skip** (on Decisions tab) — explicitly **no Suspend** button.
  - For **Work-Complete** cards: render a clear "Agent has finished its work" header (with idle age, session title, workspace/project, and the latest assistant reply text when available), **Quick Reply** row + Send (submitting a normal prompt via `DashboardActionNotificationReply`), and buttons **Suspend** (triggering existing `CommandIdSuspendSession` preflight/confirmation flow for `entry.sessionID`), **Go to Session**, **Dismiss** (`CommandIdNotificationClear` submitting `NotificationDismissalWorkComplete`), and **Skip** (on Decisions tab).
- Wire a card-level `SurfaceControl` or command binding for Suspend on Work-Complete cards in `actions.go` / `priority_cards.go` so both mouse click and keyboard button selection invoke the existing `CommandIdSuspendSession` preflight flow for that card's session.

At the end of Milestone 3, `go/scripts/go-dev test ./internal/tui` passes, with new focused tests covering TUI Decisions inclusion/counts/ordering/skip for all four item kinds, Dismiss on GLiDE `?` (no Suspend), Suspend/Dismiss/Quick Reply/Skip on Work-Complete, and daemon-owned `?` for open Decision Cards without duplicate Activity rows.

### Milestone 4: Web & Electron Desktop Decisions Inbox Parity and `?` Session Summaries

In `web/src/api/types.ts`:

- Add `subtree_idle?: boolean` and `work_complete?: WorkCompleteNotice | null` (`episode_id`, `completed_ordinal`, `completed_at_ms`, `idle_since_ms`) to `SessionVerdict`, and `{ work_complete: { episode_id: string } }` to `NotificationDismissal`.

In `web/src/stores/useUiStore.ts`, `web/src/stores/useSessionStore.ts`, and `web/src/stores/selectors.ts`:

- Add ephemeral `skippedDecisionKeys: string[]` and `skipDecision(key: string)` / `pruneSkippedDecisions(...)` to `useUiStore`, plus `replyDrafts: Record<string, { draft: string; pending?: boolean; error?: string | null }>` so Quick Reply drafts on GLiDE `?` and Work-Complete cards survive navigation just like `decisionDrafts`.
- Keep `acceptedDismissals` keyed independently for `work_complete` vs `notification_card` dismissals so dismissing a work-complete notice never suppresses a coexisting `!` notification card or vice versa.
- Update `attentionCount` / `useAttentionCount` selectors so Work-Complete items count in the Priority / Decisions badge consistently with TUI (without firing OS alerts in `desktop/src/app/App.tsx` for Work-Complete unless desired — keep desktop OS alerts focused on `needs_input`/Decision Cards/failures, and verify `desktop/src/app/Away.tsx` handles muted rows properly).

In `web/src/features/notifications/notificationsLogic.ts`, `NotificationsView.tsx`, `DecisionCardItem.tsx`, `InlineElicitationCard.tsx`, and `NotificationItem.tsx` (plus a dedicated `WorkCompleteCard.tsx` / `QuestionCard.tsx` or shared component):

- Fix the three status labels that checked `row.attention === 'working'` (`DecisionCardItem.tsx:54`, `NotificationsView.tsx:426`, `InlineElicitationCard.tsx:143`) to read `row.verdict?.working ? t('● working') : t('Idle')`.
- Guard `inboxItems` (`notificationsLogic.ts:154-176`) so a row with `row.attention === 'needs_input'` and NO `row.notification_card` and NO pending elicitation (i.e., `?` coming purely from an open `DecisionCard`) does not create a phantom `InboxItem` in Activity.
- Refactor `DecisionEntry` and `decisionSessionGroups` (`notificationsLogic.ts:250-349`) to support all four kinds (`decision`, `elicitation`, `question`, `work_complete`) with stable per-item keys (`decision:<id>`, `elicitation:<session>:<req>`, `question:<session>:<rev|ordinal>`, `work_complete:<session>:<episode_id>`), an explicit antisymmetric sort comparator (respecting `skippedDecisionKeys` by moving skipped entries to the end, matching TUI), and `decisionCount` including all four kinds.
- Add **Quick Reply** (submitting a normal session prompt via existing `sendPrompt` / `dispatchAction`), **Dismiss** (calling `dismissNotification`, NO Suspend!), **Open Session**, and **Skip** to GLiDE `?` cards in Decisions.
- Add a **Work-Complete** card ("Agent has finished its work", showing idle time and lazy-loaded latest assistant message if desired or clean summary) with **Quick Reply**, **Suspend** (opening the existing `SuspendDialog` / `SessionActionModal` suspend flow for that session), **Dismiss** (`work_complete` dismissal), **Open Session**, and **Skip**.
- Add **Skip** button on `DecisionCardItem` and `InlineElicitationCard` in Decisions so every Decisions card supports Skip consistently.

In `desktop/src/app/model.ts` and `web/src/features/dashboard/SessionCard.tsx`:

- Remove Desktop's `effectiveAttention` downgrade-to-`important` workaround (`desktop/src/app/model.ts:44-46`) because daemon `row.attention` is now `needs_input` (`?`) directly for open visible Decision Cards (and verify `Sidebar.tsx` renders `<AttentionGlyph attention={row.attention} />` as `?` automatically!).
- Verify `SessionCard.tsx` shows `Needs input` / waiting tone for open Decision Cards and elicitations from `row.attention === 'needs_input'` while keeping `Working` activity text when `row.verdict.working` is true.

Rebuild the embedded web bundle (`npm --prefix web run build` into `go/internal/server/data/web/dist`) and run web (`npm --prefix web test`) and desktop (`npm --prefix desktop test`) test suites.

### Milestone 5: Integrated Validation, Code Review, and Push

Run the full relevant Go test suites (`go/scripts/go-dev test`), `golangci-lint run ./...` from `go/`, web build & unit tests, desktop tests, and verify clean git status. Update this ExecPlan's `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective`, commit the changes, call `request_review`, address any review findings, and push to `origin/master`.

## Concrete Steps

All commands run from the checkout root `/home/jonathan/Projects/mjolnir/.mj/clones/7b794a7719e05436e8b560a7dc174057` unless noted:

Milestone 1 verification:

    go/scripts/go-dev test ./internal/core ./internal/wiretypes ./internal/daemon ./internal/server -run 'Idle|Quiet|Verdict|Attention|DecisionCard|Subtree|TurnImminent|Wait' -timeout 20m

Milestone 2 verification:

    go/scripts/go-dev test ./internal/store ./internal/daemon -run 'WorkComplete|FalseIdle|QuestionDismiss|DismissNotification|Schema|Migration' -timeout 20m

Milestone 3 verification:

    go/scripts/go-dev test ./internal/tui -run 'Priority|Decision|Notification|Attention|RenderSessions|Suspend' -timeout 20m

Milestone 4 verification:

    npm --prefix web test
    npm --prefix web run build
    npm --prefix desktop test

Milestone 5 full validation:

    go/scripts/go-dev test ./internal/core ./internal/wiretypes ./internal/store ./internal/daemon ./internal/server ./internal/tui -timeout 30m
    (cd go && golangci-lint run ./...)

## Validation and Acceptance

1. **Dashboard `IdleFor` + `SubtreeIdle`:**
   - A session with `BackgroundCommands > 0`, `InferredIdleSinceMs != nil`, and `BackgroundNeeded == nil` reports `Verdict.Idle == false` and `Verdict.SubtreeIdle == false` (no longer fooled by raw GLiDE inferred idle).
   - A session with a `"monitor:"` background command and `BackgroundNeeded == false` still reports `Verdict.Idle == false` (active monitors are never released by GLiDE background judgment).
   - A parent whose own worker is idle while a Mjolnir child or review is working keeps `Verdict.Idle == true` (API contract preserved) and reports `Verdict.SubtreeIdle == false` and `SessionAttentionWorking`.
   - A session inside the 60s `TurnImminent` window flips to `SubtreeIdle == true` automatically when the 60s deadline expires without requiring another worker event.

2. **Work-Complete Decisions items & `false-idle` logging:**
   - A never-busy session and a freshly resumed session with no new work never produce a Work-Complete item.
   - A running session that executes work and transitions known-busy → known-idle (with settled non-`Wait` assessment, no open question/Decision Card/elicitation/failure, and not cancelled) produces a `Verdict.WorkComplete` notice that survives daemon restart in SQLite.
   - Opening/closing a user shell alone neither arms a Work-Complete item nor logs `false-idle`.
   - Resuming progress removes `Verdict.WorkComplete` immediately; when resumed without user input or waking mail, a `kind: "false-idle"` record is written to `jev-decisions/decisions.*.jsonl`.
   - Dismissing via `/sessions/{id}/notifications/dismiss` with `NotificationDismissalWorkComplete{EpisodeID}` clears the item atomically and prevents resurrection until the next real busy→idle cycle.

3. **Unifying GLiDE `?` and Decisions inbox + FP logging:**
   - A GLiDE `NeedsInput` (`?`) card with no elicitation form appears in Decisions on TUI, Web, and Desktop with Quick Reply, Dismiss, Go to Session, and Skip, and **without** Suspend.
   - Dismissing that GLiDE `?` writes a `kind: "question-dismissed"` record to daemon `jev-decisions/decisions.*.jsonl` with exact `completed_ordinal`, source tag, and matching GLiDE probabilities, while Quick Reply does not emit `question-dismissed`.
   - Opening a visible `propose_decision` Decision Card sets daemon `SessionAttentionNeedsInput` (`?`) and `Verdict.NeedsPerson = true` across TUI, Web, and Desktop session summaries without producing an empty `NotificationCard`, phantom Web Activity item, or duplicate Web Push; removing the last card restores normal attention immediately; a working session with an open Decision Card still displays `● working` rather than `Idle`.

4. **UI parity:**
   - TUI, Web, and Desktop all show Work-Complete cards in Decisions with Quick Reply, Suspend (preflight/dialog), Dismiss, Go to Session, and Skip, and all three show GLiDE `?` cards in Decisions with Quick Reply, Dismiss, Go to Session, and Skip (no Suspend).

## Idempotence and Recovery

The SQLite migration (`workCompleteRevision = 205`) is additive (`CREATE TABLE session_work_complete ...`) and follows the existing forward-only migration ladder in `go/internal/store/database_schema.go`. Existing sessions on upgrade have no row (`absent`) and never flood Decisions. Work-complete dismissal uses exact `episode_id` matching so retries are safe and stale dismissals return a clean precondition refusal. All tests use isolated temporary stores and can be rerun safely.

## Artifacts and Notes

- Reconnaissance reports (read-only):
  - `.mj/agents/ebafdd3a2f22d922c31fe4ff60a21d6a/recon.md` (raw GLiDE dashboard uses and `?` attention)
  - `.mj/agents/963effd26f80c64de554c922c1ebaa16/recon.md` (`jev-decisions` logging, dismissal, push/desktop)
  - `.mj/agents/9805e0546a128993398cc535e578c5a1/decisions-inbox-recon.md` (TUI, Web, Desktop Decisions inbox & Suspend)
- Oracle design reviews:
  - `.mj/agents/361f386a9a5bd806e28ee9376dc54791`
  - `.mj/agents/64578e0f51fe0abc6b6c3d3d5d0b831a`

## Interfaces and Dependencies

In `go/internal/core/activity.go`:

    type DashboardIdleState int

    const (
        DashboardIdleUnknown DashboardIdleState = iota
        DashboardIdleBusy
        DashboardIdleIdle
    )

    type DashboardIdleResult struct {
        State               DashboardIdleState
        AgentBusy           bool
        Blockers            []string
        TurnImminentUntilMs *int64
    }

    func NewDashboardIdleContext(harness HarnessKind) IdleContext

In `go/internal/core/relay_snapshot.go`:

    func BackgroundCommandMonitorCount(commands []BackgroundCommand) int
    func (s *RelayOperationalState) DashboardIdle(harness HarnessKind, nowMs int64) DashboardIdleResult

In `go/internal/core/attention.go`:

    type WorkCompleteNotice struct {
        EpisodeID        string `json:"episode_id"`
        CompletedOrdinal uint64 `json:"completed_ordinal"`
        CompletedAtMs    int64  `json:"completed_at_ms"`
        IdleSinceMs      int64  `json:"idle_since_ms"`
    }

    type NotificationDismissalWorkComplete struct {
        EpisodeID string `json:"episode_id"`
    }

In `go/internal/wiretypes/runtime_feed.go` (added fields on `SessionVerdict`):

    SubtreeIdle  bool                     `json:"subtree_idle"`
    WorkComplete *core.WorkCompleteNotice `json:"work_complete,omitempty"`

In `go/internal/store/database_work_complete.go`:

    type WorkCompleteState string // "armed" | "open" | "dismissed"
    type WorkCompleteRow struct { ... }
    func LoadWorkCompleteStates() (map[string]WorkCompleteRow, error)
    func LoadOpenWorkCompleteNotices() (map[string]core.WorkCompleteNotice, error)
    func ApplyWorkCompleteTransitions(mutations []WorkCompleteMutation) (bool, error)
    func DismissWorkComplete(sessionID, episodeID string, nowMs int64) (bool, error)

In `web/src/api/types.ts`:

    export interface WorkCompleteNotice {
      episode_id: string;
      completed_ordinal: number;
      completed_at_ms: number;
      idle_since_ms: number;
    }

Created 2026-12-15 to plan and track the unified `IdleFor` dashboard status, Decisions work-complete notices, GLiDE `?` inbox unification, `?` dashboard summaries for `propose_decision`/elicitations, and false-positive/false-idle mining logs. Updated 2026-12-15 to record Milestone 5 completion and push to `origin/master` (`0f28edd85c`).
