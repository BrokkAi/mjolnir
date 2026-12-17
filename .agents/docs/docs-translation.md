# Translating a docs page

The documentation site (`docs/`, Astro Starlight) is published in English, French, Spanish and Brazilian Portuguese. This note is everything needed to translate one page or refresh a stale one. Read `.agents/docs/translation-glossary.md` first: its rules, its per-language style and its terms tables bind here exactly as they do for the interface. The design is in `.agents/plans/interface-languages.md` (Milestone 8).

## Where a translation lives

The English page `docs/src/content/docs/<page>.md` (or `.mdx`) is translated into `docs/src/content/docs/<locale>/<page>.md`, with the same file name and extension, where `<locale>` is `fr`, `es` or `pt-br`. Its URL is `/<locale>/<page>/`. A page with no translation is still served at that URL, in English, with Starlight's "not translated" notice.

Five English pages are generated, not written: `configuration`, `podman`, `docker`, `ssh` and `aws`. `docs/scripts/sync-podman.mjs` builds them from `go/internal/core/assets/skills/mj/references/configuration.md`, `go/internal/targets/data/docs/PODMAN.md`, `go/internal/targets/data/docs/DOCKER.md`, `docs/SSH.md` and `docs/AWS.md`, and Git ignores the English output. Translate the generated page (run `node docs/scripts/sync-podman.mjs` to produce it), not the source: the generated page has the site's links and frontmatter. The translation itself is an ordinary committed file. Drop the `editUrl` line from its frontmatter so the edit link opens the translation.

The site's own strings (header, home-page hero, the stale-translation banner) are in `docs/src/content/i18n/<lang>.json`, one key per string; sidebar labels are the `translations` beside each entry in `docs/astro.config.mjs`. Both are already translated; a new string there needs all three languages, and the build fails while one is missing.

## Steps

From the repository root (run `npm ci --prefix docs` once if `docs/node_modules` is missing):

1. Copy the English page to `docs/src/content/docs/<locale>/<page>.md(x)` and translate it in place, top to bottom, leaving nothing out.
2. Record which English it was made from: `node docs/scripts/translations.mjs stamp <locale>/<page>`. This writes `sourceHash` into the frontmatter.
3. Build: `npm --prefix docs run build`. It renders every page and checks every link; it must pass.
4. Check the status: `node docs/scripts/translations.mjs` lists, per language, stale and missing pages. Your page must no longer be listed.
5. Commit only your files, for example `git add docs/src/content/docs/fr/install.md`.

`node docs/scripts/translations.mjs hash <page>` prints the current hash of an English page without writing anything.

## Frontmatter

Keep every field of the English frontmatter, in the same order, and add `sourceHash` (written by `stamp`, quoted):

    ---
    title: Démarrage rapide
    description: Configurer Mjolnir, vérifier l'installation et lancer votre première session de harness.
    sourceHash: "1f0c7a9e42d3"
    ---

Translate `title`, `description` and, on the home page, `hero.tagline` and each hero action's `text`. Keep `template`, `hero.title`, every `link`, `icon` and `variant` as they are. Quote a translated value that contains `: ` (`title: "Mjolnir : le plan de contrôle"`).

## What never changes

Translate prose, headings, table cells, image `alt` text, `aria-label`s and figure captions. Keep exactly as written:

- fenced code blocks and inline code, including commands, flags, paths, configuration keys and sections (`[review]`, `[keys]`), config values (`codex`, `bare`, `open-code`), environment variables and placeholders (`<profile-id>`);
- URLs, external links and image paths;
- product and proper names: Mjolnir, Codex, Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH, Antigravity, MiniMax Code, ACP, GitHub, GitHub Watch, Podman, Docker, Apple container, SSH, EC2, AWS, WSL2, tmux, Tailscale, Node.js, Jev, SessionWiki;
- key names and chords (`Enter`, `Esc`, `Tab`, `Shift+Tab`, `prefix+q`, `ctrl+b`);
- numbers, versions and units;
- HTML and MDX markup: tags, attributes, `class` names, `{expressions}`.

Names of interface elements, usually in bold (**Add machine**, **Settings → Privacy**), are written as the interface shows them in that language: use the translation in `go/internal/l10n/catalogs/<lang>.json` when the catalog has the label, otherwise translate it with the glossary's words.

## Links

A link in a translated page stays in its language. Add the locale to every site path: `/install/` becomes `/fr/install/`, `/security/#the-mjolnir-guardian` becomes `/fr/security/#...`. Relative links (`href="sessions/"` on the home page) already resolve inside the language; leave them. The build fails on a link from a translated page to an English page.

A fragment (`#...`) is the slug of a heading, and a translated heading has its own slug: lowercase, spaces to `-`, punctuation dropped, accents kept (`## Où aller ensuite` is `#où-aller-ensuite`). Point a fragment at the heading as the target page shows it in your language: the translated heading when that page is translated, the English heading while it is not. The build checks fragments in translated pages. When you translate a page, the build therefore also reports the links in other translated pages that still use its English fragments; fix those links in the same commit.

## MDX pages

Keep every `import` line and component (`<Image>`, `<figure>`, `<a class="shot__zoom">`) in place. A translated page sits one directory deeper, so each relative import gains one `../`: `'../../assets/screenshots/dashboard.svg'` becomes `'../../../assets/screenshots/dashboard.svg'`. Translate the text inside the markup (`alt`, `aria-label`, captions, headings, paragraphs) and nothing else.

## Style

Follow the glossary's terms tables strictly; a term in them has one translation everywhere. Beyond them, translate meaning faithfully and completely, in the register of good technical documentation in that language: do not summarize, merge, reorder or drop sentences, list items, table rows or notes. Keep the structure (headings, lists, tables) one to one so a reader can compare languages.

- French: address the reader as `vous`, using imperatives for instructions (`Exécutez`, `Appuyez sur`). Put a space before `:`, `;`, `?` and `!`. Quotations use `« »` with inner spaces.
- Spanish: neutral international Spanish, addressing the reader as `tú` (`Ejecuta`, `Pulsa`). Questions and exclamations open with `¿` and `¡`.
- Brazilian Portuguese: address the reader as `você` (`Execute`, `Pressione`), with Brazilian spelling and vocabulary (`contêiner`, `arquivo`, `tela`).

Headings use sentence case. A heading or a frontmatter `description` that starts with a verb uses the infinitive, as the glossary's labels do (`## 1. Ouvrir le tableau de bord`, `## 1. Abrir el tablero`, `## 1. Abrir o dashboard`); prose, including the home page's `<h2>` sentences and `hero.tagline`, addresses the reader. Keep the English's emphasis (bold, italics) on the equivalent words.

## Refreshing a stale page

A page whose English changed after its `sourceHash` was recorded shows a banner saying the translation may be out of date, linking the English page, and `node docs/scripts/translations.mjs` lists it as stale. To see what changed in English since the translation was last stamped:

    git diff "$(git log -1 --format=%H -- docs/src/content/docs/fr/<page>.md)" -- docs/src/content/docs/<page>.md

For a generated page, diff its source file instead. Update the translation to match the current English, run `stamp` again, build, and commit. Edits to the English frontmatter also make a page stale.
