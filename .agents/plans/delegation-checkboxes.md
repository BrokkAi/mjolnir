# Choose delegation tools in New and Move

Maintain this living plan according to .agents/PLANS.md.

## Purpose / Big Picture

The person creating or moving a session should be able to check Oracle alone and ask a read-only advisor for help without granting permission to start workers. New and Move must show Workers, Orchestrators and Oracle in the terminal and in the React screens shared by the browser and desktop.

## Progress

- [x] (2026-12-17 04:34Z) Traced dialog state, persisted preferences, admission and worker tool registration.
- [x] (2026-12-17 04:50Z) Carry separate choices from the saved session through admission and tool listing.
- [x] (2026-12-17 04:50Z) Replace dialog controls and check request bodies, keyboard input, translations and builds.
- [x] (2026-12-17 04:58Z) Verify the grant sent to older workers and the choices submitted by unchanged forms.
- [x] (2026-12-17 05:09Z) Check that an unavailable Oracle stays off after setup and Move retries can restore the source grants.
- [x] (2026-12-17 05:15Z) Check the Move destination, hidden Oracle grants and the relay capability for handback with Oracle.

- [x] (2026-12-17 05:39Z) Show saved grants read-only on locked retries, reuse inherited settings and invalidate web previews if the displayed grants change.

- [x] (2026-12-17 05:44Z) Validate the displayed grants for unsupported Move destinations, including carried choices and removed Oracle models.

- [x] (2026-12-17 15:15Z) Replay the accepted selection through Prepare Move, lock incomplete queue retries, and check worker configuration on Move.

- [x] (2026-12-17 15:22Z) Use the prepared queue lock for both TUI controls and submission. Check Start and Discard against opposite drafts.

- [x] (2026-12-17 15:31Z) Prefer eligible Auto (Primary) profiles with delegation support. Display effective Oracle availability even on a locked retry without changing its saved selection.

- [x] (2026-12-17 15:41Z) Send accepted launch notices to the web and desktop viewer and show them after New closes.

- [x] (2026-12-17 16:01Z) Reproduced incorrect locked grants on unsupported profiles in the TUI and shared web and desktop view. Verified the corrected display and unchanged Move request on both supported and unsupported profiles.

- [x] (2026-12-17 16:06Z) Show effective read-only grants on the existing TUI recovery confirmation, including direct retries of a stopped session or a partially admitted queue. Verified the Retry move action preserves the selection.

- [x] (2026-12-17 16:19Z) Verified that a disabled or deleted destination clears the locked display while Retry sends the unchanged selection.

## Surprises & Discoveries

The existing Mjolnir mode implies workers and any configured oracle. Four comparisons of that policy affect Move preparation, remembered choices and UI refresh. A missing flag in one could lose an edit.

## Decision Log

- 2026-12-17, User. Only show locked grants for an enabled destination profile. Keep this a display rule and leave the existing client retry and daemon processing unchanged.

- 2026-12-17, User. Apply the existing availability check to each locked checkbox in both clients. Keep the accepted Move selection intact.

- 2026-12-17, User. Checking Orchestrators checks Workers. Clearing Workers clears Orchestrators. Oracle works independently. Remove Native from the dialogs.
- 2026-12-17, Codex. Keep existing policy modes and encode exceptions to Mjolnir defaults as optional flags. Old sessions retain their behavior and model overrides survive a checkbox edit.

- 2026-12-17, Codex. Clearing every box on a fresh Move must also disable a stored Native choice. Preserve accepted retry selections. Send the web form's full choice because web launches do not automatically inherit remembered preferences.

- 2026-12-17, User. Send the displayed grants on every New request and use the saved destination policy when retrying Move on all surfaces.

- 2026-12-17, Codex. Apply the same unchecked Oracle rule to Move. Restore the failed destination profile, target and resources in the web view. Omit editing where the daemon requires retrying an immutable destination.

- 2026-12-17, User. Show locked settings read-only. A retained Move reuses the saved destination. Grants remain editable while only the source exists. The daemon restores inherited settings from the accepted selection.

- 2026-12-17, User. Clients resend the saved selection using the existing request. The TUI passes MoveSelection directly and the viewer includes it alongside the display summary. An incomplete destination queue fixes the entire selection.

- 2026-12-17, User. When delegation is selected, give capable profiles priority in Auto (Primary). If no eligible profile supports delegation, launch with the harness default and a notice. Keep the requested preferences.

## Outcomes & Retrospective

The dialogs use the same three choices. Oracle-only sessions get the existing messaging tools plus ask_oracle. An owning child retains handback. The launch fields remain compatible. Relay 127 identifies workers that support Oracle alongside handback without worker spawning. Earlier workers must update before this particular in-place Move. The focused web tests (54), TUI suite, worker launch tests and policy checks passed.

## Context and Orientation

A policy is the choice saved on a session and remembered by provider. go/internal/core/subagent.go reads and writes that JSON and lists the tools available to the coding agent. go/internal/core/state.go resolves the oracle model. The daemon accepts requests and the worker exposes tools over Model Context Protocol (MCP), including spawn_worker and ask_oracle.

## Plan of Work

First, give core.SubagentPolicy shared equality and capability queries. Use them in go/internal/profilecatalog/profile_config.go for validation and in go/internal/controller/controller_subagents.go and go/internal/server/server_api_subagents.go for child registration and selection. Check the advertised tools and stored JSON with Go tests.

Next, share the terminal checkbox definitions in go/internal/tui/wizards_subagents.go with go/internal/tui/wizards_render.go. Use one React component in web/src/features/new-session/NewSessionView.tsx and web/src/features/move/MoveView.tsx. Start with remembered choices for New and the session policy for Move. Omit unchanged Move overrides. Check the requests in the existing dialog tests.

## Concrete Steps

Run from the checkout root.

    go/scripts/go-dev test ./internal/core ./internal/profilecatalog ./internal/workermcp ./internal/tui -run 'Subagent|Oracle|Wizard'
    npm --prefix web ci
    npm --prefix web test -- src/features/new-session src/features/move
    npm --prefix web run typecheck
    npm --prefix web run build
    go -C go/scripts/l10ncheck run . -update ../..
    npm --prefix web run l10n -- --update
    (cd go && golangci-lint run ./...)

Fill in new catalog translations and run both checkers without update flags. Expect passing suites and no lint findings.

## Validation and Acceptance

In New with an Oracle configured, clear Workers and Orchestrators and select Oracle. The session must advertise ask_oracle and neither spawn tool. Move should show those choices and changing a box should invalidate any earlier preview. Reopening an existing session should preserve its worker model overrides.

## Idempotence and Recovery

Re-run tests and catalog generation after edits. No live installation or database rewrite is needed. Use only isolated test data.

## Artifacts and Notes

The original failing example had a stored policy of {"mode":"none"} and no ask_oracle tool.

## Interfaces and Dependencies

Keep the existing Go and TypeScript SubagentPolicy contract for unedited choices. Use the existing chat checkbox, React input and localization helpers. No new dependencies.

Updated after implementation to record the dependency decision and focused test results.
