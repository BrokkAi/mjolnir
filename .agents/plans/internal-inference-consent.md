# Explicit consent and attribution for Mjolnir's own inference

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. Maintain this document in accordance with `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

Mjolnir runs some model calls for itself rather than for the session's coding agent: the Guardian permission reviewer, handoff and compaction summaries, and project-memory merges. These are called "internal inference" here. Today Mjolnir automatically ranks every enabled profile and can spend a personal subscription account (for example a Muse profile) on a work session's permission reviews without opt-in or visible attribution. It also hardcodes the newest `muse-spark-*` model, which is much more expensive and scores lower on coding benchmarks than `muse-ember-1.1`.

After this change a profile must explicitly allow each internal purpose (`allow_internal_guardian`, `allow_internal_compaction`, `allow_internal_utility`, all off by default). Only opted-in profiles are candidates, failover never leaves the opted-in set, and if none are opted in the Guardian falls back to the session's own reviewer or the person instead of silently borrowing another account. A profile can name `utility_model`; Muse's automatic model is the newest regular Ember model, never Spark unless explicitly selected. Every successful internal call is recorded with its purpose, profile, model, originating session, tokens and cost. The session receives a one-time notice naming the profile and model the first time a profile is spent for internal work in that session, including when it differs from the session's profile, and the usage report shows internal work separately by profile, purpose and model. Settings and `mj doctor` show the policy and labels clearly.

## Progress

- [x] (2026-12-16) Plan created.
- [x] (2026-12-16) Milestone 1: config fields, validation, settings schema, purpose-gated utility resolver, model selection (Ember default, explicit override), Claude print fallback gating.
- [x] (2026-12-16) Milestone 2: internal usage migration (revision 210), recorder hook, first-use session notice, usage report and clients (web/TUI), web Quota page internal-work summary.
- [ ] Milestone 3: tests, l10n catalogs, validation, doctor/settings summary, commit and push. (Tests and l10n done; final validation, commit and push remain.)

## Surprises & Discoveries

- Observation: the daemon log recorded 92 `utility guardian reviewed` calls on `profile_id="muse" model="muse-spark-1.3"` between 10:48 and 12:00 on 2026-12-16, matching the Muse quota drop from 91% to 31% weekly remaining and 80% to 0% five-hour remaining.
  Evidence: user's live daemon log and `quota_history`, plus `go/internal/mjimport/utility_llm.go` ranking subscription profiles above usage-priced ones and selecting only `muse-spark-*`.
- Observation: current Meta model discovery filters to `muse-spark-` only (`go/internal/anvilclient/meta_client.go:24`), and `museSparkModel` matches only Spark. Pricing in `go/internal/core/usage_pricing.go` has Ember 1.1 at $0.07/$0.35 per M input/output and Spark 1.3 at $1.25/$4.25.
- Observation: Claude print-mode compaction is not a direct utility client, so it needs its own opt-in gate and attribution record (zero tokens when the CLI does not report token counts).
- Observation: the generated settings and dashboard goldens change when new profile fields appear; server and TUI goldens were regenerated with `MJ_UPDATE_GOLDEN=1`.

## Decision Log

- Decision: use three explicit per-profile booleans (`allow_internal_guardian`, `allow_internal_compaction`, `allow_internal_utility`) plus optional `utility_model`, all default false/blank, and bump the config version to 27.
  Rationale: matches the agreed design of per-purpose consent, keeps settings rendering and validation simple, and has no effect on existing users until they opt in.
  Date/Author: 2026-12-16, agent.
- Decision: Guardian, Claude print compaction, handoff compaction and project-memory merges each ask the utility resolver for their own purpose. Only profiles opting in for that purpose are candidates, so failover stays inside the approved set.
  Rationale: root-cause fix for cross-account surprise; no fallback to unapproved accounts.
  Date/Author: 2026-12-16, agent.
- Decision: Muse automatic utility selection uses the newest regular `muse-ember-*` model. Spark models are only used when named in `utility_model`. Contributor models are never chosen automatically.
  Rationale: Ember 1.1 scores higher on public coding/agent benchmarks and is far cheaper; Spark/Contributor requires deliberate choice.
  Date/Author: 2026-12-16, agent.
- Decision: internal usage is recorded in a new additive `internal_inference_usage` table and aggregated into `SessionUsageReport.InternalUsage`; the web Quota page loads the same report for a last-24h summary rather than changing the runtime quota snapshot wire.
  Rationale: keeps existing quota wire consumers compatible while giving one attribution source for both dashboard and quota views.
  Date/Author: 2026-12-16, agent.
- Decision: first-use notice is delivered as a durable localized session notice and a live surface notice from the daemon's internal inference recorder, keyed by `(session, profile, purpose)`.
  Rationale: makes cross-account spend obvious right in the session without changing strict Guardian outcome wire shapes.
  Date/Author: 2026-12-16, agent.

## Outcomes & Retrospective

Implemented explicit per-purpose consent (`allow_internal_guardian`, `allow_internal_compaction`, `allow_internal_utility`, all off by default), optional `utility_model`, purpose-gated utility resolution and Claude print fallback, Ember-first Muse automatic selection with Spark/Contributor only by explicit name, a compatible internal-inference usage ledger (schema revision 210), first-use localized session notices naming the profile/model and cross-account marker, Usage Dashboard internal-work section and provider role rows, web Quota page last-24h internal-work summary, doctor policy summary, settings fields/help, docs, and l10n catalogs. Configuration version advanced to 27. Remaining limitation: TUI quota pane has no per-profile internal summary request (the TUI Usage Dashboard shows internal roles and the web Quota page shows the summary).

## Context and Orientation

- `go/internal/core/config_harness.go` defines `HarnessProfile`, its JSON/TOML tags, validation, and profile config. `go/internal/core/config_loading.go` defines `ConfigVersion`; `go/internal/core/config.go` handles stored config upgrade.
- `go/internal/client/settings_schema.go` and `settings_view.go` drive the daemon-drawn settings pages and TUI setup; profile fields come from `profileDefaults`, labels, help text and `HiddenKey`.
- `go/internal/mjimport/utility_llm.go` resolves and ranks profiles for internal inference (`UtilityLlmRuntime.Resolve`), picks a model per family (`newestFamilyModel`), builds backends (`backendForProfile`), and performs inference (`inferCandidates`). `handoff.go`, `sessionruntime/project_memory_merge.go` and `sessionruntime/session_manager_standalone_guardian.go` are callers; `claude_compaction.go` has a Claude print-mode fallback.
- `go/internal/anvilclient/meta_client.go` lists Meta models (currently Spark-only filter).
- `go/internal/store/database_schema.go` holds migrations; `go/internal/store/database.go` declares revision constants and `schemaVersion`. `go/internal/store/database_usage_report.go` builds `core.SessionUsageReport`, consumed by web `UsageView` and TUI `session_usage_report.go`.
- `go/internal/daemon/daemon_process_run.go` installs the Guardian stats recorder at daemon startup; `go/internal/daemon/daemon_notices.go` delivers durable session notices.
- `l10n`: run `go -C go/scripts/l10ncheck run . -update ../..` for Go strings and fill catalogs; web uses `npm --prefix web run l10n -- --update`.

## Plan of Work

1. Add the profile consent fields and `utility_model`, bump ConfigVersion to 27, implement `InternalUsePurpose` and `HarnessProfile.AllowsInternalUse`, validation, and settings schema labels/help/defaults/hiding for unsupported purposes. Update settings/TUI tests and goldens as needed.
2. Change `UtilityLlmRuntime.Resolve` to take a purpose and session ID, filter by consent, and attach attribution context to candidates. Implement `selectUtilityModel` with explicit `utility_model` override and Ember-first automatic Muse selection; update Meta model discovery to list Muse Ember/Spark/Wonder models. Update all callers and tests.
3. Gate the Claude print-mode compaction fallback on `allow_internal_compaction`.
4. Add a new `internal_inference_usage` SQLite table via a new compatible migration revision; implement store record/load functions, compute estimated cost from `core.Rates`, and aggregate internal usage in `LoadSessionUsageReport` (`SessionUsageReport.InternalUsage`). Add web and TUI usage report sections.
5. Install an internal inference recorder in daemon startup that records each successful call asynchronously. On the first call for a `(session, profile, purpose)`, enqueue a localized session notice naming the profile, model, purpose and whether it differs from the session profile, push a surface notice, and trigger pending notice delivery.
6. Add tests covering consent gating, no unapproved fallback, Ember default and Spark opt-in, usage ledger/report, first-use notice, and model discovery. Update l10n catalogs and docs/doctor summary.
7. Run focused Go tests, vet, gofmt, l10n check, relevant web tests, commit and push.

## Concrete Steps

From repository root:

    go/scripts/go-dev test ./internal/core ./internal/client ./internal/mjimport ./internal/anvilclient ./internal/sessionruntime ./internal/store ./internal/daemon ./internal/server -run '<affected filters>' -count=1

Use isolated instances for any live validation. Update l10n with:

    go -C go/scripts/l10ncheck run . -update ../..

Web:

    npm --prefix web run l10n -- --update
    npm --prefix web test -- --run src/features/usage

## Validation and Acceptance

- A config without the new flags produces zero internal utility candidates; Guardian returns the no-utility-model outcome (worker uses ACP fallback/asks person) and no profile quota is spent.
- Enabling `allow_internal_guardian` on a profile makes only that profile eligible for Guardian; changing another profile to enabled without opting in changes nothing.
- A Muse utility candidate with a catalog containing Ember 1.1 and Spark 1.3 selects Ember 1.1 automatically; setting `utility_model = "muse-spark-1.3"` selects Spark.
- A successful Guardian review on an opted-in profile writes an `internal_inference_usage` row and produces one session notice for the first use in that session; the usage report groups it under internal usage; later calls do not repeat the notice.
- All focused Go tests pass, `gofmt -l` is clean, vet passes, l10n catalog check passes.

## Idempotence and Recovery

Schema migration is additive and safe to rerun. Config additions are optional and default off; older builds ignore unknown fields. No live database edits are performed. Tests create isolated stores.

## Artifacts and Notes

To be recorded during implementation.

## Interfaces and Dependencies

In `go/internal/core` define:

    type InternalUsePurpose string
    const (
        InternalUseGuardian InternalUsePurpose = "guardian"
        InternalUseCompaction InternalUsePurpose = "compaction"
        InternalUseUtility InternalUsePurpose = "utility"
    )
    func (h HarnessProfile) AllowsInternalUse(purpose InternalUsePurpose) bool

In `go/internal/mjimport`:

    func (r *UtilityLlmRuntime) Resolve(ctx context.Context, config *core.Config, purpose core.InternalUsePurpose, sessionID string) ([]UtilityCandidate, error)

In `go/internal/store`:

    func RecordInternalInferenceUsage(record *core.InternalInferenceUsage) (bool, error)
    func LoadSessionUsageReport(...) (core.SessionUsageReport, error)

In `go/internal/core` usage report add `InternalInferenceUsageEstimate` and `SessionUsageReport.InternalUsage`.
