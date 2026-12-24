# Show Mjolnir's interface in the user's language

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Mjolnir showed English only: every menu, footer hint, dialog, settings label, help text and error was an English string written directly in the code. With this work a person chooses a language in Settings → Interface → Language (the `language` key at the root of `config.toml`: `auto`, `en`, `fr`, `es`, `pt-BR`), and the terminal dashboard, the conversation view, the settings pages, the web viewer, the desktop app and the documentation site show that language. French, Spanish and Brazilian Portuguese come first because the project owner reads and validates them; further languages are then one catalog file each.

To see it today: set `language = "fr"` in `config.toml`, start `mj` (or open the web viewer or the desktop app), and the dashboard, its command palette, dialogs, wizards, settings and the conversation view are French; the docs site serves `/fr/…`, `/es/…` and `/pt-br/…`. `auto` (the default) follows the language of the computer or the browser when Mjolnir is translated into it.

## Progress

- [x] (2026-12-10) Surveyed where user-visible text lives and how it is composed (see Context and Orientation).
- [x] (2026-12-10) Chose the mechanism (see Decision Log).
- [x] (2026-12-10) Milestone 1: catalog package (`go/internal/l10n`), checker (`go/scripts/l10ncheck`, run in `.github/workflows/go.yml`), `language` setting on Settings → Interface, activation in the dashboard, and the command registry and palette in French, Spanish and Brazilian Portuguese. Verified in a real `mj` in an isolated instance with `language = "fr"`.
- [x] (2026-12-10) Before Milestone 2 fanned out: message contexts (`l10n.Tc`), per-language translators for daemon-drawn text (`l10n.Localizer`), the catalog merge driver (`go/scripts/l10ncheck/merge.py`), everyday words in the glossary, and the daemon pinned to English.
- [x] (2026-12-10) Milestone 2: the dashboard, the conversation view and the settings pages (2,274 terminal messages in all three languages). The daemon draws a browser's settings page through a per-request `l10n.Localizer` (`client.SettingsText`; test `TestSettingsPagesAreDrawnInTheLanguageOfEachRequest` in `go/internal/server`). About thirty places that decided things by matching their own English text now read the underlying value, and fixed English label widths are measured.
- [x] (2026-12-10) Milestone 3: display labels in `go/internal/core` and `go/internal/wiretypes` (a separate `Display…` form where the original is stored, sent or logged), translated sizes, ages and dates (`core.FormatDisplayTime`).
- [x] (2026-12-10) Milestone 5: the web viewer and the desktop app (1,378 web messages): `web/src/l10n` and its checker, the configured language carried in the viewer snapshot, every `web/src` feature, and the desktop window, terminal frame and native menus.
- [x] (2026-12-10) Milestone 8: the docs site in all three languages: Starlight locales `fr`, `es`, `pt-br`, translated sidebar and components, the stale-translation banner and `docs/scripts/translations.mjs`, the translator's note `.agents/docs/docs-translation.md`, all 35 pages per language translated, refreshed after English fixes, and aligned with the glossary. `node docs/scripts/translations.mjs` lists every page current.
- [x] (2026-12-10) Glossary settled: about 120 terms, the number rule and the hint rule in `.agents/docs/translation-glossary.md`.
- [x] (2026-12-10) French catalogs (terminal and web) aligned with the glossary and with each other (2f83a89e7). Spanish and Portuguese were aligned the same way in the cleanup of issue #1948.
- [x] (2026-12-10) Catch forgotten text. The Go check (`go/scripts/l10ncheck/drawing.go`, 456060129) and the web check (`collectUntranslated` in `web/scripts/l10ncheck.mjs`, 5e6d7dacc; its 23 findings were product names, commands, example paths and key names, each opted out with its reason) both pass on master. The pseudo-language `l10n.Pseudo` (`en-XA`, `go/internal/l10n/pseudo.go`) marks, accents and lengthens every message; `TestDashboardInPseudoLanguageGolden` (`go/internal/tui/pseudo_language_test.go`, golden `dashboard-pseudo.txt`) draws the dashboard, palette, a working session, the narrow screen, a resuming session, the welcome dialog and four settings pages in it, and `web/src/__tests__/pseudo-language.test.tsx` draws the five viewer screens in the web's equivalent (`web/src/l10n/__tests__/pseudo.ts`) and fails on any text outside the marks. Neither found forgotten text; what stays plain is data the fixtures supply and glyph or value names (`mic`, `scan`). `AGENTS.md` "Interface text" says how the checks fail and how to opt out.
- [x] (2026-12-10) Cleanup from issue #1948, ticked in the issue with the commits: the docs and catalogs of Spanish and Portuguese aligned with the glossary (four workers, disjoint files), the three contexts (`%s (current)`, `Launch`, the web's `Straightforward subagents`), the open glossary choices decided, the typed reasons that code matched by their English (import scan, discovery blockers, quota provider placeholders), Localizer forms for theme and pull-policy labels, the English singulars, and the two wrong English docs sentences. The flaky web tests: the part that was a defect (first import of a lazy screen counted in a test's wait) is fixed; see Surprises & Discoveries.
- [x] (2026-12-11) Milestone 4: the `mj` command line. Help, usage errors and the runtime messages of every command are messages in the three languages; `cli.FollowConfiguredLanguage` reads the instance's `language` before parsing; `go -C go/scripts/l10ncheck run . -only internal/cli -strict ../..` and the full strict run find nothing unconverted; `TestCommandLineHelpAndUsageErrorsInFrenchGolden` pins a French help golden. Verified with the real binary in an isolated instance (`language = "fr"`). Conventions: "How the command line is converted".
- [x] (2026-12-11) Milestone 6a to 6c: what the daemon answers and broadcasts. `l10n.Message` (with a JSON form), `Accept-Language` on every client request (`?language=` on the browser's live feed), `requestLocalizer`, refusals and API failures worded per request, `RuntimeNotice.Words` worded per connection (viewer snapshot, terminal runtime frames, session notices), the setup checks, about 400 daemon sites converted, and the places that matched the daemon's English now read a typed fact (`IsInterruptSuspendRefusal` matches the flag). Conventions: "How the daemon's answers are worded".
- [x] (2026-12-11) Milestone 6d: text the daemon stores. Relay protocol 118 and `Words` beside the English on `RelayCommandRecordNotice`, `RelayObservationNotice` and `TranscriptBodySystem`; the nullable `session_notices.words` column (revision 194, compatible); the producers (recovery, queued-attachment, move and switch, resume, phone-action, review-host notices and the chat's conversation notices) record `core.RecordNoticeOf(words)`; each reader words a stored line (the terminal in its process's language, the web viewer per request at the conversation endpoint). Tests follow a line down the chain: `TestARecordedNoticeKeepsItsWordsInTheRelayJournal`, `TestARecordedNoticeBecomesASystemLineThatKeepsItsWords`, `TestASystemLineKeepsItsWordsThroughStoredJSON`, `TestASystemLineRecordedWithWordsKeepsThemInTheBrowserEntry`, `TestConversationEndpointWordsRecordedLinesInTheLanguageOfTheRequest`. Rows written before stay English. A message can hold another message as an argument (a refusal's sentence inside the notice that reports it), worded in the reader's language with it.
- [x] (2026-12-11) Milestone 7: `auto` follows the environment for `fr`, `es` and `pt-BR` in `mj`, the web viewer and the desktop app. Checked with the real build under `fr_FR`, `es_ES`, `pt_BR`, `de_DE` and `C`, and with `LC_ALL`, `LANGUAGE`, a configured language and `MJ_SESSION_ID`. The real binary under French then found text the forgotten-text check cannot see (a `String` or `Describe` method, a struct field assigned before printing) and one command client that never sent the language; those were fixed. Further languages are one catalog file per surface plus a docs locale.
- [x] (2026-12-11) Leftovers from the index issue #1992, all closed. #1948 (detached-head sentences, a context per `Source:` screen, Spanish docs, Missing and Closing wording, glossary rows). #1999 (the adoption, skipped-event and compaction lines; the legacy entry projection; the user-shell line as one message whose arguments are its state, changed with `Message.WithArg`). #2008 (decisions read codes and typed errors: `bare_target_fixed_resources`, `core.InvalidDecisionResponse`, `delivery_unconfirmed` on the daemon's reply, the worker's `elicitation_not_pending` relay detail). #1952 (daemon notices are messages worded per client; the pushes that stay plain carry the text of an error chain). #1998 (the sub-agent notices; text the worker writes, the checkpoint restore and capture notices and the review host's push warnings, stays English by design). #2000 (archive schema 19 carries a system line's words). #2001 (the checker reads `String`, `Label`, `Describe…` and `Display…` returns and literals assigned to drawn fields). #1997 (a session's failure has a kind, `core.SessionFailureKind`, and its sentence is stored in pieces in `session_failure_facts`, revisions 195 and 196; a fact counts only while its text is the session's `last_error`; session rows are worded per client in `WireRowOf`). Also closed: #2003 (Windows detection run on a real host), #2004 (covered by `desktop.yml`), #2005 (the language is read at start, by design), #2006, #2007 (staleness tracking and the banner are the process). #2002 was run for real: a French session on a free OpenCode model, suspended and resumed, read from the terminal and over the web viewer's own sign-in in French, Spanish and Brazilian Portuguese. It found the worker's setting-change lines and the `[session restarted]` marker in English for every reader, and both now carry their words. The page drawn in a browser and in the desktop app was not looked at; `desktop.yml` and the web suites cover that drawing.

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
  Evidence: fixed for French in 56bc8e20b after the row was split (5e04bba48); Spanish and Portuguese were fixed the same way. Write glossary rows with the meaning in parentheses.

- Observation: two pushes early on broke CI: an import left unsorted (`gofmt -l` had printed the file and it was missed), and adding `internal/l10n` to `internal/core` without listing it in `go/worker-build-inputs.txt` and `goPackageCrates` in `go/internal/logfmt/logging.go`.
  Evidence: fixed by another contributor in cb6906a6d and e8375ad5a. Any output from `gofmt -l` is a failure; run `go/scripts/go-dev test ./internal/logfmt -count=1` after adding an import to a package the worker links.

- Observation: translators found real errors in the English docs (outdated features, a dead link, a contradiction about EC2 build caches, wrong versions). Twenty-one were fixed after checking each against the code; the rest were recorded in issue #1948.
  Evidence: commits fd1dd4ee4 through 53967002c.

- Observation: a cleanup script that deleted Go cache files not modified for an hour broke every long test run. Go does not touch an entry it keeps using, so the standard library's archives were "old" and vanished mid-run (`could not import log/slog … no such file or directory`, "build failed" in six packages).
  Evidence: 2026-12-11; the janitor now deletes only files over 100 MB (linked test binaries) after ten minutes. With the load of parallel workers, `internal/worker` takes 1,000 seconds: run it with `-timeout 45m`.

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
  Rationale: it has the larger user base, and a `pt-PT` locale falls back to it. The owner confirmed it on 2026-12-10. There is no European Portuguese catalog.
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

- Decision: the worker's warnings carry their words too (`RuntimeEventWarning`, `RuntimeEventHarnessRestarting`, `RelayObservationWarning`, made with `core.RuntimeWarningOf` and `core.RelayWarningOf`), and the projection nests them in `warning: %s`. No relay protocol gate goes with the field: protocol 118 guards commands, which a worker decodes strictly, while a warning travels from the worker as an observation, which a reader decodes leniently and verifies over the bytes it read. `TestAWarningWithAFieldTheReaderDoesNotKnowVerifiesAndTravelsAsWritten` holds that. The text of an error or of the harness inside a warning is an argument and stays as it was reported. `Words` and the text are one sentence, so code that changes a warning makes a new one with the constructor. When the two together exceed the event budget, `ClampObservation` drops the words and keeps the English text.
  Rationale: these are the lines a person reads when a turn, a plan or a restore goes wrong (#2189). Decoder and routing diagnostics, terminal reaping, protocol detail while closing and `RuntimeEventSessionFault` ("ACP runtime failed: " and an error) stay English by design: they are for a bug report. The same sentences in `CommandInterrupted.Message`, `TurnDiagnostic.Message` and the model recovery question are #2302.
  Date/Author: 2026-12-24, Claude.

- Decision: an interruption the worker writes carries its words the same way (`RuntimeEventCommandInterrupted`, `RelayObservationCommandInterrupted`, made with `core.RuntimeInterruptionOf`), and the projection nests them in `Work interrupted: %s`. An interruption that is only an error's text, or that the daemon settles for a lost target, has none and reads as before. The lost-target one must stay that way: `priorMirrorSettlement` finds it again by the digest of the event it would write.
  Rationale: the first part of #2302. The digest there is over a rebuilt event, so a new field in it would no longer match one already stored.
  Date/Author: 2026-12-24, Claude.

- Decision: why a turn ended is worded for each caller of `mj wait` and of the session query. The words travel beside the diagnostic (`diagnostic_words` in `RuntimeEventPromptFinished` and `RelayCommandOutcomePrompt`), are kept in memory as `MaterializedTurnOutcome.Words` (`json:"-"`: the words of `Result().Message`, whether that is a diagnostic or an interruption) and in the store as `words` beside `raw_outcome`. On read they count only while their English is the stored message. A provider's message has none. An agent's `mj wait` stays English because `mj` in a session does.
  Rationale: the second part of #2302. `TurnDiagnostic` and `MaterializedTurnOutcome` are decoded strictly by older readers, so nothing new may appear inside them. The API's message and diagnostic are worded together because `mj wait` prints the diagnostic only when it differs from the message.
  Date/Author: 2026-12-24, Claude.

- Decision: the question about a saved model or setting the harness no longer offers is worded for each reader of the session. Its words (`core.ElicitationWords`: title, message, description) travel beside the request in `RuntimeEventElicitationRequested` and `RelayObservationElicitationRequested`, and in the `question_words` of the baseline a daemon adopts a worker from, which replays no earlier event. The projection puts them on the request as `ElicitationRequest.Words` (`json:"-"`), and the store keeps them by question ID in `materialized_sessions.pending_elicitation_words`, written in the same statement as the questions. `ElicitationRequest.In` is the one place that words a request, and it words a text only while its words say that text in English. The daemon calls it for each answer: session queries, `mj wait`, the web's session rows, and the terminal's frames and tails. The worker never sets `Words`, because it compares its live questions with the ones in its journal. `input_required` API events keep the English question, because agents read them and they are stored.
  Rationale: the last part of #2302. `ElicitationRequest` is decoded strictly by older readers, so nothing new may appear inside it. The column is a compatible migration: an older daemon that replaces the questions leaves the old words, and those no longer match.
  Date/Author: 2026-12-24, Claude.

- Decision: the question about a paused goal is worded the same way, and `core.ElicitationWords` also carries the labels of its form: `fields`, by field key, with the field's title and its options' labels by option value. The goal question's message is the goal itself, which a person wrote, so it has no words. `ElicitationRequest.In` copies the fields before it words them, because a request is shared by its readers.
  Rationale: the first part of #2357. The words are decoded leniently, so an older reader ignores `fields` and shows the English label.
  Date/Author: 2026-12-24, Claude.

- Decision: a reason copied from a turn or a command is worded for each reader as well. A finished review is answered from the reviewer's own stored turn, so its `Turn` is worded there (`MaterializedTurnOutcome.In`). An interrupted `/clear` keeps its words as `CommandResult.Words` (`json:"-"`), stored as `words` in `materialized_sessions.last_command_result_json`. The reason a message to another session failed stays English: only agents read it.
  Rationale: the second part of #2357. A session's header is decoded strictly by older readers and holds a `CommandResult`, so the words stay out of that type's JSON. The column is decoded leniently.
  Date/Author: 2026-12-24, Claude.

- Decision: the question on a notification card and in Priority is worded for each reader too. Its words travel as `CardForm.Words` and `PriorityFormRef.Words` (`json:"-"`, because a client gets the text already worded) and are stored as `form_words` beside `form_message` in an activity entry, so a question whose card is gone still reads in the reader's language. `l10n.Message.WordedAs` is the one rule for a text kept beside its words: they count only while they say it in English. `RuntimeFrame.In` words both for a terminal; `wireMetadata`, `WireRowOf` and the notification-message route word them for a browser.
  Rationale: the third part of #2357. Activity entries are decoded leniently, so an older daemon ignores `form_words`, and drops them when it writes the entry again.
  Date/Author: 2026-12-24, Claude.

- Decision: a push is worded for the device it goes to, and a terminal alert for the terminal. A device's language is the `Accept-Language` of the request that enrolls or renews it, stored in `push_devices.language`. The page passes its language to `push-sync.js`, which keeps it for the service worker, because the worker renews an endpoint with no page open and cannot know the language. `reconcilePendingPush` reports it again after it changes. A payload is made once for each item and language. An alert keeps the words of its text in `alert_events.words`. An alert and a push show one line of a message (`wiretypes.AlertLine`), so their words count while that line of their English is the stored text. The sentences of ours that stand in for a missing message, and the test push, are worded the same way.
  Rationale: the last part of #2357. Both columns are nullable and form a compatible migration: what an older daemon writes has no language and no words, and reads in English. `Subscription` is decoded strictly by older readers, so the language is not in it.
  Date/Author: 2026-12-24, Claude.

- Decision: why a reviewer failed is worded for the person who reads a finished review. A failure's reason is an `l10n.Message` from the code that finds it to the review driver, and `core.ReviewFailureOf` makes the verdict from it: `reason` stays the English text and `words` sits beside it, in the driver's saved state and in `review_reports.verdict`. `GET /sessions/{id}/reviews` answers with the reason in the caller's language and without the words (`core.ReviewVerdictIn`). The state its turn or session ended in is a message inside that one (`core.TurnOutcomeWords`, `SessionState.EndWords`). An error's text and the reviewer's own words stay as they were reported. The verdict sent to an agent is English and carries no words.
  Rationale: the first part of #2447. A verdict is decoded leniently wherever it is stored or sent, so an older reader ignores `words`. They are in the verdict's JSON and not beside the column because a daemon that takes over a running review writes the column again from the driver's saved state.
  Date/Author: 2026-12-24, Claude.

- Decision: the user's reply to a question is worded for each reader of the conversation. `ElicitationRequest.ReplyText` and `ReplyWords` come from one builder, so the words always say the reply. A reply has words only when some of it is ours: the title or a label of a question Mjolnir asked, Accepted, Skipped, Cancelled, Yes, No or [hidden]. A harness's labels and what the person typed are arguments and stay as they are, and a secret is masked before either is made. The words travel as `words` beside `reply` in `RuntimeEventElicitationResolved` and `RelayObservationElicitationResolved`, and the projection keeps them in `TranscriptBodyUser.Words`. The conversation endpoint words the row for each request (`BrowserTranscriptEntry.WordedIn`), and the terminal in its own language. The reply's text, the trusted answers, the authorization evidence and the API's transcript text stay English, because agents and the guardian read them.
  Rationale: the second part of #2447. The relay observation and the stored body are decoded leniently, so an older reader shows the English text. The canonical body in an archive is decoded strictly, so an archive that holds a reply's words declares schema 20, as one with a system line's words declares schema 19. The session's own worker packs that archive, and an older worker would refuse the field, so only the worker's own event may put words on a user row: the daemon must not add them to a row it writes itself.
  Date/Author: 2026-12-24, Claude.

- Decision: the text of an item in the API's transcript (`GET /sessions/{id}/transcript`) is English whatever `Accept-Language` says, and `mj transcript` words what it prints from the item's `body`. `core.TranscriptBodyWords` is the one place that says whether a row has words. Earlier history (`GET /sessions/{id}/history`, a native agent's history and the terminal's reader) is what a person reads, so `client.HistoryEntries` takes the reader's language. The label of a row (`You · Decision`, `Message from %s`, the roles) is worded there and in the live conversation too, where `BrowserTranscriptEntry.LabelWords` carries it to each request; `role` is an identifier and stays English (#2566).
  Rationale: agents read `text`, and a caller's HTTP library can state a language nobody chose (#2524).
  Date/Author: 2026-12-24, Claude.

- Decision: a review in progress is worded for each client. `RuntimeReviewView.StatusWords` and `VerdictView.Words` sit beside the English and are never sent; `RuntimeReviewView.In` words the status, the reviewers' names, the failure and the questions for the terminal's feed, the viewer's rows and `GET /sessions/{id}/review`. A reviewer's `state` and a verdict's `kind` are fixed words a client matches, so each client names them. A group that fails keeps the words of every failure. A notice that shortens a failure cuts the errors it quotes (`Message.WithQuotes`), never a worded sentence.
  Rationale: a notice is stored and worded later, so it cannot be shortened after it is translated (#2524).
  Date/Author: 2026-12-24, Claude.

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

First agent (2026-12-10): the terminal, the web viewer, the desktop app and the docs site are in French, Spanish and Brazilian Portuguese, with completeness checked in CI. About 3,650 interface messages and 105 docs pages were translated by about twenty agents in parallel in one day. English output of the terminal stayed byte-identical except deliberate fixes (wrapped descriptions, corrected English plurals, one cut-off label).

Lessons: write the glossary before fanning out and give every row its meaning; brief workers with a push time bound; size fan-outs to the machine (the checker is CPU-heavy); expect translators to find defects in the English and route them to an issue rather than new work; never let a check that reads English text survive a conversion (about thirty did, and each was a latent bug).

Second agent, 2026-12-11: the forgotten-text checks, the cleanup in #1948, the command line, the daemon's answers and stored lines, and automatic detection are done. The Go catalogs now hold 4,603 messages per language (2,274 terminal messages at the first handoff), the web catalogs 1,377. What worked: converting by owner package with the compiler and the checker listing what was left; a typed fact in place of every check that read English; one wording point per surface (the request for the daemon, the process for the terminal, the response for the web viewer). What did not: the checker reads calls that draw, so text assigned to a field or returned from a `String` method before it is printed slipped through until the real binary was run under a French locale; run the binary in each language after converting a command. Clean-up scripts that delete by age break long test runs (see Surprises).

## Context and Orientation

Mjolnir is one Go module under `go/`. The `mj` program is both the terminal client and, as `mj daemon-run`, the daemon: a long-lived background process that owns the database and serves every client. A person uses it through four surfaces. The dashboard and the conversation view are terminal interfaces in `go/internal/tui` and `go/internal/chat`. The command line is in `go/internal/cli`. The web viewer is a React application in `web/src`, built into `go/internal/server/data/web/dist`, and `desktop/` wraps it in Electron with its own menus.

A survey on 2026-12-10 counted roughly this many distinct user-visible English strings: 1,200 to 1,500 in `go/internal/tui`; 450 to 600 in `go/internal/chat`; about 400 in `go/internal/client` (the settings labels and help in `settings_schema.go`, and formatters in `usage_format.go`); 100 to 200 label methods in `go/internal/core` and `go/internal/wiretypes`; 350 to 450 in `go/internal/setup` (the `mj doctor` checks, which the daemon also runs); 450 to 500 command-line help strings and 700 to 900 command-line runtime messages; 900 to 1,200 sentences the daemon, controller and worker write for a person; and 1,000 to 1,300 in the web viewer plus 150 to 200 in `desktop/`. There is no central place for copy. Most strings are literals inside render code.

Several facts shape the work.

The daemon is shared by all its clients, and when it is placed on another machine over SSH the whole `config.toml` lives there. The dashboard receives configuration from the daemon's runtime feed (`drainRuntimeConfig` in `go/internal/cli/dashboard_drains.go`, which calls `DashboardState.SetRuntimeConfig`). The daemon's own environment is whatever the first client had, so it says nothing about a given client's language.

The daemon serves several clients, each in its own language, so a refusal or a notice cannot be worded when it is made: it is an `l10n.Message`, worded when it is delivered, and a line the daemon stores keeps its message beside its English text (Milestone 6).

Text is composed in ways that only work in English: about 430 `fmt.Sprintf` calls with English sentences, about 280 concatenations, `core.Counted(n, singular, plural)` (`go/internal/core/text.go`) for counts, and a dozen hand-written relative-time and duration formatters such as `core.RefreshAge` and `relativeTime` in `go/internal/tui/resume.go`.

Layout sometimes assumes an English label's length: about 20 fixed-width `%-12s` style paddings (for example `labelWidth = 12` in `go/internal/tui/review_settings.go`), a few uses of `len(label)` or a rune count as a display width, and hand-spaced column headers in `go/internal/tui/session_usage_report.go`. Display width is measured correctly by `displayWidth` in `go/internal/chat/chat_rendering.go`; everything else should go through it.

Code that decided by reading display text that is now translated reads a typed fact instead (`core.DiscoveryBlocker`, `ImportSessionOption.MissingGitRepo`, `QuotaProviderOther.Placeholder`, `core.InterruptRefusalHint`), so a translation cannot change a decision.

Golden tests compare whole rendered screens with checked-in files: 40 in `go/internal/tui/testdata/tests/golden`, 47 in `go/internal/chat/testdata/tests/golden`, and 240 under `go/internal/cli/testdata`. They are English and stay English.

Where the translation machinery lives now:

The Go side is `go/internal/l10n`. `l10n.T`, `F`, `Count`, `Tc` and `Fc` translate into the process's active language; `l10n.For(language)` returns a `Localizer` with the same methods for another person's language (the daemon uses it for a browser's settings page). Catalogs are `go/internal/l10n/catalogs/{source,fr,es,pt-BR}.json`, embedded in the binary. `go/scripts/l10ncheck` (its own Go module) type-checks the main module for Linux, macOS and Windows, collects every `l10n.Text` constant and call, writes `source.json`, and with `-update` adds empty entries to each language and removes stale ones; without `-update` it prints what is out of step and exits 1. `go/internal/l10n/l10n_test.go` checks every catalog: no empty entry, same format directives and edge spaces as the English, the plural forms the language needs. The `mj` process reads the environment once (`go/cmd/mj/main.go`), the dashboard applies the configured choice on every draw (`go/internal/tui/combined.go`), and the daemon pins itself to English (`RunDaemonProcess` in `go/internal/daemon/daemon_process_run.go`).

The web side is `web/src/l10n` (`t`, `tf`, `tn`, `tc`, `tfc`, `activeLocale()`), with catalogs `web/src/l10n/catalogs/{source,fr,es,pt-BR}.json` in the same format and the checker `web/scripts/l10ncheck.mjs` (`npm --prefix web run l10n`, `-- --update`), which also scans `desktop/src` and `desktop/electron`. The viewer snapshot carries the configured `language` (`go/internal/server/server_viewer_types.go`, `server_viewer_wire.go`); the browser resolves `auto` itself and caches the last language in local storage (`mj-language`). Settings requests (`POST /api/v1/settings/page`, `/edit`, `/save`, and `GET /api/v1/settings?language=`) carry the browser's language, and the daemon renders those pages with a `Localizer`. The desktop main process loads the same catalogs through its own loader (`web/src/l10n/catalog.ts` holds the shared lookup). Rules for converting web code: `.agents/docs/web-translation.md`. The committed bundle `go/internal/server/data/web/dist` is rebuilt with `npm --prefix web run build`.

The docs side is Starlight's i18n in `docs/astro.config.mjs` (locales, sidebar `translations`), component strings in `docs/src/content/i18n/{en,fr,es,pt-BR}.json`, translated pages in `docs/src/content/docs/{fr,es,pt-br}/` with a `sourceHash` frontmatter field, and `docs/scripts/translations.mjs` (list missing and stale pages; `stamp`; `hash`). How to translate or refresh a page: `.agents/docs/docs-translation.md`.

Terminology for all three surfaces: `.agents/docs/translation-glossary.md`. Catalogs merge entry by entry with `go/scripts/l10ncheck/merge.py`, named in `.gitattributes`; each clone must define the driver once (Concrete Steps). CI: `.github/workflows/go.yml` runs the Go checker ("translation catalogs match the source"), `checks.yml` runs the web checker (job `web-translations`), and `docs.yml` prints the missing/stale docs report without failing.

Terms used below. A catalog is a file that maps each English message to its translation in one language. A message is one English string the interface shows, possibly a format string with `%s`-style placeholders. A plural category is one of the names the Unicode CLDR standard gives to the grammatical number forms of a language: English and Spanish have `one` and `other`; French treats 0 and 1 as `one`; Russian adds `few` and `many`.

## Plan of Work

The work was carried out in the milestones below. Each section records what it covered and the conventions it left.

### Forgotten-text checks

Both checkers fail on a plain string literal drawn untranslated, a line opts out with `//l10n:ignore <why>` (web: `// l10n-ignore: <why>` or a block comment of the same words among JSX children), and the pseudo-language screens are drawn by `TestDashboardInPseudoLanguageGolden` and `web/src/__tests__/pseudo-language.test.tsx`. A converted screen is added to those two tests, and the diff is read for plain English outside the brackets.

### Cleanup from issue #1948

Issue #1948 collected what the first run found; its wording, terminal-text, English-docs and flaky-test items were worked through and are ticked there with their commits (the MiniMax Code docs page moved to its own issue). They covered wording that disagreed with the glossary (the docs' and the Spanish and Portuguese catalogs' terms for an attached directory and for a message attachment, aligned as French had been, and the terminal and web catalogs made to agree); terminal text decided by English text, now typed facts (`core.DiscoveryBlocker`, `ImportSessionOption.MissingGitRepo`, `QuotaProviderOther.Placeholder`, the pending-submission kinds); labels that the web settings pages showed in the process's language, now forms taking an `l10n.Localizer` (`TestSettingsPagesAreDrawnInTheLanguageOfEachRequest`); duplicated formatters; English plurals that had been kept wrong for byte-identity; two wrong English docs sentences; the contexts for "%s (current)", "Straightforward" and "Launch"; and the open glossary choices, decided in the Decision Log. The flaky web and desktop tests it recorded were analysed there.

### Milestone 4: the command line

The `mj` command line: help text (about 87 commands and 340 arguments, declared through `subcommand(name, about)` and `clapCommand.option/flag/positional(id, help, …)` across `go/internal/cli`, laid out by the hand-written `writeHelp` and `reportError` in `go/internal/cli/clapstyle.go` and parsed in `clapparse.go`) and the runtime messages printed with `fmt.Print*`/`printLines`, plus `mj doctor`'s checks (`go/internal/setup/doctor.go`, `RenderHuman`). Activation: the `mj` process reads the environment and, before parsing arguments, the local `config.toml` (`core.ConfigLoad`, as `go/internal/cli/splash.go` does for symbols) and calls `l10n.Configure(config.Language)`; a daemon placed over SSH keeps its config remotely, so a client without a local `language` follows `auto`. Command names, flags, values and key names stay English; only the help sentences and messages translate. The 240 golden files under `go/internal/cli/testdata` stay English (tests never set a language); `TestCommandLineHelpAndUsageErrorsInFrenchGolden` pins French help. In an error built from `fmt.Errorf` chains, the sentence a person reads at the top of the chain is translated (`core/main_error.go` prints `Error:` and `Caused by:`), not the wrapped internals. `--json` output never translates.

#### How the command line is converted (Milestone 4 conventions)

The help text is held as `l10n.Text` and translated where it is drawn: `subcommand(name, about)` and the `option`, `flag` and `positional` declarations take `l10n.Text`, so a string literal there is already a catalog entry, and `writeHelp` and `reportError` (`go/internal/cli/clapstyle.go`) translate when they print, with clap's own words (`Usage:`, `Options:`, `error:`, `tip:`, `[default: %s]`) and the parser's messages (`clapparse.go`) as messages too. `cli.FollowConfiguredLanguage` (called by `go/cmd/mj/main.go` only, so tests stay English) reads `language` from the instance's `config.toml` before the arguments are parsed (`core.ConfigLanguageFrom`) and again once `--instance` is applied. `core.MainErrorReport` words `Error:` and `Caused by:`.

The runtime text is converted file by file. What a person reads is a message: what is printed (`fmt.Print*`, `fmt.Fprint*`, `io.WriteString`, `printLines`), and the top sentence of each error (`l10n.Errorf`, which is `fmt.Errorf` with the format translated so that `%w` still wraps; a message that wraps an error ends with exactly `: %w` in every language, with no space before the colon in French, because `core.ErrorChain` cuts the chain at `": " + cause`, and the catalog test enforces it). A message is a whole sentence in one format string, counted with `l10n.Count`, never joined from fragments. What is not translated: JSON and other output for programs (a command whose output is for programs calls `speakEnglish()` first, so its errors and its text are English too), file contents written for other tools, log lines (`slog`), prompts and descriptions for the agent, command, flag and key names, internal invariants and `panic` messages, and the wrapped cause inside an error chain. A line that must stay English ends with `//l10n:ignore <why>`. The checker finds what was missed: `go -C go/scripts/l10ncheck run . -only internal/cli -strict ../..` lists every plain string the command line passes to a printing or error call (`-strict` is the default for the full run). Code that compared the text it printed or an error's text reads a typed fact instead, as the settings code does.

### Milestone 6: text the daemon writes

Refusals, errors and notices reached clients as finished English sentences. The response shapes stay as they were: each client states its language on every request with the standard `Accept-Language` header (the Go client in `go/internal/client/http.go` through `SetAcceptLanguage`, which the command line's own API client also calls; the web viewer's `fetch` calls in `web/src/api/client.ts`). The browser's live feed (`/api/v1/viewer/events`) uses `EventSource`, which cannot set headers, so it carries `?language=` instead; the terminal's feed connection sends the header. A server middleware turns the header or parameter into an `l10n.Localizer` on the request context; an absent or unknown language is English, so an older client reads English as before. Request errors and refusals (`core.RefusalPrecondition`/`RefusalUnusable`, the `apiError…` family in `go/internal/server`) take `l10n.Text` formats and arguments and are worded with the request's Localizer when the response is written. A notice the daemon broadcasts (`wiretypes.RuntimeNotice`) keeps its message and arguments until delivery and is worded per connection. Text the daemon stores for later readers (transcript system lines, recorded notices, the queued session notices of the `session_notices` table) keeps its message and arguments beside the English sentence, a stored-format change classified compatible (revision 194 adds a nullable column and the stored body is decoded leniently), with relay protocol 118 gating the command for older workers; rows written before stay in the English they were written in. `go/internal/setup` (the doctor checks the daemon runs) and the conversation notices `chat` sends through the relay were converted the same way.

#### How the daemon's answers are worded (Milestone 6 conventions)

A client states its language on every request: the Go client sends `Accept-Language` with its active language (`setAcceptLanguage` in `go/internal/client/http.go`), the web viewer sends it on every `fetch` (`rawFetch` in `web/src/api/client.ts`) and `language=` on the live feed's URL (an `EventSource` cannot set headers). The middleware `requestLanguage` (`go/internal/server/server_language.go`, the outermost layer of `routesRoutes`) turns either into a `l10n.Localizer` on the request context (`requestLocalizer(ctx)`; none, or a language no catalog serves, is English, so an older client reads what it always has). A sentence the daemon makes for a client is a `l10n.Message` (`l10n.Msg`, `MsgC`, `CountMsg`: the English format and its arguments) kept until delivery: `core.Refusal` made with `RefusalPreconditionf` / `RefusalUnusablef`, `ApiFailure` with `NewApiFailureMsg` and the `ApiFailure…f` constructors, `apiError` with the `apiError…f` constructors. `ErrorResponse` words the failure with the request's localizer (`ApiFailure.wordedIn`); `Message` and `Error()` stay the English sentence, which logs and older readers use. The checker treats any function with `format l10n.Text, args ...any` parameters like `l10n.F`, so each `…f` call's format is a catalog entry and its argument count is checked.

A notice the daemon broadcasts (`RuntimeState.pushNotice` and its variants; `wiretypes.RuntimeNotice`) keeps its `Words` (not serialized) beside `Text`, and each delivery to a client (the viewer snapshot for the web, the runtime feed for the terminal, `sessions/{id}/notices`) words it with that connection's localizer. Text the daemon stores for later keeps its `Words` beside the English text: `RelayCommandRecordNotice`, `RelayObservationNotice`, `TranscriptBodySystem` and the `session_notices.words` column. `RelayClient.Submit`, the one place commands pass, strips `Words` for a worker older than relay protocol 118 (`RelayNoticeWordsProtocol`), because worker commands are decoded strictly. The terminal words a stored line with its process's language (`client.SystemLineText`); the web viewer's conversation endpoint words a copy of each entry for the request, because the conversation is projected once and shared. A `Message` can hold another `Message` as an argument, worded with it.

### Milestone 7: automatic detection

`detected` in `go/internal/l10n/l10n.go` and `DETECTED` in `web/src/l10n/index.ts` hold `fr`, `es` and `pt-BR`, so `auto` follows the locale. The help text of the `language` setting (`client` `SpecificHelp`), `go/internal/core/assets/skills/mj/references/configuration.md` and the configuration docs page say so. Native detection covers the case where the environment variables are not set (Windows `GetUserDefaultLocaleName`, macOS `AppleLanguages` when started outside a terminal). A further language is one catalog file per surface plus a docs locale.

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

Each surface's checker exits 0 with no output, and its tests pass with every English golden unchanged (except deliberate English fixes). The forgotten-text checks fail on a deliberately added English literal in a drawing call and pass on master. The terminal was run as a real build in isolated instances: `mj --help` under `language = "fr"` prints French help with English command and flag names; the 240 English CLI goldens are unchanged; with `language = "auto"`, `LANG=fr_FR.UTF-8`, `es_ES.UTF-8` and `pt_BR.UTF-8` print the three languages and `de_DE.UTF-8` and `C` print English, `LC_ALL` beats `LANG`, a configured language beats the locale, and a session's `mj` (`MJ_SESSION_ID` set) stays English. One daemon answered the same refusal in French, Spanish and English to three requests that stated `Accept-Language: fr`, `es` and nothing. A stored notice is followed down its chain by tests: chat records it with its words, the worker's journal and the projection keep them, the stored JSON reads back, the terminal words it with the process language and the conversation endpoint words it per request. The web viewer and the desktop app are covered by their unit tests, their checkers, the pseudo-language screens and the deterministic browser suite; the docs by their build, which checks every link, and the stale-page report, which lists none.

## Idempotence and Recovery

Both checkers' update modes are safe to repeat: they keep existing translations, add empty entries for new messages and remove entries for messages that no longer exist. Converting text changes no English output, so each file can be converted and pushed on its own, and a half-converted package is correct: unconverted text stays English. The docs stamp records which English a translation matches, so a page can be refreshed any time. The stored-format change in Milestone 6 is the one step that is not freely repeatable: its migration (revision 194) applies once, keeps older readers working, and never rewrites rows written before it.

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

Revision history. 2026-12-10: written as the first run's record, with the Progress, discoveries and decisions of the parallel run. 2026-12-11: the work completed; the sections describe what was done and the conventions it left, and the plan holds no outstanding work.
