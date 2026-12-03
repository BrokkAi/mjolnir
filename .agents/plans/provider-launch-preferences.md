# Share session launch preferences across provider accounts

This ExecPlan follows the living-plan format in .agents/PLANS.md.

## Purpose / Big Picture

When a user starts a session, Mjolnir can remember the delegation policy and whether to enable Oracle next time. Choosing a different account in the same provider group should pick up those choices. To see the behavior, start a session with Oracle off and delegation set to None, then open New Session with a second account in that provider group. A different provider has its own defaults.

## Progress

- [x] (2026-12-03) Trace preferences from the database through the daemon and session wizard.
- [x] (2026-12-03) Save and read provider choices from the launch surfaces.
- [x] (2026-12-03) Verify shared choices, provider isolation, and fallback to existing choices.
- [x] (2026-12-03) Commit and review the provider preference implementation.
- [x] (2026-12-03) Validate the review follow-up.
- [x] (2026-12-03) Review the follow-up and keep unedited defaults implicit in both wizards.
- [ ] Review the final revision and land.

## Surprises & Discoveries

The profile picker already resolves a provider beyond the harness name, including custom Codex endpoints. The terminal does file-backed provider discovery off its event loop. The web wizard already fetches profile providers from the daemon. The isolated Codex proxy fixture declares an environment variable name for its key because Codex requires a key source to parse the provider configuration. The test never calls that endpoint.

## Decision Log

Provider means the existing account picker group, represented by QuotaProvider in mj-core/src/config/harness.rs. Persist provider keys in the existing preference maps under a namespace that profile IDs cannot enter. Retain the stored profile and global delegation defaults for upgrades. A provider choice takes precedence when present. Choosing which existing account wins before a provider choice is made would be arbitrary, so each account initially reads its original value. An inherited choice can initialize an empty provider key. The registration transaction leaves an existing choice in place when admission used an inherited value. The session itself keeps the choice used to launch it. The web and terminal wizards submit only edits for these fields, so an older draft cannot replace the current provider default. Admission resolves one provider key for the preference reads and the registration transaction. The web wizard keeps an Oracle edit attached to the chosen account or auto-selection while provider discovery runs. The web launch path keeps Oracle off for a configured installation with no saved choice until a user enables it. Other launch paths keep their existing fallback.

## Milestones

First change registration in mj-controller/src/controller.rs and persistence in mj-store/src/database/sessions.rs. Keep preference writes in the session registration transaction. State and the daemon runtime feed already carry the same preference maps, so provider keys require no schema or wire format change.

Then make mj-tui/src/wizards/subagents.rs and web/src/features/new-session/NewSessionView.tsx use the discovered provider for launch defaults. Resolve omitted defaults using the admitted profile when a late account selection is required. When the wizard cannot know the provider yet, Oracle offers an explicit inheritance option alongside enabled and disabled. A project-specific fast-start recipe may still supply an explicit delegation policy.

## Validation and Acceptance

Run mbx nextest in the named provider-launch-preferences instance with MJ_CONFIG_DIR, MJ_DATA_DIR, and MJ_SESSION_ID unset. Select the existing create_resolves_omitted_delegation, only_interactive_create_remembers, configuration_id_rename_rewrites, registration_turns_unavailable_explicit_oracle_off, oracle_choice_and_profile_preference, committed_profile_preferences_track, and remembered_oracle_choice_reaches tests, plus the mj-tui golden and Go tests and the provider-picker and Oracle regressions. Two Codex profiles should share the OpenAI default, a third Codex profile on a proxy should keep independent defaults, and renaming a profile should preserve the provider default.

Run npm --prefix web run typecheck and npm --prefix web test -- src/features/new-session/__tests__/new-session.test.tsx. The web wizard should show Anthropic's saved choices after automatic or manual account selection and show OpenAI's Oracle choice when the user switches to OpenAI.

## Outcomes & Retrospective

All 54 selected Rust tests passed, including the terminal goldens and the daemon fixture with two OpenAI accounts and one Codex proxy account. The store regression also verified that an inherited launch commits its own settings while leaving a newer provider choice in place. All nine web wizard tests and TypeScript type checking passed.
