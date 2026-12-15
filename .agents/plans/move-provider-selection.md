# Use provider selection for Move destinations

Maintain this ExecPlan in accordance with `.agents/PLANS.md` as the work progresses.

## Purpose / Big Picture

When moving a session, choose an account the same way as in Create. Pick a provider to let its quota scheduler choose an account, or expand the provider and choose an account by name. Open Move from a session in the terminal dashboard, browser viewer, or desktop app to see the provider choices and review the resolved destination.

## Progress

- [x] (2026-12-14) Mapped Create and Move in the terminal, browser, and desktop app and verified the existing provider and Move API contracts.
- [x] (2026-12-14) Shared the terminal Create picker with Move and passed focused Go tests covering provider navigation, stale replies, and destination preparation.
- [x] (2026-12-14) Shared the browser Create picker with Move and rebuilt the embedded web bundle. Focused React and Chromium tests and desktop type checking passed.
- [x] (2026-12-14) Blocked terminal advancement while a provider is still being discovered. The keyboard and rendered Next regression and the regenerated Go translation inventory passed their focused checks.
- [x] (2026-12-14) Made the current terminal account visible inside its expanded provider so pressing Up reaches automatic selection when every account uses one provider.
- [x] (2026-12-14) Made named accounts available during discovery in all three interfaces. Terminal Move offers a provider row once its identity is known and preserves the account selection as results arrive.
- [x] (2026-12-14) Received approval at the review check-in to repair terminal destination ownership and publish the three interfaces together.
- [x] (2026-12-14) Stored the terminal destination by account ID or provider, and required a fresh Move choice when that destination becomes unavailable. The focused Move, Resume, Restore and picker tests passed.
- [x] (2026-12-14) Filtered automatic reviewer accounts by harness, displayed prepared transcript loss during terminal Move review, and reconciled unavailable browser accounts and refreshed provider groups. Focused checks passed.
- [x] (2026-12-14) Used the same source-dependent eligibility in every picker and in the scheduler, and retained the chosen provider through terminal review. Focused Go and full browser checks passed.
- [x] (2026-12-14) Received approval to preserve the selected Move account and provider when returning from Add machine.
- [x] (2026-12-14) Carried the Move choice through Settings and required deliberate reselection after an observed account or provider removal. Focused terminal and full browser checks passed.
- [x] (2026-12-14) Preserved a sub-agent's fixed target across terminal refreshes and validated current provider membership before preparing an automatic Move. Browser and desktop also check again before dispatching confirmation.
- [x] (2026-12-14) Kept the resolved browser account during a provider refresh and validated the exact terminal account before submission. Browser and focused Go tests passed, including cancellation and changes during the terminal handoff.
- [x] (2026-12-14) Received approval to check automatic provider selection in the daemon when it accepts the Move.
- [x] (2026-12-14) Submitted the prepared account, provider, queue choice, and interruption consent together. Focused checks verified that the daemon rejects a changed provider before acceptance and that the browser and desktop lock the submitted controls.
- [x] (2026-12-14) Checked the current profile under the Settings configuration lock through acceptance. Focused tests passed for a mid-preflight account disable and a same-provider home change. Prepare refusals now refresh the browser and desktop picker, with regression coverage for provider changes that leave the catalog key unchanged.
- [x] (2026-12-14) Passed integrated validation and clean merge review, compiled after the final upstream merge, and pushed the implementation to `origin/master` at `aea7badd8`.

## Surprises & Discoveries

The desktop app imports the browser Create and Move pages directly through `desktop/src/app/Pages.tsx`. The `mj move` command accepts a destination profile flag and has no profile picker.

The existing provider resolver releases its quota reservation after returning a profile. Its optional target field checks that a target is configured. The Move controller validates the concrete destination when it prepares the operation.

First review found that keyboard activation could send a temporary provider name to the scheduler before discovery finished. Use the same advance condition for rendering Next and handling activation.

Second review found that a collapsed initial provider could be the only visible row, with the current account selected behind it. Expand the current account's provider when opening Move so the focused account and its provider are distinct navigation targets.

The same review found two discovery issues. The terminal could silently switch from a temporary provider selection back to the previously selected account when discovery finished. The browser and desktop waited for provider lookup before rendering named accounts that were already available.

Third review traced two terminal paths to competing destination state. A direct configuration reload can reorder account rows while the picker retains an ID and preparation retains an index. A lost provider can clear the picker focus while leaving a previously selected account in the wizard. Both paths can prepare a different account from the one the user selected.

Review after the terminal redesign found that preparation can report transcript loss for an automatic Move and the terminal must show that result during review. It also found that a provider can contain accounts for multiple harnesses, while a reviewer session must keep its source harness. The browser picker needs to discard stale preparations when an account disappears or its provider membership is refreshed, and provider lookup must read only entries actually returned by the service.

The next review traced apparent choices that preparation would always refuse. A reviewer cannot change harness, and Muse ACP requires one workspace root. A shared source-based restriction now determines which accounts the pickers can offer and the scheduler can draw. The terminal also needs to keep the original provider attached to an automatically chosen account so provider reassignment invalidates that choice.

The follow-up review found that Add machine rebuilt Move from the source session's default account. It also found that a named account's removal was treated as temporary even if a different account was configured using the same ID. The same-ID return path applies to the browser and desktop too.

Review after the Settings fix found that a provider can remain offered even after its selected account disappears in the browser. It also found that provider configuration inside a harness home changes independently of the profile catalog, and that terminal refreshes were applying the general destination list to the fixed source runtime of a sub-agent. The fix keeps the exact account after automatic selection, checks its current membership before preparation, and keeps eligibility for a sub-agent's source runtime in its existing fixed-target path.

The next review found that an unrelated browser catalog update could still draw again, and that terminal confirmation could see a cached provider after preparation. Catalog refresh now validates the selected account by ID. Terminal confirmation performs a cancellable read-only check while the wizard owns the preparation, then submits the checked preparation through the existing lifecycle path.

The next review found two gaps in separate confirmation validation. Browser queue and interruption controls could change during the lookup, and membership could change between the lookup and admission in any interface. One Move request now carries the reviewed choices and expected provider to the daemon's existing acceptance checks.

Review of daemon admission found that a Settings change during preflight could invalidate the controller's loaded profile configuration. The acceptance check must read current configuration under the lock that Settings uses and hold it through durable acceptance. A browser Prepare refusal also needs to refresh provider discovery so the new group becomes available in the same Move wizard.

The provider check reads harness-owned configuration at admission. Mjolnir Settings changes share the acceptance lock. Direct edits to Codex or OpenCode configuration by other processes are independent of that lock.

## Decision Log

- Keep automatic selection scoped to a chosen provider. Create's Auto (Primary) operates across configured primary models. A Move starts from an existing session and defaults to its current profile when available. This keeps the default predictable and lets users opt into automatic selection by choosing a provider. 2026-12-14, Codex.
- Resolve an automatic choice through the existing scheduler before preparing the Move. Prepare and confirmation use the same account ID so users can review the concrete destination and its continuity implications. 2026-12-14, Codex.
- Offer known accounts while discovery runs and show automatic selection after a provider has an identity. The terminal's temporary groups are grouped by harness and can split when individual accounts resolve. Keeping the account selected by ID avoids carrying a temporary group's ambiguous meaning across discovery. 2026-12-14, Codex.
- Use one destination choice throughout the terminal wizard. Resolve a provider choice to an account ID before preparing, and require a deliberate new choice if the selected account or provider disappears. Publish terminal, browser and desktop together once the fix passes review. 2026-12-14, user decision.
- Keep the destination choice when Add machine opens Settings. Check it against current configuration and build a fresh preparation after returning. If the account or provider disappeared, wait for a deliberate new choice even if the old ID becomes available again. 2026-12-14, user decision.
- Keep automatic Move selection and validate its provider in the daemon before accepting the confirmed request. Submit the prepared account, provider, queue choice and interruption consent together and lock the submitted controls while the request is pending. 2026-12-14, user decision.

## Outcomes & Retrospective

The terminal dashboard, browser viewer, and desktop app now offer provider and named account selection. Named accounts are selectable during discovery. Terminal Move keeps its destination through configuration reloads and Add machine. Each interface asks for a new choice after a confirmed removal. Move review shows the prepared transcript-loss warning, and the scheduler keeps reviewer Moves on their source harness. Daemon admission checks the prepared provider against current Settings and harness configuration before accepting the Move. Integrated validation and review passed, and the implementation is on `origin/master`.

## Context and Orientation

The terminal dashboard renders the Create and Move picker steps in `go/internal/tui/wizards_render.go`. Create builds provider rows through `go/internal/tui/wizards.go` and manages expansion and selection in `go/internal/tui/wizards_draft.go`. Move starts as a `ResumeWizard` in `go/internal/tui/wizards_dashboard_begin.go` and prepares the destination in `go/internal/tui/wizards_dashboard_resume.go`.

Browser Create lives in `web/src/features/new-session/NewSessionView.tsx` and browser Move in `web/src/features/move/MoveView.tsx`. The desktop app uses those pages. The browser build writes the tracked bundle under `go/internal/server/data/web/dist` so the Go program can serve it.

The background service implements `/api/v1/profiles/providers` and `/api/v1/profiles/select` in `go/internal/daemon/daemon_dashboard_api.go`. The first maps enabled account IDs to providers. The second can choose an enabled account based on the provider's quota. A Move preparation accepts an account ID and seals the destination for confirmation in `go/internal/controller/controller_move_session_prepare.go`.

## Plan of Work

Share the Create provider grouping, expand and collapse behavior, and automatic provider selection with Move in each UI implementation. Preserve each wizard's default account and Move's destination preparation, including the ability to select profiles explicitly. In the terminal, send provider selection through the existing background action and apply a completion only to the request and wizard that produced it. Keep cross-harness warnings based on the resolved account. In the browser and desktop, invalidate Move preparation when the destination selection changes and use the current provider result only when it belongs to the current selection. Keep existing Create behavior and reuse translated picker text.

In the shared terminal `ResumeWizard`, store the account ID at initialization and derive flat list positions only where Resume renders or handles selection. For Move, make selecting a provider replace the account choice until the existing scheduler returns an available account in that provider. Reconcile configuration and availability refreshes against that identity, discard stale requests or preparations, and keep advancement disabled while the chosen destination is unavailable. Let preparation read the wizard's concrete account directly. Keep the controller's prepared selection as the confirmation authority.

Pass the Move session ID to the existing provider selection request. Reuse the controller's reviewer harness constraint to filter candidates before the quota scheduler chooses an account. Render the terminal transcript-loss warning from the preparation that powers confirmation. In the browser and desktop, refresh the provider map when configured account discovery inputs change. Keep named profiles visible during refresh and require the restored provider map to resolve an automatic choice before preparing again.

Share the reviewer and workspace-root restriction through `go/internal/core/move_profile_eligibility.go`. Browser and desktop read the service's excluded harness IDs from the session detail. Terminal uses the same restriction against its projected checkout and reviewer role. Both render only eligible account rows and provider groups. Terminal preparation and confirmation recheck the account and any provider attached to its selection so the user can choose again when the account moves to a different provider.

Use the existing Add machine return record in `go/internal/tui/wizards_dashboard_targets.go` to carry the profile choice while Settings is open. Observe config, availability, and provider discovery for that choice without advancing the wizard. Seed the rebuilt Move from the retained choice before deciding whether the profile step can be skipped. Cover both unchanged and removed choices, including removal and reappearance under the same ID. Preserve the browser's missing-choice state until explicit reselection as well.

Send an optional expected provider in `core.MoveSessionRequest` for an automatic choice. Check the exact prepared account against the live provider in the admitted controller before accepting the Move. Reuse the Settings configuration lock for that check and the durable acceptance write after preflight. The existing read-only preparation check remains in place. Remove the separate confirmation lookup from all interfaces, lock the browser controls during submission, and use the typed provider refusal to require a fresh choice. Refresh the browser provider list after either check rejects the account. Keep the prepared selection and stored recovery records in their existing format.

## Milestones

The terminal milestone is complete when an automatic or explicit selection advances to a Move review using its concrete account, and stale replies cannot change that choice. The browser milestone is complete when the shared React pages offer the same choices and a Move preparation is available only after the currently selected provider resolves. The publication milestone includes regenerating the embedded browser bundle, passing focused and broader checks, and receiving a clean review.

## Concrete Steps

From the repository root, run `npm --prefix web ci --ignore-scripts --no-audit --no-fund`, `npm --prefix web run typecheck`, `npm --prefix web run l10n`, `npm --prefix web test`, and `npm --prefix web run build`. Run `npm --prefix desktop ci --ignore-scripts --no-audit --no-fund` and `npm --prefix desktop run typecheck` to check the desktop consumer. From `go/`, run `./scripts/go-dev test ./internal/tui ./internal/cli` outside the restricted sandbox, and run the golangci-lint version pinned in `mise.lock` with `run ./...`. Expect successful compilation, passing tests and translation checks, and a regenerated browser bundle.

## Validation and Acceptance

On a configuration with two available accounts under one provider, opening Move shows that provider. Expanding it makes both accounts individually selectable. Choosing the provider automatically resolves an account, and proceeding to review uses that account. Selecting another account while automatic selection is pending prevents the old completion from advancing the dialog or changing the destination. Existing Create coverage validates the shared picker, and Move coverage exercises the asynchronous boundary and preparation. Any live verification uses a separate named instance.

Insert an account that sorts before the selected account through a direct configuration reload. Move must still prepare the selected account. Remove a chosen account or the last offered account in a chosen provider and verify Move waits for a fresh selection. A late reply for the unavailable provider must leave the wizard on the profile step, and a deliberate replacement must prepare with its own account and request ID.

## Idempotence and Recovery

Canceling or retrying a provider lookup leaves the session intact. The lookup only previews an account and can safely be repeated. The generated browser build can be rerun from the locked dependencies. Commit only task files.

## Artifacts and Notes

Focused terminal tests passed with `go/scripts/go-dev test ./internal/tui -run 'Test.*(Move|Wizard|ProfilePicker)' -count=1`. The focused browser and Create/Move React suites passed with two and twenty tests respectively. The browser test uses Chromium against the fixture server and checks the concrete destination through the preparation handed to confirmation.

After merging upstream's harness-scoped model choices and Windows lifecycle changes, the web suite passed 495 tests, and the deterministic Chromium suite passed 35 tests. The desktop renderer and main process built successfully. Focused Go tests cover terminal selection and rendering, pending and changed providers, mixed-harness reviewer and multi-root workspace pools, eligibility propagation into viewer session detail, and preserving the destination through Add machine. Controller tests change a file-backed provider, disable the prepared account, or replace its home after confirmation preflight begins and verify that the Move refuses admission without a durable operation, a changed session, or a source stop. Transport tests verify that both clients receive the provider refusal code. Full Go terminal, CLI, and server suites, Go localization, and pinned lint passed. After merging the upstream startup schema change, the `mj` executable compiled and the focused controller, daemon, and server Move tests passed again.

## Interfaces and Dependencies

Reuse `client.ProviderProfileSelectionRequest` and the browser API functions `getProfileProviders` and `selectProviderProfile`. The selection request accepts an optional `move_session_id` so the service can apply the source session's Move eligibility before the draw. The existing `MoveSelection.ProfileID` carries the resolved account. Go's terminal dashboard and the React renderer keep their respective UI implementations, with Create and Move sharing picker behavior within each.

Completed 2026-12-14.
