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

## Target guides

`mj-targets/docs/PODMAN.md` and `mj-targets/docs/DOCKER.md` at the repository
root are the canonical embedded runtime guides; this directory owns `SSH.md`
and `AWS.md`. The `predev`, `precheck`, and `prebuild` hooks copy them into
`src/content/docs/` with Starlight frontmatter. Edit the uppercase source,
not the generated lowercase page.

## Current UI screenshots

The screenshots in `src/assets/screenshots/` are SVG captures produced by the
real Ratatui dashboard renderer. Regenerate all of them after a relevant TUI
change from the repository root:

```sh
cargo test -p brokk-mj-tui generate_documentation_screenshots -- --ignored --nocapture
```

Review the resulting dashboard, new-session wizard, and command-palette images,
then run the site checks above. The generator is an ignored test so ordinary
test runs never rewrite documentation assets.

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
`mj-core/assets/skills/mj/references/configuration.md`. It ships with the
localhost `mj` skill; the same synchronization hooks generate its website
page. Edit that source instead of `src/content/docs/configuration.md`.

| Surface | Implementation to check | Documentation |
| --- | --- | --- |
| Commands and flags | `mj-cli/src/main.rs`, `mj-cli/src/api_commands.rs`, `mj-cli/src/acp.rs`; `mj --help` | CLI reference, ACP agent, README examples |
| Configuration fields and defaults | `mj-core/src/config.rs`, `mj-core/src/config/` | Configuration reference and affected task guide |
| Harness capabilities and launch policy | `mj-core/src/config/harness.rs`, `mj-core/src/harness_runtime.rs`, worker launch code | Profiles, targets, overview, security |
| Session and workspace lifecycle | `mj-controller/src/controller/`, `mj-daemon/src/daemon/`, `mj-server/src/server/api/` | Sessions, durability, workspaces, CLI and API references |
| Packaging and prerequisites | `install.sh`, `scripts/install.sh`, `npm/scripts/package-release.mjs`, Cargo manifests | Install, README, contributing guide |

Paths in that table are relative to the repository root. Treat the source as
the authority for shipped behavior; planning notes in `.agents/` may describe
unfinished work. Keep historical release notes and vendored material identified
as such. Prefer links to the relevant guide over repeating version pins and
capability lists across pages. The build checks links; it cannot verify that a
documented default or lifecycle claim matches the code.
