# Show Mjolnir's interface in the user's language

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md`.

**Status (2026-12-11): complete.** Every milestone is done and every Progress box is ticked. What the work did not finish is not in this file: it is a set of issues, indexed in #1992 (#1997 to #2007: stored `last_error`, verbatim notices, remaining system lines, the archive form, a stronger forgotten-text check, end-to-end and macOS, Windows and desktop verification, live language change, further languages, stale docs). Wording and polish found on the way is in #1948; master's red tests are in #1980; the MiniMax Code harness docs are #1949. Nothing here needs to be read to work on those issues except the Decision Log and the conventions in Milestones 4 and 6. The file stays as the record of how the work was done.

## Purpose / Big Picture

Mjolnir showed English only: every menu, footer hint, dialog, settings label, help text and error was an English string written directly in the code. With this work a person chooses a language in Settings → Interface → Language (the `language` key at the root of `config.toml`: `auto`, `en`, `fr`, `es`, `pt-BR`), and the terminal dashboard, the conversation view, the settings pages, the web viewer, the desktop app and the documentation site show that language. French, Spanish and Brazilian Portuguese come first because the project owner reads and validates them; further languages are then one catalog file each.

To see it today: set `language = "fr"` in `config.toml`, start `mj` (or open the web viewer or the desktop app), and the dashboard, its command palette, dialogs, wizards, settings and the conversation view are French; the docs site serves `/fr/…`, `/es/…` and `/pt-br/…`. `auto` (the default) follows the language of the computer or the browser when Mjolnir is translated into it.

## Handoff state (read this first)

On 2026-12-10 the owner stopped the first agent and handed this plan to another agent. Everything below is pushed to `master` of https://github.com/BrokkAi/mjolnir; nothing lives only on the first agent's machine. The next agent starts from a fresh clone and this file.

Done and on `master`: the mechanism (Milestone 1), the terminal (Milestones 2 and 3, 2,274 messages), the web viewer and desktop app (Milestone 5, 1,378 messages), the docs site (Milestone 8, all 35 pages in each language, all current). Each in all three languages, with CI checks that fail on a missing translation.

The work was done in this order (all of it is now done; the list stays as the record):

1. (Done 2026-12-10, second agent.) The forgotten-text checks.
2. (Done 2026-12-10, second agent.) GitHub issue #1948, the cleanup found along the way: every item is done or answered in the issue; what the work found is listed there under "Found while doing the above". The owner considers new polish found while working to be scope creep: add it to #1948 (or a new issue) rather than widening the current step.
3. (Done 2026-12-11, second agent.) Milestone 4, the `mj` command line.
4. (Done 2026-12-11, second agent.) Milestone 6, the daemon's own messages, including the stored formats.
5. (Done 2026-12-11, second agent.) Milestone 7, automatic detection.

What is left is tracked as issues, indexed in #1992 (and #1948 for polish): see the status line at the top. A new language is its catalogs on each surface plus a docs locale (#2006).

No questions are open for the owner. Documenting the MiniMax Code harness is out of scope here and tracked in issue #1949.

## Progress

- [x] (2026-12-10) Surveyed where user-visible text lives and how it is composed (see Context and Orientation).
- [x] (2026-12-10) Chose the mechanism (see Decision Log).
- [x] (2026-12-10) Milestone 1: catalog package (`go/internal/l10n`), checker (`go/scripts/l10ncheck`, run in `.github/workflows/go.yml`), `language` setting on Settings → Interface, activation in the dashboard, and the command registry and palette in French, Spanish and Brazilian Portuguese. Verified in a real `mj` in an isolated instance with `language = "fr"`.
- [x] (2026-12-10) Before Milestone 2 fanned out: message contexts (`l10n.Tc`), per-language translators for daemon-drawn text (`l10n.Localizer`), the catalog merge driver (`go/scripts/l10ncheck/merge.py`), everyday words in the glossary, and the daemon pinned to English.
- [x] (2026-12-10) Milestone 2: the dashboard, the conversation view and the settings pages (2,274 terminal messages in all three languages). The daemon draws a browser's settings page through a per-request `l10n.Localizer` (`client.SettingsText`; test `TestSettingsPagesAreDrawnInTheLanguageOfEachRequest` in `go/internal/server`). About thirty places that decided things by matching their own English text now read the underlying value, and fixed English label widths are measured.
- [x] (2026-12-10) Milestone 3: display labels in `go/internal/core` and `go/internal/wiretypes` (a separate `Display…` form where the original is stored, sent or logged), translated sizes, ages and dates (`core.FormatDisplayTime`). Leftovers are listed in "Remaining work".
- [x] (2026-12-10) Milestone 5: the web viewer and the desktop app (1,378 web messages): `web/src/l10n` and its checker, the configured language carried in the viewer snapshot, every `web/src` feature, and the desktop window, terminal frame and native menus. Still English there: what the daemon sends (Milestone 6) and labels from `core` shown on the web settings pages (Remaining work).
- [x] (2026-12-10) Milestone 8: the docs site in all three languages: Starlight locales `fr`, `es`, `pt-br`, translated sidebar and components, the stale-translation banner and `docs/scripts/translations.mjs`, the translator's note `.agents/docs/docs-translation.md`, all 35 pages per language translated, refreshed after English fixes, and aligned with the glossary. `node docs/scripts/translations.mjs` lists every page current.
- [x] (2026-12-10) Glossary settled: about 120 terms, the number rule and the hint rule in `.agents/docs/translation-glossary.md`.
- [x] (2026-12-10) French catalogs (terminal and web) aligned with the glossary and with each other (2f83a89e7). Spanish and Portuguese not yet (Remaining work).
- [x] (2026-12-10) Catch forgotten text. The Go check (`go/scripts/l10ncheck/drawing.go`, 456060129) and the web check (`collectUntranslated` in `web/scripts/l10ncheck.mjs`, 5e6d7dacc; its 23 findings were product names, commands, example paths and key names, each opted out with its reason) both pass on master. The pseudo-language `l10n.Pseudo` (`en-XA`, `go/internal/l10n/pseudo.go`) marks, accents and lengthens every message; `TestDashboardInPseudoLanguageGolden` (`go/internal/tui/pseudo_language_test.go`, golden `dashboard-pseudo.txt`) draws the dashboard, palette, a working session, the narrow screen, a resuming session, the welcome dialog and four settings pages in it, and `web/src/__tests__/pseudo-language.test.tsx` draws the five viewer screens in the web's equivalent (`web/src/l10n/__tests__/pseudo.ts`) and fails on any text outside the marks. Neither found forgotten text; what stays plain is data the fixtures supply and glyph or value names (`mic`, `scan`). `AGENTS.md` "Interface text" says how the checks fail and how to opt out.
- [x] (2026-12-10) Cleanup from issue #1948, ticked in the issue with the commits: the docs and catalogs of Spanish and Portuguese aligned with the glossary (four workers, disjoint files), the three contexts (`%s (current)`, `Launch`, the web's `Straightforward subagents`), the open glossary choices decided, the typed reasons that code matched by their English (import scan, discovery blockers, quota provider placeholders), Localizer forms for theme and pull-policy labels, the English singulars, and the two wrong English docs sentences. The flaky web tests: the part that was a defect (first import of a lazy screen counted in a test's wait) is fixed; see Surprises & Discoveries.
- [x] (2026-12-11) Milestone 4: the `mj` command line. Help, usage errors and the runtime messages of every command are messages in the three languages; `cli.FollowConfiguredLanguage` reads the instance's `language` before parsing; `go -C go/scripts/l10ncheck run . -only internal/cli -strict ../..` and the full strict run find nothing unconverted; `TestCommandLineHelpAndUsageErrorsInFrenchGolden` pins a French help golden. Verified with the real binary in an isolated instance (`language = "fr"`). Conventions: "How the command line is converted".
- [x] (2026-12-11) Milestone 6a to 6c: what the daemon answers and broadcasts. `l10n.Message` (with a JSON form), `Accept-Language` on every client request (`?language=` on the browser's live feed), `requestLocalizer`, refusals and API failures worded per request, `RuntimeNotice.Words` worded per connection (viewer snapshot, terminal runtime frames, session notices), the setup checks, about 400 daemon sites converted, and the places that matched the daemon's English now read a typed fact (`IsInterruptSuspendRefusal` matches the flag). Conventions: "How the daemon's answers are worded".
- [x] (2026-12-11) Milestone 6d: text the daemon stores. Relay protocol 118 and `Words` beside the English on `RelayCommandRecordNotice`, `RelayObservationNotice` and `TranscriptBodySystem`; the nullable `session_notices.words` column (revision 194, compatible); the producers (recovery, queued-attachment, move and switch, resume, phone-action, review-host notices and the chat's conversation notices) record `core.RecordNoticeOf(words)`; each reader words a stored line (the terminal in its process's language, the web viewer per request at the conversation endpoint). Tests follow a line down the chain: `TestARecordedNoticeKeepsItsWordsInTheRelayJournal`, `TestARecordedNoticeBecomesASystemLineThatKeepsItsWords`, `TestASystemLineKeepsItsWordsThroughStoredJSON`, `TestASystemLineRecordedWithWordsKeepsThemInTheBrowserEntry`, `TestConversationEndpointWordsRecordedLinesInTheLanguageOfTheRequest`. Rows written before stay English. Left, as issues: `last_error` and the lifecycle failure notice (#1997), verbatim notices (#1998), the remaining system lines (#1999), the archive form (#2000). Nested message arguments are done.
- [x] (2026-12-11) Milestone 7: `auto` follows the environment for `fr`, `es` and `pt-BR` in `mj`, the web viewer and the desktop app. Checked with the real build under `fr_FR`, `es_ES`, `pt_BR`, `de_DE` and `C`, and with `LC_ALL`, `LANGUAGE`, a configured language and `MJ_SESSION_ID`. The real binary under French then found text the forgotten-text check cannot see (a `String` or `Describe` method, a struct field assigned before printing) and one command client that never sent the language; those are fixed; a stronger check is #2001, the real-session pass #2002, the macOS and Windows checks #2003 and the desktop app's #2004. Further languages are one catalog file per surface plus a docs locale (#2006).

## Surprises & Discoveries

- Observation: the command registry is built once in a package `init`, so a translation applied while building the table would freeze the language chosen at process start.
  Evidence: `go/internal/tui/actions.go`, `commands = commandTable()` in `init`. Tables therefore hold the English source (`l10n.Text`) and translate where they are drawn.

- Observation: tests on the owner's machine run under a French locale, and the test binaries must stay English or every golden file fails there.
  Evidence: the host's Git speaks French. The language never comes from the environment unless the real `mj` process asks for it (`l10n.UseEnvironment` in `go/cmd/mj/main.go`).

- Observation: the same English needs different translations in different places ("None" for a policy and for a list; "Launch" as a noun and as a button).
  Evidence: `go/internal/tui/palette.go`. Solved with contexts (`l10n.Tc`, `tc` on the web).

- Observation: translated text is often longer than the row the English fitted, and some English was already being cut off.
  Evidence: the palette's one-row description cut French mid-word; it now wraps up to three rows, which also un-truncated four English descriptions. The session action menu on the web cut "Cambiar de espacio de trabajo" until it grew to its longest label.

- Observation: with about twenty workers on a container capped at 4 CPUs, the Go checker took 10 to 25 minutes per run instead of 45 seconds, and master moved every few minutes, so pushes were rejected repeatedly.
  Evidence: worker reports on 2026-12-10. The checker type-checks the module three times (Linux, macOS, Windows). Plan fan-outs smaller, or run the checker on a snapshot copy of `go/` while continuing to edit.

- Observation: workers told to "push as you go" held hours of work unpushed (one had 136 modified files).
  Evidence: the owner asked for pushes; workers were then told to push after every file or two and never hold more than about 20 minutes unpushed. Put the time bound in every brief.

- Observation: a background agent that starts its own helper agents does not reliably receive their completion notices; the notice can arrive at the coordinator instead, leaving the agent waiting.
  Evidence: the docs setup worker waited on a French translator whose notice reached the coordinator. Tell workers not to start sub-agents.

- Observation: one ambiguous glossary row produced a systematic mistranslation. "attachment / to attach (a directory)" made a refresh pass call every host directory mounted into a session a *pièce jointe* (a message attachment) in French and *archivo adjunto* / *anexo* in Spanish and Portuguese.
  Evidence: fixed for French in 56bc8e20b after the row was split (5e04bba48); Spanish and Portuguese remain (Remaining work). Write glossary rows with the meaning in parentheses.

- Observation: two pushes early on broke CI: an import left unsorted (`gofmt -l` had printed the file and it was missed), and adding `internal/l10n` to `internal/core` without listing it in `go/worker-build-inputs.txt` and `goPackageCrates` in `go/internal/logfmt/logging.go`.
  Evidence: fixed by another contributor in cb6906a6d and e8375ad5a. Any output from `gofmt -l` is a failure; run `go/scripts/go-dev test ./internal/logfmt -count=1` after adding an import to a package the worker links.

- Observation: translators found real errors in the English docs (outdated features, a dead link, a contradiction about EC2 build caches, wrong versions). Twenty-one were fixed after checking each against the code; the rest are in Remaining work.
  Evidence: commits fd1dd4ee4 through 53967002c.

- Observation: a cleanup script that deleted Go cache files not modified for an hour broke every long test run. Go does not touch an entry it keeps using, so the standard library's archives were "old" and vanished mid-run (`could not import log/slog … no such file or directory`, "build failed" in six packages).
  Evidence: 2026-12-11; the janitor now deletes only files over 100 MB (linked test binaries) after ten minutes. With the load of parallel workers, `internal/worker` takes 1,000 seconds: run it with `-timeout 45m`.

- Observation: on 2026-12-11 `Checks` on master was red from other contributors' commits, not from this work: the inbox browser test still expects no `Dismiss` button after the Activity cards brought it back, and the relay wire test lacked a body for the new `pinned_finished_keys` response (fixed upstream since).
  Evidence: issue #1980.

## Decision Log

- Decision: Spanish *refrescar* means refresh (read the data again) and *actualizar* means upgrade and update; credential refreshes are *renovar*.
  Rationale: *actualizar* did both jobs, so "Refresh" and "Upgrade container" could not be told apart; *recargar* was rejected because "recargar la cuota" reads as topping up a prepaid balance. Upgrades are fewer than refreshes in the interface but *actualizar* is the standard Spanish word for them.
  Date/Author: 2026-12-10, Claude.

- Decision: "Skip" is one word in each language everywhere (*Passer*, *Omitir*, *Pular*), never *Ignorar*; the web's "Quiet" session group follows the glossary's "quiet" (*Au repos*, *Sin actividad*, *Inativas*) instead of staying a named exception; "raw checkout" follows "raw target" (*copie de travail sans isolation*, *copia de trabajo sin aislamiento*, *cópia de trabalho sem isolamento*).
  Rationale: the pt-BR web catalog had Skip as *Ignorar*, which is "Ignore" beside "Ignore session"; a second word for the same state is the inconsistency the glossary exists to prevent.
  Date/Author: 2026-12-10, Claude.

- Decision: "%s (current)" takes the contexts `workspace` (terminal) and `target` (web); the terminal's operation kind "Launch" the context `session operation`; the web's usage group label "Straightforward" is now the English "Straightforward subagents", like its siblings, rather than a context.
  Rationale: French gender differs between a workspace (*actuel*) and a target (*actuelle*); a noun-versus-button "Launch" needs two words in French and Spanish; the English fix removes a context where the English itself was the problem.
  Date/Author: 2026-12-10, Claude.

- Decision: code that matched a reason by its English text reads a typed fact instead: `ImportSessionOption.MissingGitRepo`; `core.DiscoveryBlocker` with `SubagentOptions.Pending` and `Failed` beside the unchanged English `Unavailable`; `QuotaProviderOther.Placeholder`. The English sentences stay on the wire and the new fields are `omitempty`, so older readers keep working (decoding allows unknown fields); `UnmarshalQuotaProviderJSON` is the one place that reads the old `(resolving)` / `(provider unavailable)` suffix.
  Rationale: one owner decides each fact and every reader asks it, instead of searching sentences that translation would change.
  Date/Author: 2026-12-10, Claude.

- Decision: web tests that open a lazily imported screen warm the screens in `beforeAll(loadScreens, 60_000)`; the 1 s `findBy` default is not raised.
  Rationale: the first import transforms a screen's module graph inside the test's timed wait, which is a defect of the test; a wait that is simply slower because the machine is saturated is the machine's, and AGENTS.md says to treat flaky tests as defects rather than loosen them.
  Date/Author: 2026-12-10, Claude.

- Decision: the English text in the source is the lookup key (the gettext model), not a symbolic identifier.
  Rationale: English output stays byte-identical with no catalog involved, so the 91 terminal golden files, the 240 command-line golden files captured from the retired Rust build, and several hundred assertions on English text keep passing untouched. The source stays readable, and a string with no translation shows English instead of an identifier.
  Date/Author: 2026-12-10, Claude.

- Decision: translatable text has its own Go type, `l10n.Text`, and every compile-time constant of that type is a catalog entry. Converting a non-constant string to `l10n.Text` is an error reported by the checker.
  Rationale: a string either is in the catalog or cannot be passed to the translation functions. There is no way to call the translator on text the catalog does not know, so "forgot to extract it" cannot be expressed. Untyped string literals convert to `l10n.Text` implicitly, so a table such as the command registry changes its field types and nothing else.
  Date/Author: 2026-12-10, Claude.

- Decision: catalogs are JSON files, one per language, embedded in the binary, with plural forms named by the Unicode CLDR plural categories (`one`, `few`, `many`, `other`, and so on).
  Rationale: Go's `golang.org/x/text/feature/plural` (already a dependency through `golang.org/x/text`) and a browser's `Intl.PluralRules` both select by those names, so the terminal and the web viewer can read the same shape with no plural-expression evaluator. One line per message is easy to review and merges cleanly when several contributors add entries in sorted order. gettext's `.po` format was considered: it has better translator tooling, but needs a parser and a writer here and a second conversion for the browser.
  Date/Author: 2026-12-10, Claude.

- Decision: the language setting is one key, `language`, at the root of `config.toml`, beside `theme`, with the values `auto` (the default), `en` and one per catalog. `auto` means each client uses its own environment.
  Rationale: this follows the existing interface settings, which the daemon owns and every client receives through the runtime feed. A fixed value applies to every client of that daemon; `auto` lets a terminal and a browser each follow their own locale.
  Date/Author: 2026-12-10, Claude.

- Decision: while a language is only partly translated, `auto` never selects it; only an explicit `language = "fr"` does. A language joins automatic detection when its terminal coverage is finished (Milestone 7).
  Rationale: releases are cut nightly. Without this, every French, Spanish or Portuguese-locale user would get an interface that is mostly English with scattered translated words the morning after Milestone 1 ships.
  Date/Author: 2026-12-10, Claude.

- Decision: the environment's language is read only when the `mj` process asks for it at startup, never implicitly.
  Rationale: tests must render English whatever the machine's locale is.
  Date/Author: 2026-12-10, Claude.

- Decision: every shipped catalog must be complete. A missing or stale entry fails the checker.
  Rationale: the alternative is English leaking into a French interface without anyone noticing. Whoever changes English copy updates the catalogs in the same commit.
  Date/Author: 2026-12-10, Claude.

- Decision: text addressed to the AI agent stays English: the prompt assets in `go/internal/core/assets`, MCP tool descriptions, review prompts and mailbox wrappers. Command names, flags, slash-command names, configuration keys and key names (`Enter`, `Esc`) also stay as they are.
  Rationale: those are instructions to a model or identifiers people type, not interface copy. The agent already answers in the language the person writes in.
  Date/Author: 2026-12-10, Claude.

- Decision: a message that needs two translations takes a context (`l10n.Tc(context, message)`, `l10n.Fc`); the catalog files list such messages under `"contexts"`, by context and then message, and the lookup key is the context and message joined by `\x04` as gettext does.
  Rationale: one English word in two grammatical roles ("None" for a policy and for a list) needs two translations; a context keeps the English source unchanged and the files readable for a person checking a translation.
  Date/Author: 2026-12-10, Claude.

- Decision: text the daemon draws for a client takes an `l10n.Localizer` for that client's language (`l10n.For(language)`); the package functions use the process's own language, and the daemon pins its own to English at startup (`RunDaemonProcess`).
  Rationale: the daemon serves terminals and browsers in different languages at once, and a process-wide language changed per request would let one request's language leak into another's text. The web settings pages are the first such text: the browser sends its language with each settings request.
  Date/Author: 2026-12-10, Claude.

- Decision: catalogs merge entry by entry through a Git merge driver (`go/scripts/l10ncheck/merge.py`, named in `.gitattributes`, defined per clone with `git config`). Two different translations of one message keep ours and mark the file conflicted.
  Rationale: several workers add messages at once, and sorted neighbours conflict as text though not as catalogs. Without the driver configured Git merges as text, which still works, only with more conflicts.
  Date/Author: 2026-12-10, Claude.

- Decision: the web viewer and desktop app have their own catalogs in the same format (`web/src/l10n/catalogs`), their own checker (`web/scripts/l10ncheck.mjs`, TypeScript compiler API), and functions `t`, `tf`, `tn`, `tc`. The snapshot carries the configured `language`; the browser resolves `auto` from `navigator.languages` against the languages that are complete, keeps the last resolved language in local storage to draw the first frame in it, and redraws the whole tree when the language changes.
  Rationale: the Go checker cannot read TypeScript and the node one cannot read Go, so each side owns its source list; the shared format, glossary and merge driver keep them consistent. One configuration owner (`language` in `config.toml`) decides for every surface.
  Date/Author: 2026-12-10, Claude.

- Decision: the docs site uses Starlight's own locales (`fr`, `es`, `pt-br`, English at the root so no English URL changes). Each translated page records the hash of the English page it was translated from; a page whose English has changed since shows a banner saying the translation may be out of date, and `docs/scripts/translations.mjs` lists missing and stale pages. A stale page does not fail CI.
  Rationale: the docs are about 105,000 English words and change often. Blocking every English edit on three translations would stall other contributors; a stale page that says so and links the English is not misleading. Interface text is held to completeness instead because each change is small and an untranslated label is visible on every screen.
  Date/Author: 2026-12-10, Claude.

- Decision: the daemon's own sentences are worded per client from the client's `Accept-Language` header, not by changing what the API sends.
  Rationale: the response and feed shapes stay the same, an older client keeps reading English with no compatibility path, and the daemon already has per-client translators for the web settings pages. Only text stored for later needs a new stored form. An earlier draft of this plan proposed sending each message and its values over the wire for the client to word; that would have changed every response shape for no gain.
  Date/Author: 2026-12-10, Claude.

- Decision: translation quality and coverage are checked at a small team's level: the completeness checks already in CI, a lint for forgotten text, and one pseudo-language render per surface. No translation-management service, no per-entry review state; the owner reviews French, Spanish and Portuguese by reading the catalogs and the screens, and corrections go into the catalogs and the glossary.
  Rationale: the owner asked for what suits a small team. Agents write translations in the same commit as the English, so the heavier practice of larger projects (a translation platform, vendor reviewers, string freezes) would add process without adding a reviewer.
  Date/Author: 2026-12-10, Claude.

- Decision: Portuguese ships as Brazilian Portuguese (`pt-BR`).
  Rationale: it has the larger user base, and a `pt-PT` locale falls back to it. The owner confirmed it on 2026-12-10. A European Portuguese catalog can be added later as its own file.
  Date/Author: 2026-12-10, Claude; confirmed by the owner.

- Decision: "bare", the runtime that runs a session directly on the host without a container, keeps its English name in every language, as the glossary's row already says. Catalogs that translate it (Spanish *sin contenedor*, Portuguese *sem contêiner*) change to "bare" in the #1948 cleanup; a docs sentence that needs to explain it may add the meaning once, for example "bare (sans conteneur)".
  Rationale: it is the name of a runtime kind beside podman, docker and apple-container, which are names too, and it is the value a person writes in `config.toml` (`kind = "bare"`); one word across the settings screen, the configuration file and the docs lets a person match them. French already follows this (2f83a89e7).
  Date/Author: 2026-12-10, Claude.

- Decision: the glossary is binding and decides between translators. Interface labels quoted in the docs follow the catalogs; when a catalog disagrees with the glossary, the catalog is corrected, not the docs. Feature names that are ordinary words (guardian, oracle) are translated; published colour-scheme names stay.
  Rationale: about fifteen workers translated in parallel and each picked words the glossary lacked. One authority keeps the dashboard, the web viewer and the docs reading alike.
  Date/Author: 2026-12-10, Claude.

- Decision: cleanup found while doing this work (wording consistency, fixes to English the translators noticed, refactors of code that matched English, flaky tests) goes into GitHub issue #1948 instead of new parallel work.
  Rationale: the owner called the growing set of cleanup passes scope creep and asked for an issue.
  Date/Author: 2026-12-10, Claude, at the owner's request.

- Observation: the French settings golden `go/internal/server/testdata/tests/golden/viewer-settings-exchange.txt` was stale on master after the French alignment commit (`Guardian` is now *Gardien*, *points de sauvegarde* is *points de contrôle*), and its theme was still English (`Midnight · barre latérale gauche`).
  Evidence: `TestSettingsRoutesHideLiteralSecretsAndSaveThroughTheSharedModel` failed after a pull; regenerated, and the theme now reads *Minuit* because the labels take the request's Localizer. When a catalog changes, run the packages whose goldens render French (`internal/server`, `internal/tui`, `internal/chat`), not only `internal/l10n`.

- Observation: on this 8-CPU machine the Go checker takes 6 to 8 minutes even when idle (it type-checks the module for three operating systems), and `go test ./internal/core` as a whole exceeds its 10-minute limit while anything else runs.
  Evidence: `time go -C go/scripts/l10ncheck run . -update ../..` real 5m55s, 7m35s; `go test ./internal/core` panicked "test timed out after 10m0s". Batch conversions so the checker runs once per batch, and run `core` by `-run` filter.

- Observation: workers on isolated git worktrees finished the Spanish and Portuguese docs and catalogs in 4 to 18 minutes each and pushed with `git push origin HEAD:master`; the shared merge driver setting was not honoured in one worktree and its merges ran as text, which was clean because the files were disjoint.
  Evidence: worker reports 2026-12-10.

- Observation: `pkill -f '<pattern>'` run from a tool shell kills the shell itself (the pattern is in its own command line); a command that starts background loops and then pkills them exits 144.
  Evidence: two lost shells while reproducing the flaky web tests; find the pid with `ps -eo pid,args | grep '[w]hile'` instead.

- Decision: `mj` run inside a session (`MJ_SESSION_ID` is set, so an agent is the reader) never follows the environment's or the configuration's language: `go/cmd/mj/main.go` leaves it English. A command whose output is for programs (`mj doctor --json`) calls `speakEnglish()` first.
  Rationale: sessions on the person's machine inherit their `MJ_CONFIG_DIR`, so an agent calling `mj sessions` or `mj wait` would otherwise read French because its user does; the plan already keeps text addressed to the agent in English, and the commands agents use are the same ones a person types. The help and usage errors of a command are parsed before anything can be known about the reader, and stay in the process's language.
  Date/Author: 2026-12-10, Claude.

- Decision: a stored line keeps its message beside the English text, and the reader words it. The wire and the database carry `Words` (an `l10n.Message`: the English format, the plural form, the context, the count, string-or-integer arguments) in `RelayCommandRecordNotice`, `RelayObservationNotice`, `TranscriptBodySystem` and the new nullable `session_notices.words` column; the English text stays in its old field, so an older reader shows what it always showed. Relay protocol 118 gates the command: `RelayClient.Submit`, the one place commands pass, strips `Words` for a worker older than 118 because worker commands are decoded strictly. The materialized transcript body is decoded leniently, so the new field is a compatible addition to the stored JSON; the migration of `session_notices` is classified compatible beside its code.
  Rationale: the daemon serves several readers at once and a row outlives the client that caused it, so the sentence cannot be worded when it is written. Rows written before stay English.
  Date/Author: 2026-12-11, Claude.

- Decision: the canonical (archive) transcript body does not carry `Words`. `CanonicalTranscriptBodySystem` is decoded strictly, and archives move between hosts that may run different builds, so adding a field there would make an older build refuse the archive. A conversation restored from an archive shows its recorded notices in English.
  Rationale: a one-way degradation of old history is better than an archive an older host cannot read; revisit when archives gain a versioned field.
  Date/Author: 2026-12-11, Claude.

- Decision: each reader words a stored system line where its language is known. The terminal builds its entries in the `mj` process and words the line with that process's language (`client.SystemLineText`). The web viewer's conversation is projected once, in English, for every viewer, and the projected entries are shared; the entry keeps the words (`BrowserTranscriptEntry.Words`, never sent) and the conversation endpoint words a copy for the request's language, leaving the shared entry alone.
  Rationale: per-request wording at the single response point keeps one projection and needs no per-language cache.
  Date/Author: 2026-12-11, Claude.

- Decision: the chat's conversation notices are recorded with their words (`noticeMessage`, then `core.RecordNoticeOf`); text a worker wrote is recorded as it stands. Free text passed as an argument (an error's text) stays in the language it arrived in: arguments are not worded again.
  Rationale: the notices were English by decision in Milestone 2 because the transcript stores them for every client; the stored words remove that reason.
  Date/Author: 2026-12-11, Claude.

- Decision: `auto` follows the environment from 2026-12-11 (`detected` in `go/internal/l10n/l10n.go`, `DETECTED` in `web/src/l10n/index.ts`: `fr`, `es`, `pt-BR`). The terminal order is `LC_ALL`, `LC_MESSAGES`, `LANG`, then `LANGUAGE`, with the system's own setting on macOS and Windows when those are unset; a session's `mj` (`MJ_SESSION_ID` set) stays English. Checked with the real build in an isolated instance: `fr_FR`, `es_ES` and `pt_BR` print the three languages, `de_DE` and `C` print English, `LC_ALL` beats `LANG`, and a configured language beats the locale.
  Date/Author: 2026-12-11, Claude.

## Outcomes & Retrospective

Milestone 1 (2026-12-10): the mechanism worked end to end on the command palette; converting a file is mostly mechanical once fields and literals are typed `l10n.Text`, because the compiler then lists every consumer.

Handoff (2026-12-10, end of the first agent's day): the terminal, the web viewer, the desktop app and the docs site are in French, Spanish and Brazilian Portuguese, with completeness checked in CI. About 3,650 interface messages and 105 docs pages were translated by about twenty agents in parallel in one day. English output of the terminal stayed byte-identical except deliberate fixes (wrapped descriptions, corrected English plurals, one cut-off label). What remains is the command line, the daemon's own sentences, automatic detection, the forgotten-text checks, and the cleanup in #1948.

Lessons: write the glossary before fanning out and give every row its meaning; brief workers with a push time bound; size fan-outs to the machine (the checker is CPU-heavy); expect translators to find defects in the English and route them to an issue rather than new work; never let a check that reads English text survive a conversion (about thirty did, and each was a latent bug).

Second agent, 2026-12-11: the forgotten-text checks, the cleanup in #1948, the command line, the daemon's answers and stored lines, and automatic detection are done. The Go catalogs now hold 4,603 messages per language (2,274 terminal messages at the first handoff), the web catalogs 1,377. What worked: converting by owner package with the compiler and the checker listing what was left; a typed fact in place of every check that read English; one wording point per surface (the request for the daemon, the process for the terminal, the response for the web viewer). What did not: the checker reads calls that draw, so text assigned to a field or returned from a `String` method before it is printed slipped through until the real binary was run under a French locale; run the binary in each language after converting a command. Clean-up scripts that delete by age break long test runs (see Surprises).

## Context and Orientation

Mjolnir is one Go module under `go/`. The `mj` program is both the terminal client and, as `mj daemon-run`, the daemon: a long-lived background process that owns the database and serves every client. A person uses it through four surfaces. The dashboard and the conversation view are terminal interfaces in `go/internal/tui` and `go/internal/chat`. The command line is in `go/internal/cli`. The web viewer is a React application in `web/src`, built into `go/internal/server/data/web/dist`, and `desktop/` wraps it in Electron with its own menus.

A survey on 2026-12-10 counted roughly this many distinct user-visible English strings: 1,200 to 1,500 in `go/internal/tui`; 450 to 600 in `go/internal/chat`; about 400 in `go/internal/client` (the settings labels and help in `settings_schema.go`, and formatters in `usage_format.go`); 100 to 200 label methods in `go/internal/core` and `go/internal/wiretypes`; 350 to 450 in `go/internal/setup` (the `mj doctor` checks, which the daemon also runs); 450 to 500 command-line help strings and 700 to 900 command-line runtime messages; 900 to 1,200 sentences the daemon, controller and worker write for a person; and 1,000 to 1,300 in the web viewer plus 150 to 200 in `desktop/`. There is no central place for copy. Most strings are literals inside render code.

Several facts shape the work.

The daemon is shared by all its clients, and when it is placed on another machine over SSH the whole `config.toml` lives there. The dashboard receives configuration from the daemon's runtime feed (`drainRuntimeConfig` in `go/internal/cli/dashboard_drains.go`, which calls `DashboardState.SetRuntimeConfig`). The daemon's own environment is whatever the first client had, so it says nothing about a given client's language.

The daemon sends refusals and notices as finished English sentences, and writes some English into the database for good (transcript system lines, session notices, `last_error`). Those cannot be translated by a client lookup, which is why they are the last milestone and need their own design.

Text is composed in ways that only work in English: about 430 `fmt.Sprintf` calls with English sentences, about 280 concatenations, `core.Counted(n, singular, plural)` (`go/internal/core/text.go`) for counts, and a dozen hand-written relative-time and duration formatters such as `core.RefreshAge` and `relativeTime` in `go/internal/tui/resume.go`.

Layout sometimes assumes an English label's length: about 20 fixed-width `%-12s` style paddings (for example `labelWidth = 12` in `go/internal/tui/review_settings.go`), a few uses of `len(label)` or a rune count as a display width, and hand-spaced column headers in `go/internal/tui/session_usage_report.go`. Display width is measured correctly by `displayWidth` in `go/internal/chat/chat_rendering.go`; everything else should go through it.

A few places parse English text they displayed or received (`review_settings.go` strips a `" model"` suffix; `chat_remote.go` matches `"is no longer pending"`). Those must stop reading display text before the text they read is translated.

Golden tests compare whole rendered screens with checked-in files: 40 in `go/internal/tui/testdata/tests/golden`, 47 in `go/internal/chat/testdata/tests/golden`, and 240 under `go/internal/cli/testdata`. They are English and stay English.

Where the translation machinery lives now:

The Go side is `go/internal/l10n`. `l10n.T`, `F`, `Count`, `Tc` and `Fc` translate into the process's active language; `l10n.For(language)` returns a `Localizer` with the same methods for another person's language (the daemon uses it for a browser's settings page). Catalogs are `go/internal/l10n/catalogs/{source,fr,es,pt-BR}.json`, embedded in the binary. `go/scripts/l10ncheck` (its own Go module) type-checks the main module for Linux, macOS and Windows, collects every `l10n.Text` constant and call, writes `source.json`, and with `-update` adds empty entries to each language and removes stale ones; without `-update` it prints what is out of step and exits 1. `go/internal/l10n/l10n_test.go` checks every catalog: no empty entry, same format directives and edge spaces as the English, the plural forms the language needs. The `mj` process reads the environment once (`go/cmd/mj/main.go`), the dashboard applies the configured choice on every draw (`go/internal/tui/combined.go`), and the daemon pins itself to English (`RunDaemonProcess` in `go/internal/daemon/daemon_process_run.go`).

The web side is `web/src/l10n` (`t`, `tf`, `tn`, `tc`, `tfc`, `activeLocale()`), with catalogs `web/src/l10n/catalogs/{source,fr,es,pt-BR}.json` in the same format and the checker `web/scripts/l10ncheck.mjs` (`npm --prefix web run l10n`, `-- --update`), which also scans `desktop/src` and `desktop/electron`. The viewer snapshot carries the configured `language` (`go/internal/server/server_viewer_types.go`, `server_viewer_wire.go`); the browser resolves `auto` itself and caches the last language in local storage (`mj-language`). Settings requests (`POST /api/v1/settings/page`, `/edit`, `/save`, and `GET /api/v1/settings?language=`) carry the browser's language, and the daemon renders those pages with a `Localizer`. The desktop main process loads the same catalogs through its own loader (`web/src/l10n/catalog.ts` holds the shared lookup). Rules for converting web code: `.agents/docs/web-translation.md`. The committed bundle `go/internal/server/data/web/dist` is rebuilt with `npm --prefix web run build`.

The docs side is Starlight's i18n in `docs/astro.config.mjs` (locales, sidebar `translations`), component strings in `docs/src/content/i18n/{en,fr,es,pt-BR}.json`, translated pages in `docs/src/content/docs/{fr,es,pt-br}/` with a `sourceHash` frontmatter field, and `docs/scripts/translations.mjs` (list missing and stale pages; `stamp`; `hash`). How to translate or refresh a page: `.agents/docs/docs-translation.md`.

Terminology for all three surfaces: `.agents/docs/translation-glossary.md`. Catalogs merge entry by entry with `go/scripts/l10ncheck/merge.py`, named in `.gitattributes`; each clone must define the driver once (Concrete Steps). CI: `.github/workflows/go.yml` runs the Go checker ("translation catalogs match the source"), `checks.yml` runs the web checker (job `web-translations`), and `docs.yml` prints the missing/stale docs report without failing.

Terms used below. A catalog is a file that maps each English message to its translation in one language. A message is one English string the interface shows, possibly a format string with `%s`-style placeholders. A plural category is one of the names the Unicode CLDR standard gives to the grammatical number forms of a language: English and Spanish have `one` and `other`; French treats 0 and 1 as `one`; Russian adds `few` and `many`.

## Plan of Work

Every milestone is done. The sections below describe the work as it was planned and the conventions it left; what was not finished is in the issues listed under the status line at the top.

### Remaining work 1: catch forgotten text

Done on 2026-12-10 (see Progress). The checks are in place: both checkers fail on a plain string literal drawn untranslated, a line opts out with `//l10n:ignore <why>` (web: `// l10n-ignore: <why>` or a block comment of the same words among JSX children), and the pseudo-language screens are drawn by `TestDashboardInPseudoLanguageGolden` and `web/src/__tests__/pseudo-language.test.tsx`. When a new screen is converted, add it to those two tests and read the diff for plain English outside the brackets.

### Remaining work 2: cleanup from issue #1948

Each item is independent; do them one commit each and tick them in the issue.

Wording. (a) Spanish and Portuguese docs still call a host directory attached to a session a message attachment (French was fixed in 56bc8e20b). Spanish: a bare *adjunto(s)* should be *directorio(s) adjunto(s)* in `es/docker.md` (description and lines near 10, 15, 65, 115, 117, 120, 141, 152), `es/containers.md` (285, 350), `es/troubleshooting.md` (36, 256, 293), `es/sessions.md` (81, 389, 390, 460). Portuguese: a bare *anexo(s)* should be *diretório(s) anexado(s)* or *anexo(s) de diretório* in `pt-br/docker.md` (description, 11, 16, 66, 122, 124, 127, 149, 160), `pt-br/containers.md` (282, 338, 341, 342, 346), `pt-br/targets.md` (200, 450, 464, 469), `pt-br/troubleshooting.md` (36, 257, 293), `pt-br/security.md` (description, the heading at 580 — fix links to its anchor — and 587, 592, 596), `pt-br/sessions.md` (84, 408, 409), `pt-br/apple-container.md` (136). Line numbers are from a search; compare each with the English. Message and image attachments (`desktop.mdx`, `terminal-surface.mdx`, `acp-agent.md`) stay. (b) Align the Spanish and Portuguese catalogs (terminal and web) with the glossary, as was done for French in 2f83a89e7. Known Spanish cases: parent *padre* → *principal*; Guardian → *guardián* and Oracle → *oráculo* (including "Guardian de Mjolnir"); web Tank/Share *Depósito* → *Saldo*; quota reset *restablecimiento* → *reinicio*; bell *campana*/*timbre* → *aviso sonoro*; *Ya volví* → *He vuelto*; review check-in *punto de control* → *consulta*; web attached directories *conectados* → *adjuntos*; message attachment *adjunto* → *archivo adjunto*; handback *devuelto el control* → *devuelto su informe*; *sin confirmar*/*sin enviar* → *sin commit*/*sin push*; *agente de programación* → *agente de código*; SSH destination *destino* → *dirección*; dashboard *panel* → *tablero*; elicitation, snapshot, bare, raw checkout, and hint infinitives; and the terminal and web differ on Checkpointing, Closing, Reviewing, Launch, Attached directories and the "hacer push" sentence. Known Portuguese cases: parent *pai* → *principal*; wizard Next *Próximo* → *Avançar*; *modo de plano* → *modo de planejamento*; Guardian and Oracle left in English; *Offline* → *Sem conexão*; terminal and web differ on 13 messages (Skip and "Retry queued prompt" among them). Spanish *actualizar* means both upgrade and refresh; find a distinct word for one. (c) Give "%s (current)", "Straightforward" and "Launch" a context in code (`l10n.Tc` / `tc`) where the terminal and the web mean different things. (d) Glossary decisions still open: a word for the notification card's "Skip" (it sits beside "Ignore session"); whether the web's "Quiet" sidebar group (*Calmes*, *Tranquilas*, *Silenciosas*) stays as a named exception to "quiet"; "raw checkout" (French now *copie de travail sans isolation*).

Terminal text still English or decided by English text. (e) `go/internal/tui/review_settings.go` finds "discovery pending" in English from `core` `ProfileCapabilitiesSnapshot.EffortBlockers`, and `go/internal/server/server_settings.go` with `unavailablePending` in `go/internal/client/settings_discovery.go` read the English of `SubagentOptions.Unavailable` (sent to the web viewer): return typed reasons. (f) `go/internal/tui/resume.go` chooses a button by comparing the scan reason from `go/internal/cli/import_dashboard.go` with "missing Git repo"; hand over a typed reason (this breaks as soon as Milestone 4 translates the CLI, so do it first). (g) Quota provider headings "X (resolving)" and "X (provider unavailable)" are identities matched by suffix (core, `tui/render_quota_pools.go`, `tui/wizards.go`); separate identity from display. (h) `core.QuotedTitles`, the "5H" quota heading, the operation kind in the standby composer (`tui/dashboard_standby.go`), and the `tui/actions.go` description "Add SSH hosts or EC2 launch templates…" (EC2 machines are hosts made with `mj ec2 create`). (i) The web settings pages show English for labels that come from core with the process language: theme names (`UiTheme.Label`), pull-policy descriptions (`ImagePullPolicy.Describe`), `client.DetectionNotice`, `DescribeMachineAnswer`, `MachineLabel`, `UnreachableMachineSentence`, and `CapacityRetry.Status` reaching the web through `client.FormatActivityColumns`; give each a form taking an `l10n.Localizer` and extend `TestSettingsPagesAreDrawnInTheLanguageOfEachRequest`. (j) `tui` `usageHourStart` duplicates `core.FormatDisplayTime`; `formatCompilerTime` (`tui/setup_previews.go`) wraps unit letters one by one. (k) English plurals kept wrong for byte-identity: "1 messages", "(1 items)", "1 bytes", "and 1 more", "Submit with 1 unanswered questions?"; the `l10n.Count` calls exist, so fix the English and regenerate only those goldens. Done already: pending-submission statuses (0ffb33406).

English docs. (l) "Apple Container" with a capital C remains on SSH lines in `targets.md` and `workspaces-bundles.md`. (m) `containers.md` says "The optional CLI setup command remains available"; no such command exists. (n) MiniMax Code is tracked separately in #1949; not part of this plan.

Flaky tests seen (they fail on untouched code too; investigate as defects, do not loosen): the web App shell test and two "Priority navigation" tests time out at 1 s; two `resume.test.tsx` tests time out at 5 s under load, also alone; `desktop/test/connection.test.ts` "a restarted local daemon is found once…" failed once with "Body has already been read".

### Milestone 4: the command line

Translate the `mj` command line: help text (about 87 commands and 340 arguments, declared through `subcommand(name, about)` and `clapCommand.option/flag/positional(id, help, …)` across `go/internal/cli`, laid out by the hand-written `writeHelp` and `reportError` in `go/internal/cli/clapstyle.go` and parsed in `clapparse.go`) and the runtime messages printed with `fmt.Print*`/`printLines`, plus `mj doctor`'s checks (`go/internal/setup/doctor.go`, `RenderHuman`). Do (f) above first. Activation: the `mj` process already reads the environment; before parsing arguments, read the local `config.toml` (`core.ConfigLoad`, as `go/internal/cli/splash.go` does for symbols) and call `l10n.Configure(config.Language)`; a daemon placed over SSH keeps its config remotely, so a client without a local `language` follows `auto`. Command names, flags, values and key names stay English; only the help sentences and messages translate. The 240 golden files under `go/internal/cli/testdata` stay English (tests never set a language); add one French golden of the root help. Error text built from `fmt.Errorf` chains: translate the sentence a person reads at the top of the chain (`core/main_error.go` prints `Error:` and `Caused by:`), not wrapped internals. `--json` output never translates.

#### How the command line is converted (Milestone 4 conventions)

The help text is held as `l10n.Text` and translated where it is drawn: `subcommand(name, about)` and the `option`, `flag` and `positional` declarations take `l10n.Text`, so a string literal there is already a catalog entry, and `writeHelp` and `reportError` (`go/internal/cli/clapstyle.go`) translate when they print, with clap's own words (`Usage:`, `Options:`, `error:`, `tip:`, `[default: %s]`) and the parser's messages (`clapparse.go`) as messages too. `cli.FollowConfiguredLanguage` (called by `go/cmd/mj/main.go` only, so tests stay English) reads `language` from the instance's `config.toml` before the arguments are parsed (`core.ConfigLanguageFrom`) and again once `--instance` is applied. `core.MainErrorReport` words `Error:` and `Caused by:`.

The runtime text is converted file by file. What a person reads is a message: what is printed (`fmt.Print*`, `fmt.Fprint*`, `io.WriteString`, `printLines`), and the top sentence of each error (`l10n.Errorf`, which is `fmt.Errorf` with the format translated so that `%w` still wraps; a message that wraps an error ends with exactly `: %w` in every language, with no space before the colon in French, because `core.ErrorChain` cuts the chain at `": " + cause`, and the catalog test enforces it). A message is a whole sentence in one format string, counted with `l10n.Count`, never joined from fragments. What is not translated: JSON and other output for programs (a command whose output is for programs calls `speakEnglish()` first, so its errors and its text are English too), file contents written for other tools, log lines (`slog`), prompts and descriptions for the agent, command, flag and key names, internal invariants and `panic` messages, and the wrapped cause inside an error chain. A line that must stay English ends with `//l10n:ignore <why>`. The checker finds what was missed: `go -C go/scripts/l10ncheck run . -only internal/cli -strict ../..` lists every plain string the command line passes to a printing or error call (`-strict` becomes the default for the full run when the package is converted). Code that compared the text it printed or an error's text reads a typed fact instead, as the settings code does.

### Milestone 6: text the daemon writes

Refusals, errors and notices reach clients as finished English sentences. The response shapes stay as they are: each client states its language on every request with the standard `Accept-Language` header — the Go client in `go/internal/client/http.go`, and the web viewer's `fetch` calls in `web/src/api/client.ts` set it to the language they resolved. The browser's live feed (`/api/v1/viewer/events`) uses `EventSource`, which cannot set headers, so it carries `?language=` instead; the terminal's feed connection sends the header. A server middleware turns the header or parameter into an `l10n.Localizer` on the request context; an absent or unknown language is English, so an older client reads English as today. Request errors and refusals (`core.RefusalPrecondition`/`RefusalUnusable` at about 146 sites, about 210 `apiError…` sites in `go/internal/server`) take `l10n.Text` formats and arguments and are worded with the request's Localizer when the response is written. A notice the daemon broadcasts (`wiretypes.RuntimeNotice{Text}`, about 49 producers in `go/internal/daemon`) keeps its message and arguments until delivery and is worded per connection. Text the daemon stores and shows later — transcript system lines (`TranscriptBodySystem`, `go/internal/transcript`), recorded notices (`RelayCommandRecordNotice`), queued session notices (table `session_notices`), a session's `last_error` — needs its message and arguments stored instead of the sentence: a stored-format change. Follow `AGENTS.md` and `.agents/docs/schema-migrations.md`: classify the migration as compatible or breaking, keep older readers working (keep writing the English sentence beside the new form if older daemons read the column), and keep startup migrations O(1) on large tables. Rows written before stay in the English they were written in. Also convert `go/internal/setup` (the doctor checks the daemon runs for availability) and the conversation notices `chat` sends through the relay (`conversationNotice`, stored for every client).

#### How the daemon's answers are worded (Milestone 6 conventions)

A client states its language on every request: the Go client sends `Accept-Language` with its active language (`setAcceptLanguage` in `go/internal/client/http.go`), the web viewer sends it on every `fetch` (`rawFetch` in `web/src/api/client.ts`) and `language=` on the live feed's URL (an `EventSource` cannot set headers). The middleware `requestLanguage` (`go/internal/server/server_language.go`, the outermost layer of `routesRoutes`) turns either into a `l10n.Localizer` on the request context (`requestLocalizer(ctx)`; none, or a language no catalog serves, is English, so an older client reads what it always has). A sentence the daemon makes for a client is a `l10n.Message` (`l10n.Msg`, `MsgC`, `CountMsg`: the English format and its arguments) kept until delivery: `core.Refusal` made with `RefusalPreconditionf` / `RefusalUnusablef`, `ApiFailure` with `NewApiFailureMsg` and the `ApiFailure…f` constructors, `apiError` with the `apiError…f` constructors. `ErrorResponse` words the failure with the request's localizer (`ApiFailure.wordedIn`); `Message` and `Error()` stay the English sentence, which logs and older readers use. The checker treats any function with `format l10n.Text, args ...any` parameters like `l10n.F`, so each `…f` call's format is a catalog entry and its argument count is checked.

A notice the daemon broadcasts (`RuntimeState.pushNotice` and its variants; `wiretypes.RuntimeNotice`) keeps its `Words` (not serialized) beside `Text`, and each delivery to a client (the viewer snapshot for the web, the runtime feed for the terminal, `sessions/{id}/notices`) words it with that connection's localizer. Text the daemon stores for later (transcript system lines, `session_notices`, a session's `last_error`, recorded notices) needs its own stored form, designed and migrated separately from this; rows written before stay in English.

### Milestone 7: detection on, more languages

Add `fr`, `es` and `pt-BR` to `detected` in `go/internal/l10n/l10n.go` and to `DETECTED` in `web/src/l10n/index.ts`, once the terminal and web have no known English leftovers (Remaining work 1 and 2). Update the help text of the `language` setting (`client` `SpecificHelp`), `go/internal/core/assets/skills/mj/references/configuration.md` and the configuration docs page to say that `auto` follows the locale. Add native detection where the environment variables are not set (Windows `GetUserDefaultLocaleName`, macOS `AppleLanguages` when started outside a terminal). Further languages are one catalog file each per surface plus a docs locale.

## Concrete Steps

All commands run from the repository root unless a directory is given. The tools are pinned in `mise.toml` (Go, Node, golangci-lint).

Once per clone, define the catalog merge driver that `.gitattributes` names (without it Git merges the catalogs as text, which works but conflicts more):

    git config merge.l10n-catalog.name "translation catalog"
    git config merge.l10n-catalog.driver "python3 go/scripts/l10ncheck/merge.py %O %A %B"

Terminal catalogs: check, or rewrite after changing any message (each run type-checks the module three times; about 45 seconds on an idle machine, much longer under load):

    go -C go/scripts/l10ncheck run . ../..
    go -C go/scripts/l10ncheck run . -update ../..

While converting some packages, check just those on Linux (about 40 seconds instead of 6 to 8 minutes); the run reads and writes only the files of those packages, so several workers on disjoint packages can run it at once. The full run stays what CI does and is the last word:

    go -C go/scripts/l10ncheck run . -only internal/cli,internal/setup ../..
    go -C go/scripts/l10ncheck run . -only internal/cli,internal/setup -update ../..

After `-update`, fill every empty entry in `go/internal/l10n/catalogs/{fr,es,pt-BR}.json` following the glossary. A new counted message gets only an `"other"` slot from `-update`; add `"one"` by hand. Then:

    go/scripts/go-dev test ./internal/l10n ./internal/logfmt -count=1
    TZ=UTC go/scripts/go-dev test ./internal/tui ./internal/chat -count=1

Regenerate a golden only when English output changes on purpose, and read the diff: `TZ=UTC MJ_UPDATE_GOLDEN=1 go/scripts/go-dev test ./internal/tui -run '<test>' -count=1`.

Web catalogs and bundle:

    npm --prefix web ci
    npm --prefix web run l10n -- --update
    npm --prefix web run l10n
    npm --prefix web run typecheck
    npm --prefix web test
    npm --prefix web run build && git add go/internal/server/data/web/dist
    (cd tests/e2e/web && npx playwright test --project deterministic)

Docs:

    npm --prefix docs ci
    node docs/scripts/translations.mjs                 # missing and stale pages per language
    node docs/scripts/translations.mjs stamp fr/<page> # after translating or refreshing a page
    npm --prefix docs run build                        # includes the link and fragment check

Before every push: `gofmt -l` on changed Go files must print nothing; `go/scripts/go-dev vet` the touched packages, and `GOOS=darwin go vet` and `GOOS=windows go vet` from `go/`; `golangci-lint run` on touched packages from `go/`. Commit on `master`, merge `origin/master` (never rebase), push, and on rejection fetch, merge and push again. Push after every file or two; never hold more than about 20 minutes of work unpushed.

To try a language in a real dashboard without touching live data, use an isolated instance with the session variables cleared:

    go/scripts/build.sh
    mkdir -p ~/.config/mjolnir/instances/l10n-try
    printf 'version = 25\nlanguage = "fr"\n' > ~/.config/mjolnir/instances/l10n-try/config.toml
    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID -u MJ_INSTANCE go/bin/mj --instance l10n-try --no-splash
    env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID -u MJ_INSTANCE go/bin/mj --instance l10n-try daemon stop

When briefing parallel workers: give each a disjoint set of files; tell them to read `AGENTS.md` "Interface text", this plan and the glossary; to push after every file or two with the 20-minute bound; to use their own temporary directory (`mktemp -d`); not to start sub-agents; and to report terms the glossary lacks instead of editing it. Keep the fan-out small enough that the checker does not starve: the first agent ran about twenty workers on 4 CPUs and every check took 10 to 25 minutes.

## Validation and Acceptance

Each surface is accepted when its checker exits 0 with no output, its tests pass with every English golden unchanged (except deliberate English fixes), and a person sees it in a real build with `language = "fr"`: the terminal in an isolated instance as above, the web viewer from that instance's `mj ui` address, the desktop app with the same daemon, the docs at `/fr/` of a local `npm --prefix docs run dev`. The forgotten-text checks are accepted when they fail on a deliberately added English literal in a drawing call and pass on master. Milestone 4 is accepted when `mj --help` under `language = "fr"` prints French help with English command and flag names, and the 240 English CLI goldens are unchanged. Milestone 6 is accepted when a refusal shown in the web viewer is French for a French browser and English for an English one at the same time against one daemon, and a stored notice written after the change reads in each client's language. Milestone 7 is accepted when `auto` with `LANG=fr_FR.UTF-8` shows French and with `LANG=de_DE.UTF-8` shows English.

## Idempotence and Recovery

Both checkers' update modes are safe to repeat: they keep existing translations, add empty entries for new messages and remove entries for messages that no longer exist. Converting text changes no English output, so each file can be converted and pushed on its own, and a half-converted package is correct: unconverted text stays English. The docs stamp records which English a translation matches, so a page can be refreshed any time. The stored-format change in Milestone 6 is the one step that is not freely repeatable: write its migration so it applies once, keeps older readers working, and never rewrites rows written before it.

## Artifacts and Notes

The live dashboard's footer and palette in an isolated instance whose `config.toml` holds `language = "fr"` (2026-12-10, Milestone 1; the footer's "then" has since been translated to "puis"):

    ╭ × ✦ Commandes ───────────────────────────────────── 32 commandes ╮
    │  Volet Sessions  ──────────────────────────────────────────────  │
    │› Créer une session — Configurez d'abord au moins un profil et une cible.   n / N / ctrl+b c  │
    │  Tout marquer comme lu                                                 ctrl+b a  │
    │  Rechercher des sessions                                                      /  │
    ...
    / rechercher (filtre a/b/w/i/d) · Tab volet │ ctrl+b then g sessions · a lu · b volets · q détacher · u web · shift+r actualiser · : / ? palette

The French dashboard golden is `go/internal/tui/testdata/tests/golden/command-palette-fr.txt` (`TestCommandPaletteInFrenchGolden`); it now also captures a working session with a sub-agent, an unbound-chord notice, the too-narrow screen and a resuming session.

## Interfaces and Dependencies

In `go/internal/l10n/l10n.go`:

    type Text string                                   // an English message; every constant of this type is a catalog entry
    func T(message Text) string                        // the message in the process's active language
    func (message Text) T() string                     // the same, for a value held in a table
    func F(format Text, args ...any) string            // fmt.Sprintf with the translated format
    func Tc(context string, message Text) string       // a message whose translation depends on a context
    func Fc(context string, format Text, args ...any) string
    func Count[N integer](n N, one, other Text, args ...any) string // the plural form for n, then formatted

    type Localizer struct{ /* one language's catalog */ }
    func For(language Language) Localizer              // another person's language (daemon-drawn text)
    func Current() Localizer                           // the process's active language
    func (l Localizer) T/F/Tc/Fc(...) string; func (l Localizer) Count(n int64, one, other Text, args ...any) string

    type Language string                               // a BCP 47 tag: "en", "fr", "es", "pt-BR"
    func Languages() []Language                        // English, then every catalog
    func (l Language) Name() string                    // the language's own name: "Français"
    func UseEnvironment(getenv func(string) string)    // called once by the mj process
    func Configure(choice string)                      // "auto", or a language tag
    func Active() Language

In `web/src/l10n/index.ts`: `t(message)`, `tf(format, ...args)`, `tn(n, one, other, ...args)`, `tc(context, message)`, `tfc(context, format, ...args)`, `activeLocale()`, `startLanguage()`, `configureLanguage(choice)`, `useLanguage()`, and `DETECTED`.

A catalog file (both sides use the same shape; contexts are listed by context and then message, and the lookup key is the context and message joined by `\x04`):

    {
      "contexts": {"sub-agent policy": {"None": "Aucun"}},
      "language": "fr",
      "messages": {
        "%d command": {"one": "%d commande", "other": "%d commandes"},
        "Go to Session": "Aller à la session"
      },
      "name": "Français"
    }

The Go package depends on `golang.org/x/text/language` (matching a locale to a catalog) and `golang.org/x/text/feature/plural` (choosing a plural category), both from `golang.org/x/text`, which the module already required. The Go checker depends on `golang.org/x/tools/go/packages`. The web checker uses the `typescript` package already in `web/` devDependencies.

Revision note (2026-12-10, end of the first agent's work): rewrote the plan as a handoff. Added "Handoff state", the current Progress, the discoveries of the parallel run, two decisions (the glossary is binding; discovered cleanup goes to #1948), the Outcomes, where the machinery lives, the remaining work with the items of #1948 copied in, concrete steps for every surface, and acceptance for the remaining milestones; removed the descriptions of finished milestones, which remain in this file's history.

Revision note (2026-12-11, end of the second agent's work): all milestones done; Status line added at the top; what was left is now issues #1997 to #2007, indexed in #1992. The Validation and Acceptance section asks for a person to see each surface in a real build: the terminal was checked that way under `fr_FR`, `es_ES`, `pt_BR`, `de_DE` and `C`; the web viewer and the desktop app were accepted by their tests and checkers only, and the real-session pass is #2002.
