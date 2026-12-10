# Mjolnir documentation site

The public site is an Astro Starlight project. Use a Node.js version supported
by the locked Astro dependency (CI uses Node.js 24). From this directory:

```sh
npm ci
npm run check
npm run build
PUBLIC_DOCS_BASE=/mjolnir npm run build
```

`npm run build` checks every local page and asset link after rendering. The
non-root build proves those links also work when the site is deployed below a
path prefix.

## Translations

The site is published in English at the root and in French (`/fr/`), Spanish
(`/es/`) and Brazilian Portuguese (`/pt-br/`). A translated page lives at
`src/content/docs/<locale>/<page>.md` and records the hash of the English page
it was translated from; when that English page changes, the translation shows a
banner saying it may be out of date. `node scripts/translations.mjs` lists the
missing and stale pages of each language. How to translate a page is described
in `.agents/docs/translation-glossary.md` and `.agents/docs/docs-translation.md`
at the repository root.

## Target guides

`go/internal/targets/data/docs/PODMAN.md` and
`go/internal/targets/data/docs/DOCKER.md` are the canonical runtime guides,
embedded in `mj`; this directory owns `SSH.md` and `AWS.md`. The `predev`, `precheck`, and `prebuild` hooks copy them into
`src/content/docs/` with Starlight frontmatter. Edit the uppercase source,
not the generated lowercase page.

## Current UI screenshots

The screenshots in `src/assets/screenshots/` are SVG captures produced by the
real dashboard renderer (`go/internal/tui/docs_screenshots_test.go`). Regenerate
all of them after a relevant TUI change from the repository root. `NO_COLOR` is
cleared so Settings describes the same theme as the captured palette:

```sh
NO_COLOR= MJ_GENERATE_DOCS_SCREENSHOTS=1 go/scripts/go-dev test ./internal/tui -run TestGenerateDocumentationScreenshots -count=1 -v
```

Review the resulting dashboard, new-session wizard, command-palette and setup
images, then run the site checks above. The test is skipped unless
`MJ_GENERATE_DOCS_SCREENSHOTS` is set, so ordinary test runs never rewrite
documentation assets.

## Web UI screenshots

The Web UI screenshots show the real compiled `web/` app with synthetic
fixture data. After installing `web/` dependencies with `npm ci`, regenerate
them from the `docs/` directory:

```sh
node scripts/capture-web-mobile.mjs
node scripts/capture-web-usage.mjs
```

Both scripts build into a temporary directory, serve it with Vite preview,
and use cached Playwright and Chromium. They do not start a daemon or change
the application build output. Set `PLAYWRIGHT_MODULE` if Playwright is not
available in the local or npx cache; its matching Chromium browser must already
be installed. Review `src/assets/screenshots/web-mobile-*.png` and
`src/assets/screenshots/web-usage-dashboard.png` before publishing the docs.

## Keeping documentation aligned

Update the relevant guide and reference together when behavior changes:

The configuration reference's canonical source is
`go/internal/core/assets/skills/mj/references/configuration.md`. It ships with the
localhost `mj` skill; the same synchronization hooks generate its website
page. Edit that source instead of `src/content/docs/configuration.md`.

| Surface | Implementation to check | Documentation |
| --- | --- | --- |
| Commands and flags | `go/internal/cli/main.go`, `go/internal/cli/api_commands.go`, `go/internal/cli/acp.go`; `mj --help` | CLI reference, ACP agent, README examples |
| Configuration fields and defaults | `go/internal/core/config.go` and the `config_*.go` files beside it | Configuration reference and affected task guide |
| Harness capabilities and launch policy | `go/internal/core/config_harness.go`, `go/internal/core/harness_runtime.go`, `go/internal/workerlaunch/` | Profiles, targets, overview, security |
| Session and workspace lifecycle | `go/internal/controller/`, `go/internal/daemon/`, the `server_api*.go` files of `go/internal/server/` | Sessions, durability, workspaces, CLI and API references |
| Packaging and prerequisites | `install.sh`, `install.ps1`, `scripts/install.sh`, `go/scripts/package-release.sh`, `npm/scripts/package-release.mjs` | Install, README, contributing guide |

Paths in that table are relative to the repository root. Treat the source as
the authority for shipped behavior; planning notes in `.agents/` may describe
unfinished work. Keep historical release notes and vendored material identified
as such. Prefer links to the relevant guide over repeating version pins and
capability lists across pages. The build checks links; it cannot verify that a
documented default or lifecycle claim matches the code.
