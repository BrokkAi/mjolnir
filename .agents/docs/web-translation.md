# Translating the web viewer and the desktop app

Notes for converting a screen of `web/src` or `desktop/` to translated text.
The mechanism is in `web/src/l10n/index.ts`; the plan is
`.agents/plans/interface-languages.md` (Milestone 5); the terms are in
`.agents/docs/translation-glossary.md`. `web/src/components/shell` and
`web/src/App.tsx` are the converted example.

## Writing text

Import the functions by name from the module (`../../l10n` in `web/src`,
`@/l10n` in `desktop/src`). The checker rejects a namespace import, a
re-export, and passing a function as a value, because each would hide calls
from it.

- `t('Sign out')` in JSX text and in `aria-label`, `title` and `placeholder`.
- `tf('Could not load Mjolnir: %s', error)` for a sentence with values. Never
  build a sentence from pieces or from a template literal: ``t(`…${x}`)`` is
  an error. Only `%s`, `%d`, `%v`, `%%` and `%[n]s` are formatted; a
  translator reorders with `%[2]s`.
- `tn(count, '%d needs attention', '%d need attention', count)` for anything
  counted. The count is formatted only if it is also an argument. Correct the
  English singular while you are there; nothing else may depend on the old
  wording, so search the tests first.
- `tc('theme', 'Dark')` when a short word could need two translations
  elsewhere (genders, a noun versus a verb). Name the context by what the
  text describes and reuse existing names.

A value computed once at module load is drawn in whatever language was active
then. A table at module level holds a function, `label: () => t('Settings')`,
and the component calls it. The same goes for a `const` at the top of a file.

Dates and numbers: `toLocaleString(activeLocale(), …)`,
`toLocaleTimeString(activeLocale(), …)`, `new Intl.NumberFormat(activeLocale())`.
Never `[]` or no argument, which follow the browser instead of the chosen
language.

Leave English: `console.*`, identifiers, key names, and anything a person
types or the daemon sends (session titles, API errors, settings pages, which
the daemon draws in the language each settings request names).

## Catalogs

After changing text, from the repository root:

    npm --prefix web run l10n -- --update

then fill in every empty entry of `web/src/l10n/catalogs/{fr,es,pt-BR}.json`
following the glossary, and run `npm --prefix web run l10n` until it passes.
CI (`checks.yml`, job `web-translations`) runs the same check. Before
choosing a word, look for the same English in `go/internal/l10n/catalogs`; a
view's name must read the same in the terminal and the browser.

The files merge entry by entry once the clone defines the merge driver
(`AGENTS.md`, Interface text).

## Tests

Tests run in English, because no test loads a catalog unless it asks for one,
so existing queries by English text keep working. A test that wants another
language calls `await configureLanguage('fr')` and sets it back to `'en'`
after; see `web/src/l10n/__tests__/l10n.test.ts`.

## Seeing it

`auto` never selects a language yet (`DETECTED` is empty in
`web/src/l10n/index.ts`, as `detected` is in Go), so set `language = "fr"`
in an isolated instance's `config.toml` to see French. The browser keeps the
last language in local storage (`mj-language`) and draws its first frame in
it before the snapshot arrives; a change of language remounts the tree under
`App` (it is keyed on `useLanguage()`).

## The bundle

The daemon embeds the build in `go/internal/server/data/web/dist`. After a
change under `web/src`, run `npm --prefix web run build` and commit the
directory, deleted hashed files included (`git add go/internal/server/data/web/dist`
stages removals under that path). When a merge conflicts in the bundle, take
upstream's side and build again.

## The desktop app

`desktop/src` reuses the shell's components through `@`, and its own
`main.tsx` and `App.tsx` start the language as `web/src` does
(`startLanguage()` before the first render, the tree keyed on
`useLanguage()`). The desktop language preference in
`userData/desktop-prefs.json` is applied with `configureLanguage` once it has
loaded: `daemon` follows the snapshot's `language`, `auto` follows the system
locale, and any other value is a catalog tag. The terminal frame
(`desktop/src/terminal/main.ts`) is a document of its own and calls
`startLanguage()` too, reading the language the window keeps in storage.

The Electron main process (`desktop/electron`: menus, notifications, and the
installer, discovery and connection messages the window shows) imports
`t`, `tc`, `tf` and `tn` from `desktop/electron/l10n.ts`, not `@/l10n`: the
catalogs load through Vite's `import.meta.glob`, and the main process is
bundled by esbuild. That module imports each catalog file by name and looks
messages up with `web/src/l10n/catalog.ts`, the same code `index.ts` uses, so
its messages live in the same catalogs; the checker fails when a catalog is
added that it does not import. The window owns the language: it reports
`activeLanguage()` over the preload bridge (`setLanguage`), and the main
process rebuilds the application menu in it and keeps it in
`userData/mj-language` for the next launch. Give a role menu item its label
(`{ role: 'undo', label: t('Undo') }`); Electron names roles in English. A
name the window draws, such as the local connection's ("This computer"), is
translated in the window, not sent translated by the main process.
