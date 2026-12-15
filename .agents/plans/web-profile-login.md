# Connect agent profiles from the Web UI and Desktop

This ExecPlan is a living document maintained under `.agents/PLANS.md`.

## Purpose / Big Picture

The desktop app and the Web UI share a Settings screen, but Settings › Agent
Profiles currently only edits profile values. It tells people to use `mj` in a
terminal to sign in, detect profiles, or set up a managed agent. Someone who
only has the desktop app therefore cannot connect an agent without dropping
down to the terminal dashboard.

After this change, the Agent Profiles pages in both surfaces can:

- show each saved profile's sign-in status;
- run **Detect profiles** against the daemon and add what it finds to the draft;
- run **Set up managed**, create a collision-free managed profile, save it
  (with a key-only agent's API key stored in `secrets.toml`), and open its
  sign-in flow; and
- run **Sign in** for a saved, enabled, unchanged profile in a terminal modal
  drawn by xterm.js, streaming the daemon's existing login terminal to the
  browser and forwarding keyboard input and resizes back.

The daemon remains the owner of every decision: pages/actions come from the
shared settings model, profile discovery and login terminals come from the
daemon backend, and profile creation moves into the shared client settings
model used by both the terminal and the web.

## Progress

- [x] Traced the existing TUI sign-in, detected profiles, status probe, and
  managed setup flows and the daemon's login terminal stream.
- [x] Planned the cookie-only settings routes, shared helpers, web/desktop
  terminal document, and UI flows.
- [x] Implement shared profile helpers and web settings routes/actions.
- [x] Build the login terminal document and Settings dialogues in the web/desktop
  shared frontend.
- [x] Add tests, catalogs, docs, rebuild embedded web assets, validate.

Validation: focused Go tests pass for `client`, `server` (including new profile
detection, disabled Sign in, managed save with secret scrubbing, cookie-only
login terminal streaming/input, and embedded login-terminal page tests), and
`tui`; web typecheck, l10n check, unit suites and embedded dist checks pass;
desktop typecheck, build and unit tests pass; `go vet` (Linux, macOS, Windows)
and `golangci-lint` on the changed packages report no issues; both l10n
catalog checks pass.

## Decisions

- Decision: keep browser profile operations on the signed-in viewer's
  `/api/v1/settings` surface (`requireSession`), never the bearer-token API.
  The login terminal, input, statuses, detection, and managed setup routes all
  reuse daemon backend methods already used by the terminal dashboard, so an
  agent API token cannot open a login terminal or change profiles.
- Decision: move managed profile creation and the harness list/descriptions into
  `go/internal/client` so the terminal and web daemon call one implementation.
- Decision: save a managed profile through one atomic route
  (`POST /api/v1/settings/profiles/managed`) that adds the profile to the
  browser's draft, writes any new API key to `secrets.toml`, runs the normal
  save/merge validation, and returns the saved document plus `profile_id` and
  `sign_in`. This mirrors the terminal's save-then-login handoff.
- Decision: draw the interactive login terminal in a separate HTML document
  (`/login-terminal.html`) framed by a modal, because xterm.js writes inline
  styles and the viewer's main document keeps its strict CSP. The main viewer
  gains `frame-src 'self'`, and the terminal document alone allows inline
  styles.
- Decision: render sign-in status labels in the browser and reuse the daemon's
  login status probe asynchronously, refreshing it after saves and sign-ins.

## Plan of Work

1. `go/internal/client/settings_profiles.go`: shared managed harness list and
   descriptions, `AddManagedProfile`, and `ObviousNoInteractiveLogin`. Update
   the TUI to call them. Extend `RenderPage` and `SettingsPage` with profile
   actions and managed setup choices; remove the terminal-only notices.
2. `go/internal/server/server_settings.go` and `server_api_routes.go`:
   `profiles.detect`, `profiles.login`, `profiles.managed` actions; profile
   login terminal/status cookie-only routes; atomic managed profile save with
   secret write and scrub; disabled reasons for Sign in.
3. Web/desktop: xterm login-terminal document and CSP; web Settings dialogues
   and API client/types; desktop build entry and relaxed CSP for the login
   terminal document; translations and embedded web bundle.
4. Tests: Go client/server integration tests for detection, disabled Sign in,
   cookie-only auth, streaming login, and managed save with key/secret; web
   Vitest tests for the profile actions/dialogues/statuses; update goldens;
   typechecks/builds.

## Validation and Acceptance

- In both web and desktop, Settings › Agent Profiles offers Detect profiles,
  Set up managed, and per-profile Sign in with status labels; sign-in streams
  terminal output and input through the browser; managed setup saves and opens
  sign-in (or saves a key-only agent); Detect profiles adds found profiles to
  the draft without saving.
- API tokens and loopback credentials cannot reach the new settings profile
  routes; only a signed-in viewer cookie can.
- No literal environment values or managed API keys appear in error messages
  returned to the browser.

## Outcomes & Retrospective

Desktop and Web Settings › Agent Profiles now show saved-profile sign-in
status, run Detect profiles, offer managed agent setup (including key-only
agents' `secrets.toml` keys), and run Sign in in an xterm.js terminal frame
whose output and input stream through the daemon's existing login terminal.
The new routes stay on the signed-in viewer cookie surface and refuse API and
loopback tokens. Managed profile creation and harness descriptions live in the
shared client settings model, so the terminal and browser use one implementation.
The embedded web bundle and translation catalogs are updated, and the Golden
settings exchange records the new Sign in action instead of the old terminal
notice.
