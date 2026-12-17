# Build a desktop-first Mjolnir client that works with either daemon

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds.

This plan is maintained in accordance with `.agents/PLANS.md` at the repository root.

## Purpose / Big Picture

Mjolnir runs long-lived coding-agent sessions across hosts, containers and subscriptions. Today a person drives it from a terminal dashboard (`mj`) or from a web viewer that was designed for phones. Neither is a competitive desktop experience. T3 Code, a very popular desktop client for coding agents, has made one layout familiar: a sidebar of projects and threads, a conversation in the centre, a diff panel on the right, a terminal drawer, and git actions in the top bar. Mjolnir's own documentation (`docs/src/content/docs/vs-t3code.mdx`) names the desktop app as the thing T3 Code does better.

After this work a person installs "Mjolnir Desktop", opens it, and sees every session on every connected daemon in one window laid out for a wide screen. They can read and steer a session, answer its questions, review its diff and its review findings side by side, watch its sub-agents as a tree, open a terminal in the session's workspace, and commit, push and open a pull request, all without a browser or a terminal. The app works unchanged whether the `mj` on the machine is the Rust build or the Go build.

## Progress

- [x] (2026-12-09) Surveyed T3 Code's architecture, the existing web viewer, the removed `mj app` shell, the daemon HTTP API in both implementations, and recorded the decisions the user made.
- [x] (2026-12-09) Milestone 0: clickable mock on fixture data; the user approved the layout ("this looks good") and asked for the real client on the same branch. The mock was then deleted in favor of the real renderer.
- [x] (2026-12-09) Renderer: desktop shell in `desktop/src/app/` over the web viewer's stores and feature components, imported from `web/src` (replaces the planned shared package, see the Decision Log).
- [x] (2026-12-09) Electron shell in `desktop/electron/`: own protocol, forwarder, local daemon discovery and sign-in, connections, menu, notifications, deep links, background updates.
- [x] (2026-12-09) Core interface on real data: inbox sidebar with sub-agent tree, conversation with composer and questions, split view, side panel (changes with a line-numbered diff, review, agents, info), command palette, status bar, every web viewer screen hosted as a page, push branch.
- [x] (2026-12-09) Tests: `npm test` (connection handling and diff parsing) and `npm run test:e2e` (the built app against a real `mj`), passing against the Rust and the Go build, and against the packaged Linux build.
- [x] (2026-12-09) Packaging: electron-builder configuration; Linux AppImage and `.deb` built and run locally. `.github/workflows/desktop.yml` checks pull requests and builds installers for a tag; `release.yml` calls it after publishing.
- [x] (2026-12-09) Documentation: `docs/src/content/docs/desktop.mdx`, README, the T3 Code comparison, and `RELEASING.md`.
- [x] (2026-12-09) First run without Mjolnir: the app offers to install it by running the project's own `install.sh` or `install.ps1` (`desktop/electron/installer.ts`). Verified from an empty home directory against the real 3.0.0 release.
- [x] (2026-12-09) `mj app` in both implementations (`mj-cli/src/app_command.rs`, `go/internal/cli/app_command.go`): opens the installed app with `MJ_BIN` set to itself, or downloads the installer, verifies its SHA-512 against the release's update manifest, and opens it. Verified on Linux for both builds against a local copy of a release.
- [x] (2026-12-10) Session actions from the sidebar: one menu (`desktop/src/app/SessionMenu.tsx`) opened by the … handle on a row, a right-click on a row, the … in a conversation's header and the `.` key, as the terminal dashboard's row menu is. It acts on the row's session without opening it and adds Dismiss notification and Ignore notifications. Driven in Chrome against the web viewer's mock daemon (`tests/e2e/web/dist-server.js`); no checked-in renderer test exists yet.
- [x] (2026-12-12) Updates while the app stays open: the app checks for its own release at launch and hourly, and offers "Restart to update" in the title bar; on the same schedule it runs the new `mj update --json` (`go/internal/cli/update_command.go`, `desktop/electron/updates.ts`) and finds the daemon again, which replaces it. Unit tests on both sides share `desktop/test/fixtures/mj-update-reports.jsonl`. Not exercised against a real release: no release carries `mj update` yet.
- [x] (2026-12-17) `mj` and the daemon move with the app: the hourly `mj update` is replaced by `mj update --to <the app's version>`, run once as the app first connects and shown on the connecting screen (`desktop/electron/updates.ts`, `beforeDaemon` in `connections.ts`).
- [ ] Not verified here: the macOS and Windows installers (no such machine in this session; the workflow builds them on a release), and Apple signing (needs the secrets named in `RELEASING.md`).
- [ ] Later: one API contract with generated types (Milestone 1 below), several daemons merged in one inbox, a terminal and commit/pull-request actions that need new routes in both daemons (Milestone 7 below).

## Surprises & Discoveries

- Observation: The API bearer token is not enough for a viewer. Read receipts, drafts and the settings routes require a signed viewer cookie, and a refused request makes the shared client sign the whole app out. The app therefore signs in as a viewer with the viewer code, and holds no API token.
  Evidence: `POST /api/v1/conversations/{id}/read` answered `401` with a valid bearer token; `viewer_client_id` in `mj-server/src/server/auth.rs` accepts only the cookie.

- Observation: `mj daemon status` is the only place the local viewer code is printed, as text, in the same form by both implementations ("web viewer <url>; viewer code <code>"). There is no JSON form. `desktop/test/connection.test.ts` pins the line captured from a real build of each.
  Evidence: `mj daemon status --json` is refused by both builds.

- Observation: A custom Electron protocol registered as standard, secure and streaming carries `fetch`, request bodies and `EventSource` streams unchanged, so the renderer can be same-origin with the forwarded daemon and the web viewer's client code needs no transport abstraction.
  Evidence: a spike delivered three server-sent events one by one through `protocol.handle` and `net.fetch`.

- Observation: A daemon restart changes both its port and its viewer code, so the app must rediscover and sign in again, and a burst of failing requests must share one attempt. The end-to-end test stops the real daemon under the running app and waits for it to reconnect.

- Observation: An unfiltered `GET /sessions/{id}/diff?json=true` returns the file list and a summary, not the patch; the patch comes only for named paths.

- Observation: npm in this environment refuses dependency install scripts unless `package.json` lists them under `allowScripts`; Electron and esbuild both need theirs.

- Observation: Current Chromium returns a promise from `Element.scrollIntoView()`. A React effect written as an arrow with an expression body therefore returns that promise, and React fails with "destroy is not a function" when the component unmounts. Effects in `desktop/` that scroll use a block body.
  Evidence: closing the mock's terminal drawer blanked the window until `TerminalDrawer` in `desktop/src/components/Chrome.tsx` was changed.

- Observation: Mjolnir already shipped a native desktop shell and removed it. `mj app` (crate `mj-desktop`) opened the phone-oriented viewer in a system webview using the WRY library. It needed a loopback TLS proxy, a cookie bootstrap through a hidden `mj desktop-bootstrap` command, a WRY patch on macOS (issue #736), and a GTK fix on Linux (commit `8f0469ffd`). It was removed in commit `27f342f46` on 2026-11-12.
  Evidence: `git show 27f342f46 --stat`; `.agents/plans/separate-desktop-executable.md`.

- Observation: The lesson from that shell is that a window around the phone layout is not a desktop product. Issue #976 ("Use desktop space better in the web viewer") was closed as wontfix and the viewer is still a single column.

- Observation: T3 Code does not stretch one interface across form factors. Its repository has a desktop and browser application, a separate mobile application, and shared packages for wire contracts and client state. The desktop application is Electron, packaged with electron-builder and updated with electron-updater.
  Evidence: the `pingdotgg/t3code` repository layout (`apps/web`, `apps/desktop`, `apps/mobile`, `packages/contracts`, `packages/client-runtime`), read 2026-12-09.

- Observation: Both daemons already serve the same HTTP API. The Go server in `go/internal/server` is a port of `mj-server/src/server`, and embeds the same pre-built web application.
  Evidence: `go/internal/server/server_assets.go` comments; matching route files such as `server_api_sessions.go` and `mj-server/src/server/api/sessions.rs`.

- Observation: The wire types are hand-copied three times. `web/src/api/types.ts` says it "was read from the Rust serde definitions"; `go/internal/server/server_api_types.go` mirrors them again.

## Decision Log

- Decision: Build a new desktop-first frontend in `desktop/`. Do not adapt the views in `web/`.
  Rationale: The phone layout is good for phones and is not a competitive desktop experience. A responsive retrofit optimizes for implementation speed, not for the product.
  Date/Author: 2026-12-09 / user.

- Decision: Use the layout T3 Code made familiar as the base, and organize it around what Mjolnir has that T3 Code lacks: attention across a fleet, sub-agents, code review, several hosts, and quotas.
  Rationale: People already know the layout; Mjolnir's reasons to exist only show at fleet scale.
  Date/Author: 2026-12-09 / user and Claude.

- Decision: The shell is Electron. Tauri is rejected.
  Rationale: The Rust implementation is being replaced by the Go port, so the client must not add a Rust component. Electron also gives one rendering engine on every platform and avoids the system-webview defects the removed shell had. The cost is a download of roughly 100 MB and a Node release pipeline.
  Date/Author: 2026-12-09 / user and Claude.

- Decision: The client depends only on the daemon's documented HTTP API and event streams. It links no Mjolnir code and bundles no daemon.
  Rationale: It must work with the Rust daemon or the Go daemon, and nobody knows how long both will exist.
  Date/Author: 2026-12-09 / user.

- Decision: New daemon endpoints that the desktop client needs are implemented in both the Rust and the Go daemon.
  Rationale: The user said "both for now is fine". Revisit if the Rust daemon is retired before Milestone 7.
  Date/Author: 2026-12-09 / user.

- Decision: The renderer never holds a daemon credential. Electron's main process owns connections and forwards requests.
  Rationale: The daemon's content security policy and cookie rules assume a same-origin page. A bundled interface talking to several daemons would otherwise need cross-origin rules added to both daemons. Forwarding in the main process needs no daemon change and keeps tokens out of page scripts.
  Date/Author: 2026-12-09 / Claude.

- Decision: Reuse the web viewer's data layer and feature components by importing them from `web/src` through the `@/` alias, with no move into a shared package and no change to `web/`.
  Rationale: The viewer's stores and components (about 17,000 lines) already implement the daemon's snapshot, event stream, transcript, composer, questions, lifecycle and settings correctly. Moving them would change the web build output checked into both daemons for no behavior gain. The desktop-specific part is the shell, which is new. The desktop typecheck covers the shared sources, and `desktop.yml` runs on changes under `web/src`.
  Date/Author: 2026-12-09 / Claude.

- Decision: The app signs in as a viewer (viewer code, session cookie held in the main process). It does not use the API token. This supersedes "send a request to a named connection" with a bearer token.
  Rationale: See the first observation above. It also makes a remote daemon need only its address and the six-digit code.
  Date/Author: 2026-12-09 / Claude.

- Decision: The main process serves the renderer from `mj://app/` and forwards `/api` and `/auth` on that same origin. This supersedes the `Bridge.request`/`subscribe` interface below.
  Rationale: Same-origin forwarding lets the shared client run unchanged, and still keeps addresses and cookies out of the renderer.
  Date/Author: 2026-12-09 / Claude.

- Decision: One daemon per window in this version; a connections dialog switches between the local daemon and added remote ones. Merging several daemons into one inbox is deferred.
  Rationale: The viewer's stores are one-daemon singletons, and one daemon already spans every target (local, container, SSH, EC2), which is the common "many hosts" case.
  Date/Author: 2026-12-09 / Claude.

- Decision: Ship without a terminal drawer and without commit or pull-request buttons; ship "Push branch" (the existing export route) and `!command` in the composer.
  Rationale: The mock's terminal and git buttons need routes neither daemon has. Shipping controls that do nothing would be worse than their absence; the documentation lists them as not built yet.
  Date/Author: 2026-12-09 / Claude.

- Decision: Installers take their version from the release tag, are built by `desktop.yml` after the release is published, and never block it.
  Rationale: Follows the Go build's rule that a secondary artifact cannot fail a release, and avoids another per-release version edit.
  Date/Author: 2026-12-09 / Claude.

- Decision: Two ways in, as the user chose: the app installs Mjolnir when it is missing, and `mj app` fetches and opens the app. The installer is not bundled with `mj` and `mj` is not bundled in the installer.
  Rationale: Bundling ties the app to one build of one implementation and adds about 100 MB per platform. Each side already has an installer; each now knows how to call the other's.
  Date/Author: 2026-12-09 / user.

- Decision: The product is named "Mjolnir Desktop".
  Rationale: A per-user Windows install of "Mjolnir" would use `%LOCALAPPDATA%\Programs\Mjolnir`, the parent of the folder `install.ps1` puts `mj` in, and uninstalling the app would remove `mj`.
  Date/Author: 2026-12-09 / Claude.

- Decision: The app updates `mj` by running `mj update`, a new non-interactive command, and does not run the installer for an `mj` that has it.
  Rationale: `mj` already knows how it was installed (release archive, npm, Homebrew, npx) and how to upgrade each; the installer knows only the release archive and would leave a second copy beside an npm or Homebrew install. The command restarts nothing, and the app's next `mj daemon endpoint` replaces the daemon, the path every other client uses.
  Date/Author: 2026-12-12 / Claude.

- Decision: An `mj` from before `mj update` (exit status 2) is replaced by the installer only when it sits in the installer's own directory and `MJ_BIN` is unset, once per run of the app; otherwise the person is told to open `mj` in a terminal once.
  Rationale: Every desktop-only install so far was made by the app's Install button, which is that directory, so those installs reach `mj update` unattended. Anywhere else the installer would write a second copy that the app or the person's shell may not pick up.
  Date/Author: 2026-12-12 / Claude.

- Decision: The update of `mj` runs after the first connection, not before it, and a failure is a toast said once per distinct message.
  Rationale: The window must not wait on a network check to show sessions. The daemon is replaced by the handoff the app already follows without a reload. A check that fails the same way every hour would otherwise repeat itself.
  Date/Author: 2026-12-12 / Claude.

- Decision: `mj` and the daemon on this computer move with the app and only with it. The app brings an older `mj` to the app's own release (`mj update --to <version>`, new) once per run, before it first asks for the daemon, and shows it as a step of connecting. The hourly `mj update` is gone, and the installer the app runs is pinned to the app's release. An `mj` newer than the app is never replaced. This supersedes the three decisions of 2026-12-12 where they say `mj` follows the latest release, is updated on the app's hourly schedule, or is updated after the first connection.
  Rationale: The user found a daemon that replaces itself in the background, on a timer and to a release the app is not from, a horrible experience. The person chooses when things change by updating the app. Doing it only inside the first connection leaves no path that can replace the daemon under an open window, and the wait for a download is spent on a screen that says what it is waiting for.
  Date/Author: 2026-12-17 / user.

## Outcomes & Retrospective

2026-12-09: A working desktop client exists. A person with `mj` installed opens the app, which starts the daemon, signs in, and shows every session in a desktop layout; they can read and steer sessions, answer questions, start sessions, review diffs and sub-agents, push a branch, and use every screen the web viewer has. It passes its end-to-end test against the Rust and the Go daemon. What the original purpose named and this does not yet do: a terminal, commit and pull-request buttons, and several daemons in one inbox. The largest lesson was that the right amount of new code was the shell only: reusing the viewer's data layer turned weeks of reimplementation into a layout problem, and the daemon's viewer-session rule decided the authentication design.

## Context and Orientation

A "daemon" is the long-running `mj daemon-run` process that owns the database and session records. A "worker" is the per-session process that runs the agent. A "target" is where a session runs: the local machine, a container, or a remote host. The daemon serves an HTTP API under `/api/v1`, documented in `docs/src/content/docs/api-reference.md`. `mj api-info --json` prints the base URL and contract version; `mj api-token` prints a bearer token. Every response carries the header `Mj-Api-Version: 1`. Live updates arrive as server-sent events (a long-lived HTTP response that delivers one event per message) on `/api/v1/events` and `/api/v1/viewer/events`. By default the listener is loopback only; the `[phone]` section of `config.toml` can expose it over Tailscale or a chosen address with TLS.

The Rust server lives in `mj-server/src/server/` with routes in `mj-server/src/server/api/`. The Go server lives in `go/internal/server/`. Work under `go/` is allowed only when explicitly instructed; this plan's Milestones 1 and 7 are that instruction for the files they name.

The existing web application lives in `web/`. It uses React 19, Vite, Zustand (a small state library) and Tailwind. Its data layer is `web/src/api/client.ts` (HTTP), `web/src/api/events.ts` (event stream with resume cursor), `web/src/api/types.ts` (wire types) and `web/src/stores/`. Its views are under `web/src/features/` and are phone-first. Its built output is checked in at `mj-server/src/web/dist` and embedded by both daemons. Browser tests live in `tests/e2e/web/`.

Session attention is a value the daemon computes for each session: `needs_input`, `important`, `unread`, `failed`, `unreachable`, `working` or `idle` (`SessionAttention` in `web/src/api/types.ts`). The rules behind it are in `.agents/docs/jev.md`. The client must display this value and never recompute it.

## Plan of Work

The milestones below are the original plan. The Progress and Decision Log sections say which were done as written, which were replaced, and which remain.

### Milestone 0: product mock

The goal is to settle the product before the architecture. Create `desktop/` as a Vite and React application that runs in a browser with no daemon, fed by fixture data that describes a realistic fleet: about twenty sessions on three hosts, some waiting on the person, one with a failed review, one parent with four sub-agents. Build the main window only as far as it can be clicked through.

The window has a left sidebar that is an inbox, ordered by attention and grouped by project with the host shown on each row, with sub-agents nested under their parent. The centre is the conversation with a composer that carries model, effort and mode. A right panel toggles between the diff and the review findings and can show both. A bottom drawer holds a terminal placeholder. The top bar holds the session title, target, git state and the commit, push and pull-request actions. A status bar shows the connected daemons and quota state. The centre can split to show two sessions. A command palette reaches every action from the keyboard.

Acceptance is the user's approval of the layout, recorded in the Decision Log with any changes. Nothing later starts before that.

### Milestone 1: one API contract

Write the `/api/v1` contract once as an OpenAPI document at `api/openapi.yaml`, starting with the routes the web viewer and the mock need. Generate `types.ts` from it. Add a contract test that starts each daemon in an isolated instance, calls each documented route, and validates the responses against the schema. Run it against the Rust build in `ci.yml` and the Go build in `go.yml`. This is an integration test in the sense of `AGENTS.md`: two sides that change independently must agree.

Acceptance: the contract test passes against both daemons, and deliberately renaming one field in either server makes it fail.

### Milestone 2: shared client package

Move `web/src/api/` and the stores that hold server state into `packages/client/`, consumed by `web/` and `desktop/` through a Vite alias and a TypeScript path. Give the HTTP and event functions an injected transport so a browser uses `fetch` with the viewer cookie and the desktop renderer uses the bridge from Milestone 3. This is a refactor of `web/`: its behavior must not change, its tests in `web/` and `tests/e2e/web/` must pass unmodified, and the rebuilt `mj-server/src/web/dist` is committed.

### Milestone 3: Electron shell

Add `desktop/electron/` with a main process and a preload script. The main process finds `mj` on the machine, runs `mj api-info --json` and `mj api-token` through one subprocess helper that drains output concurrently, and so learns the base URL and token without knowing which implementation it is talking to. If the daemon is not running, running `mj` commands starts it, as they do for any client. The main process exposes a narrow bridge to the renderer: send a request to a named connection, and subscribe to an event stream on a named connection. Requests and streams run in the main process and never block the window. Connection loss is reported in the status bar and recovered when the daemon answers again; a `503` with `x-mj-upgrade: pending` is retried with the same body, as `web/src/api/client.ts` does today. A response whose `Mj-Api-Version` names another major version is refused with a message that says which side to update.

Acceptance: with a Rust daemon in an isolated instance, the window lists that instance's sessions and updates live; stopping it and starting a Go daemon on the same store shows the same sessions without restarting the app.

### Milestone 4: core desktop interface

Replace the mock's fixtures with the shared client. Implement the inbox sidebar, the conversation with virtualized transcript rendering, the composer with drafts and queued prompts, question and permission cards, session creation, and the lifecycle actions (suspend, resume, move, restart, destroy). Reuse rendering logic from `web/src/features/conversation/` where it is layout-independent, by moving it into `packages/client/` or a sibling `packages/transcript-ui/`, never by importing from `web/`.

### Milestone 5: diff, review, sub-agents, splits

Add the right panel using `/sessions/{id}/diff`, `/sessions/{id}/git-status` and `/sessions/{id}/reviews`, the sub-agent tree using the sub-agent routes and `/sessions/{id}/usage/tree`, and split views. Persist window layout locally in the app's own settings; it is not daemon state.

### Milestone 6: several daemons

Add a connections screen. A connection is a base URL and a token, either discovered from the local `mj` or entered for a remote daemon that is reachable over Tailscale or a configured address. The inbox merges sessions from every connection, each row showing its host. Each connection has its own event stream and its own failure state; one unreachable daemon never blocks the others.

### Milestone 7: terminal and git actions in both daemons

Before designing, read what the worker already offers for running a process in a session's target; this survey did not establish it. Then add, in both `mj-server` and `go/internal/server`, a route that opens an interactive terminal in the session's workspace and routes for commit, push and pull-request creation, add them to `api/openapi.yaml`, and extend the contract test. The terminal stream must be driven in tests with more than 64 KB of data. These are daemon-owned operations and must follow the handoff admission rules in `AGENTS.md`.

### Milestone 8: packaging and release

Package with electron-builder for macOS, Windows and Linux, sign and notarize, and update with electron-updater from GitHub release assets. The desktop version follows the workspace release version. macOS builds must fit the organization's limit of five concurrent Mac runners, so build both Mac architectures in one job. A desktop packaging failure must not block the `mj` release.

## Concrete Steps

From the repository root, with Node 24 and a built `mj` (either implementation):

    cd desktop
    npm ci
    npm run typecheck
    npm test
    MJ_BIN=/path/to/mj xvfb-run -a npm run test:e2e     (omit xvfb-run on macOS and Windows)
    npm start                                           (runs the app against the local daemon)
    npm run package                                     (installers under desktop/release/)

To develop the renderer in a browser: start a daemon, run `MJ_API_URL=http://127.0.0.1:<port> npm run dev` with the address `mj api-info` prints (without `/api/v1`), open the printed URL, and sign in with the viewer code from `mj daemon status`.

Expected: `npm test` reports 9 passing; the end-to-end test prints one passing test, "the app signs in to the local daemon and follows it across a restart".

## Validation and Acceptance

Each milestone states its own acceptance above. The plan as a whole is accepted when a person on a machine with only the Go `mj` installed, and separately with only the Rust `mj` installed, installs the packaged app, opens it, starts a session, answers a question it asks, reads its diff beside its review findings, and pushes the result, without opening a browser or a terminal. All daemon tests use an isolated `--instance` with `MJ_CONFIG_DIR`, `MJ_DATA_DIR` and `MJ_SESSION_ID` unset on the command.

## Idempotence and Recovery

Milestones 0 through 6 add files and one behavior-preserving move in `web/`; each can be reverted by reverting its commits. Milestone 7 adds routes and no schema migration is expected; if one becomes necessary it is classified as compatible or breaking as `AGENTS.md` requires. The app stores only window layout and its connection list; deleting its settings directory returns it to first launch.

## Artifacts and Notes

The stable API a client starts from:

    $ mj api-info
    base url   http://127.0.0.1:3765/api/v1
    version    Mjolnir API 1

    $ curl -sS -H "Authorization: Bearer $(mj api-token)" http://127.0.0.1:3765/api/v1/sessions

## Interfaces and Dependencies

Electron for the shell, electron-builder and electron-updater for packaging and updates, React 19, Vite, Zustand and Tailwind to match `web/`. The diff viewer, the virtualized list and the terminal renderer are chosen in the milestones that need them, by a small spike each, and recorded in the Decision Log.

The bridge the preload script exposes to the renderer, in `desktop/electron/bridge.ts`:

    interface Bridge {
      connections(): Promise<ConnectionInfo[]>;
      request(connection: string, init: { method: string; path: string; body?: string }): Promise<{ status: number; headers: Record<string, string>; body: string }>;
      subscribe(connection: string, path: string, onEvent: (event: { id: string; data: string }) => void): () => void;
    }

The transport the shared client accepts, in `packages/client/transport.ts`, has the same `request` and `subscribe` shape without the connection name, so `web/` supplies a `fetch` and `EventSource` implementation and `desktop/` supplies one bound to a connection.
