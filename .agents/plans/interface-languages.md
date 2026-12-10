# Show Mjolnir's interface in the user's language

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Mjolnir shows English only: every menu, footer hint, dialog, settings label, help text and error is an English string written directly in the code. After this work a person chooses a language in Settings → Interface → Language (or leaves it on "follow the system"), and the dashboard, the conversation view, the settings screens, the `mj` command line and the web viewer show that language. French, Spanish and Brazilian Portuguese come first because the project owner can read and validate them; further languages are then one catalog file each.

The first milestone is visible on its own: set `language = "fr"` in `config.toml`, start `mj`, open the command palette, and every command name, description and footer hint is French.

## Progress

- [x] (2026-12-10) Surveyed where user-visible text lives and how it is composed (see Context and Orientation).
- [x] (2026-12-10) Chose the mechanism (see Decision Log).
- [x] (2026-12-10) Milestone 1: catalog package (`go/internal/l10n`), checker (`go/scripts/l10ncheck`, run in `go.yml`), `language` setting on Settings → Interface, activation in the dashboard, and the command registry and palette (279 messages) in French, Spanish and Brazilian Portuguese. Verified in a real `mj` in an isolated instance with `language = "fr"`.
- [x] (2026-12-10) Before Milestone 2 fans out: message contexts (`l10n.Tc`), per-language translators for daemon-drawn text (`l10n.Localizer`), the catalog merge driver (`go/scripts/l10ncheck/merge.py`), everyday words in the glossary, and the daemon pinned to English.
- [ ] Milestone 8: the documentation site in French, Spanish and Brazilian Portuguese (completed 2026-12-10: Starlight locales `fr`, `es`, `pt-br`, translated sidebar and components, the stale-translation banner and `docs/scripts/translations.mjs`, the translator's note `.agents/docs/docs-translation.md`, and the home page, overview and quickstart in all three languages; remaining: the other 32 pages per language, being translated in four groups per language).
- [x] (2026-12-10) Milestone 2: the dashboard, the conversation view and the settings pages (2268 terminal messages in all three languages). The daemon draws a browser's settings page through a per-request `l10n.Localizer` (`client.SettingsText`, test `TestSettingsPagesAreDrawnInTheLanguageOfEachRequest`). About thirty places that decided things by matching their own English text now read the underlying value, and fixed English label widths are measured.
- [x] (2026-12-10) Milestone 3: display labels in `go/internal/core` and `go/internal/wiretypes` (a separate `Display…` form where the original is stored, sent or logged), translated sizes, ages and dates (`core.FormatDisplayTime`). Leftovers that still match English (pending-submission statuses, effort blockers, import scan reasons, quota provider headings, core labels on the web settings pages) are being fixed.
- [ ] Milestone 4: the `mj` command line (help text and runtime messages).
- [x] (2026-12-10) Milestone 5: the web viewer and the desktop app (1378 web messages): `web/src/l10n` and its checker, the configured language carried in the snapshot, every `web/src` feature and the desktop window, terminal frame and native menus in French, Spanish and Brazilian Portuguese. Still English: what the daemon sends (Milestone 6) and the settings pages until the server renders them with the browser's Localizer (in progress with the settings conversion).
- [ ] After Milestones 2 and 5 land: catch forgotten text. Extend both checkers to flag a plain string literal passed to a call that draws text (Go: `SetNotice`, `RawLine`, `RawText`, `StyledSpan`, `StyledLine`, button and field labels; web: JSX text and `aria-label`, `title`, `placeholder` attributes), and add one pseudo-language golden of the main dashboard and of the web shell, where every translated message is marked so any unmarked English on screen stands out.
- [ ] Milestone 6: text the daemon writes for a person (refusals, notices, setup checks, transcript system lines).
- [ ] Milestone 7: turn on automatic detection for the finished languages; add further languages.

## Surprises & Discoveries

- Observation: the command registry is built once in a package `init`, so a translation applied while building the table would freeze the language chosen at process start.
  Evidence: `go/internal/tui/actions.go`, `commands = commandTable()` in `init`. This is why table fields hold the English source (`l10n.Text`) and are translated where they are drawn.

- Observation: tests on the owner's machine run under a French locale, and the test binaries must stay English or every golden file fails there.
  Evidence: project memory records that the host's Git speaks French and tests pin `LANGUAGE=en`. This is why the language never comes from the environment unless the real `mj` process asks for it.

- Observation: the same English word needs different translations in different places, and the catalogs cannot express that yet.
  Evidence: `None` and `Native` in `go/internal/tui/palette.go` are values of the "Sub-agents" fact, so the Spanish and Portuguese translators made them agree with that plural noun (`Nativos`). The next `None` elsewhere will want another gender or number. The plan is a second lookup function, `l10n.Tc(context, message)`, whose catalog key is the context, a `|`, and the message; the checker records the pair. It was left out of Milestone 1 because nothing collided yet, and must exist before many hands add messages.

- Observation: a translated description is often longer than the row the English fitted, and the English itself was already being cut off in places.
  Evidence: the palette's one-row description cut "Enregistrer une copie de récupération et libérer l'environnement. Reprendre cette se". The row now wraps to as many rows as the text needs, up to three, which also un-truncates four long English descriptions (the changed lines in `command-palette.txt`, `session-action-menu.txt`, `change-workspace-combobox.txt` and `dashboard-dialogs.txt`).

- Observation: the English configuration reference links `/terminal-surface/#conversation-panes`, a section removed with the multi-pane grid (#1891), and still documents the split and zoom pane keys. Fragment checking therefore covers only translated pages for now.
  Evidence: the docs worker's report on 2026-12-10; `go/internal/core/assets/skills/mj/references/configuration.md`.

- Observation: the checker takes about 45 seconds, because it type-checks the module three times (Linux, macOS, Windows).
  Evidence: `time go -C go/scripts/l10ncheck run . ../..` on the development container. Acceptable in CI; locally it is run only when messages change.

- Observation: strings shared with other packages limit what one file's conversion can finish. The palette's hint line ("↑↓ browse · Click/Enter runs · Tab moves · Esc closes") is built in `go/internal/chat/components_dialog.go`, and the word "then" in the footer's `ctrl+b then g` comes from the key formatter, so both are still English in the French palette.
  Evidence: `go/internal/tui/testdata/tests/golden/command-palette-fr.txt`.

## Decision Log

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

- Decision: Portuguese ships as Brazilian Portuguese (`pt-BR`) first.
  Rationale: it has the larger user base, and a `pt-PT` locale falls back to it. A European Portuguese catalog can be added later as its own file. The owner has not stated a preference; change this entry if they do.
  Date/Author: 2026-12-10, Claude.

## Outcomes & Retrospective

Milestone 1 (2026-12-10): the mechanism works end to end. With `language = "fr"` the command palette, its session facts, the unavailable-command reasons and the footer hints are French in the real dashboard; Spanish and Brazilian Portuguese have the same coverage. English output is unchanged except where a cut-off description now wraps and where Settings → Interface gained its Language row. About 279 of an estimated 6,000 to 7,500 messages are done, so the bulk of the work is Milestones 2 to 6. The owner can validate the three languages by setting `language` and reading the palette; `auto` still shows English.

What the first slice taught about the rest: converting a file is mostly mechanical once fields and literals are typed `l10n.Text`, because the compiler then lists every consumer. The slow parts are the ones the survey predicted: sentences assembled from fragments, fixed label widths, and rows sized for English.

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

Terms used below. A catalog is a file that maps each English message to its translation in one language. A message is one English string the interface shows, possibly a format string with `%s`-style placeholders. A plural category is one of the names the Unicode CLDR standard gives to the grammatical number forms of a language: English and Spanish have `one` and `other`; French treats 0 and 1 as `one`; Russian adds `few` and `many`.

## Plan of Work

### Milestone 1: the mechanism, proven on the command palette

This milestone adds everything later milestones reuse and proves it on one complete, visible area.

Create the package `go/internal/l10n`. It is a new package because every other package that shows text must import it, including `go/internal/core`, which imports nothing of Mjolnir's except `async` and `serdejson`. It defines the type `Text`, the functions `T`, `F` and `Count`, the list of languages, the process's language state, and it embeds the catalogs in `go/internal/l10n/catalogs`.

Create the checker `go/scripts/l10ncheck`, a separate module like `go/scripts/sumcheck` because it needs `golang.org/x/tools/go/packages` to type-check the tree. It loads every package of the main module for Linux, macOS and Windows, collects every constant of type `l10n.Text`, and writes or verifies `go/internal/l10n/catalogs/source.json`, the list of all messages with the files that use them. With `-update` it also adds missing entries (empty) to each language catalog and removes entries whose English no longer exists. Without `-update` it fails when anything is out of date. It also reports a non-constant conversion to `l10n.Text` and an `l10n.F` call whose argument count does not match its format.

A test in `go/internal/l10n` then checks each catalog against `source.json` without type information: the same keys, no empty translation, the same placeholders in the same argument positions, valid plural categories, and the canonical file encoding.

Add the `language` setting: the type `LanguageChoice` in `go/internal/core/config_ui.go`, the field in `Config` and `storedConfig` in `go/internal/core/config.go`, and the label, choices, choice labels and help in `go/internal/client/settings_schema.go`, with the row on the Interface page (`VisibleKeys` and `HiddenRootKey` in `go/internal/client/settings_page.go`, `PagePath` in `go/internal/client/settings_draft.go`). Document it in `go/internal/core/assets/skills/mj/references/configuration.md`.

Activate it in the dashboard: `mj` reads the environment's language once at startup, and `DashboardState.SetRuntimeConfig` passes the configured choice to `l10n.Configure`.

Translate the command registry in `go/internal/tui/actions.go`: the label, description and footer word of every command, the reasons a command is unavailable, and the palette's own chrome in `go/internal/tui/palette.go`. The palette search matches the translated label and the English one, so a person who knows a command by its documented English name still finds it.

Add a golden test that renders the command palette in French.

### Milestone 2: the rest of the terminal

Work through `go/internal/tui`, `go/internal/chat` and `go/internal/client` file by file. Each change wraps the file's user-visible text, translates it into every catalog, and fixes what the file assumes about English: sentences built by concatenation become one format string, fixed label widths become measured widths, and code that parses display text reads the underlying value instead. This is the bulk of the work (about 2,500 messages) and is suitable for several workers in parallel, one per group of files, because catalog entries are sorted and merge cleanly.

### Milestone 3: shared labels, numbers and time

Give the label methods in `go/internal/core` and `go/internal/wiretypes` translated results where the result is only displayed. Where the same method also produces a stored or wire value (`MountAccess.Label`, `CheckStatus.Label`, `SessionState.GoString`), add a separate display label and leave the stored form alone. Replace `core.Counted` call sites with `l10n.Count`, and move the relative-time, duration and date formatters behind one set of translated helpers.

### Milestone 4: the command line

Translate help text (87 commands, about 340 arguments, the help and usage templates in `go/internal/cli/clapstyle.go` and `clapparse.go`) and the runtime messages. The `mj` process activates the language before it parses arguments, from the local `config.toml` and the environment. The golden files stay English; one French golden of the root help is added.

### Milestone 5: the web viewer and desktop wrapper

The browser needs the same catalogs shape in TypeScript and its own language choice, which today has no equivalent (its theme lives in the browser's local storage, not in `config.toml`). This milestone needs a short design pass of its own before work starts, recorded here.

### Milestone 6: text the daemon writes

Refusals, errors and notices reach clients as finished English sentences. The response shapes stay as they are: each client states its language on every request and on its feed connection with the standard `Accept-Language` header (a browser sends one already; the web viewer and the terminal set it to the language they resolved), and the daemon words the sentence with `l10n.For(that language)` instead of English. A client that sends no header, such as an older one, reads English as today. Request errors and refusals know their client when they are written. A notice the daemon broadcasts today is one English string sent to every connection, so it must instead keep its message and values until it is delivered and be worded for each connection. Text the daemon stores and shows later (transcript system lines such as "Context cleared", recorded notices, queued session notices, a session's last error) needs its message and values stored instead of the sentence, a stored-format change with its own migration; rows written before it keep the English they were written in.

### Milestone 8: the documentation site

Configure Starlight's locales in `docs/astro.config.mjs` (labels and sidebar translations), translate the site's own components (`docs/src/components`), add the staleness record and banner, and translate every page of `docs/src/content/docs` and the pages `docs/scripts/sync-podman.mjs` generates into `docs/src/content/docs/{fr,es,pt-br}/`. Internal links in a translated page point at the same language. `npm --prefix docs run build` must pass with the link checker.

### Milestone 7: detection on, more languages

Add the finished languages to the list `auto` may select. Add native detection where the environment variables are not set (Windows, and macOS started outside a terminal). Add further catalogs.

## Concrete Steps

All commands run from the repository root unless a directory is given.

Check that the catalogs match the source, and rewrite them after changing any message:

    go -C go/scripts/l10ncheck run . ../..
    go -C go/scripts/l10ncheck run . -update ../..

After `-update`, search each `go/internal/l10n/catalogs/<language>.json` for `""` and fill in the new translations.

Run the catalog tests and the tests of a package whose text changed:

    go/scripts/go-dev test ./internal/l10n -count=1
    TZ=UTC go/scripts/go-dev test ./internal/tui -run Golden -count=1

## Validation and Acceptance

Milestone 1 is accepted when all of the following hold. The checker exits 0. `go/scripts/go-dev test ./internal/l10n ./internal/core ./internal/client ./internal/tui -count=1` passes with every existing golden file unchanged. The new French palette golden shows French labels and descriptions. In an isolated instance (`mj --instance <name>`, with `MJ_CONFIG_DIR` and `MJ_DATA_DIR` unset) whose `config.toml` contains `language = "fr"`, the dashboard's footer and command palette are French, and Settings → Interface shows a Language row whose choices are the languages by their own names.

## Idempotence and Recovery

The checker's `-update` is safe to repeat: it keeps existing translations, adds empty entries for new messages and removes entries for messages that no longer exist. Wrapping text changes no English output, so each file can be converted and committed on its own, and a half-converted package is correct: unconverted text stays English.

## Artifacts and Notes

The live dashboard's footer and palette in an isolated instance whose `config.toml` holds `language = "fr"` (2026-12-10):

    ╭ × ✦ Commandes ───────────────────────────────────── 32 commandes ╮
    │  Volet Sessions  ──────────────────────────────────────────────  │
    │› Créer une session — Configurez d'abord au moins un profil et une cible.   n / N / ctrl+b c  │
    │  Tout marquer comme lu                                                 ctrl+b a  │
    │  Rechercher des sessions                                                      /  │
    ...
    / rechercher (filtre a/b/w/i/d) · Tab volet │ ctrl+b then g sessions · a lu · b volets · q détacher · u web · shift+r actualiser · : / ? palette

The terminology the three languages share is in `.agents/docs/translation-glossary.md`; every translator, human or agent, follows it.

## Interfaces and Dependencies

In `go/internal/l10n/l10n.go`:

    // Text is an English message. Every constant of this type is a catalog entry.
    type Text string

    func T(message Text) string                       // the message in the active language
    func (message Text) T() string                    // the same, for a value held in a table
    func F(format Text, args ...any) string           // fmt.Sprintf with the translated format
    func Count[N integer](n N, one, other Text, args ...any) string // picks the plural form for n, then formats with args

    type Language string                              // a BCP 47 tag: "en", "fr", "es", "pt-BR"
    func Languages() []Language                       // English, then every catalog
    func (l Language) Name() string                   // the language's own name: "Français"

    func UseEnvironment(getenv func(string) string)   // called once by the mj process
    func Configure(choice string)                     // "auto", or a language tag
    func Active() Language

The package depends on `golang.org/x/text/language` to match a locale to a catalog and on `golang.org/x/text/feature/plural` to choose a plural category. Both belong to `golang.org/x/text`, which the module already requires.

A catalog, `go/internal/l10n/catalogs/fr.json`:

    {
      "language": "fr",
      "name": "Français",
      "messages": {
        "%d session": {"one": "%d session", "other": "%d sessions"},
        "Go to Session": "Aller à la session"
      }
    }
