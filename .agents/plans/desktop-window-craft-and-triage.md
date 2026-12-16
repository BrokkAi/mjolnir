# Desktop Window Craft, Resilience, Tray, Global Hotkeys, and Actionable Notifications

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. This plan follows `.agents/PLANS.md` from the repository root.

## Purpose / Big Picture

Mjolnir's Electron desktop app (`desktop/`) currently opens at a fixed 1500x950 window on every launch, loses zoom level on restart, lacks a native right-click context menu despite enabling spellcheck, has no renderer crash recovery or system wake reconnect hook, double-stacks an OS window frame over the custom titlebar on Windows and Linux, and has no system tray, global summon/dictation hotkeys, Windows taskbar badge, or actionable/connection-scoped OS notifications.

After completing this plan, desktop users will get two cohesive upgrades delivered as separate reviewed milestones:

1. **Milestone 1 (Window craft, resilience, and syntax highlighting):** Mjolnir Desktop remembers its window bounds, display placement, maximized state, zoom level, and resolved light/dark theme across restarts without ever restoring off-screen onto a disconnected monitor. Windows and Linux get a single clean titlebar via Electron's `titleBarOverlay` with CSS Window Controls Overlay safe-area insets. Right-clicking editable text, links, images, or selections opens a localized native context menu with spellcheck suggestions and "Add to dictionary" without interfering with the sidebar's custom session menu. Renderer crashes automatically recover within a bounded rolling budget and fall back to an explicit Reload/Quit prompt instead of leaving a dead blank window. Waking from sleep reconnects the dashboard event stream. The Changes panel highlights supported languages in a worker.

2. **Milestone 2 (System tray, global hotkeys, actionable connection-scoped notifications, and Windows taskbar overlay badge — also fixing #2138):** Mjolnir Desktop gains a configurable system tray / menubar icon (monochrome template hammer + live count title on macOS, localized tooltip and quick-jump menu on all platforms, optional minimize-to-tray on Windows when a tray is active), global hotkeys to summon Priority and trigger dictation from any app with honest live registration status, a Windows taskbar overlay badge generated via renderer canvas to match macOS/Linux Dock badges, and connection-scoped actionable OS notifications (accept recommended decision option, inline reply on macOS/Windows, dismiss when allowed, mute session, optional sound, optional unfocused-session notifications while the window is focused, and cross-daemon click confirmation that resolves #2138). All desktop-local preferences are persisted in Electron `userData` (`desktop-prefs.json`) and surfaced in a desktop-only card at the top of Settings without changing daemon configuration. The renderer and browser share the pending decision submission logic.

## Progress

- [x] Reproduced the second tray review findings in Electron. With reload held, the outgoing page sent a settings change to the newly selected daemon. One Mute action also retried repeatedly during an upgrade. Every daemon request now captures its page identity before waiting for input or daemon discovery. Native notification actions report a refusal so the user can check the latest alert before trying again. A hidden window keeps the latest notification delivery error until it regains focus.

- [x] The first tray review identified three missing error paths. A failed disk save now leaves the selected daemon active and finishes loading it. Native notification failures reach the desktop error display. An AFK request that fails after unlock reports the failure unless the result is obsolete. Validation passed all 68 desktop and 545 web tests.

- [x] At the twenty-first review check-in the owner split terminal wake recovery out of both milestones. Keep dashboard reconnection on wake and the daemon readiness probe. Track stalled terminals, interrupted upgrade refusals and input delivery in [#2155](https://github.com/BrokkAi/mjolnir/issues/2155) alongside [#2146](https://github.com/BrokkAi/mjolnir/issues/2146).

- [x] At the eighteenth review check-in the owner chose to ship crash recovery without a hang prompt. Removed hang detection and its dialog in both milestones. A renderer that stays alive but stops responding may require quitting and reopening the app. Follow-up [#2151](https://github.com/BrokkAi/mjolnir/issues/2151) covers keeping recovery available after Wait.

- [x] At the fifteenth review check-in, the owner moved lock-to-AFK, shared presence changes and desktop preferences into Milestone 2. The earlier presence entries below describe development history. Only window recovery, wake and diff highlighting ship in Milestone 1.
- [x] After a marked upgrade refusal, an Electron test held the readiness probe during a switch from daemon A to B. Before the fix a stale manual AFK write reached B. With one identity per renderer document only a fresh manual request reached B. Tests also cover one error on the second lock after an uncertain first write, with no replay.
- [x] Keep the HEAD probe in the shared client for both milestones. Electron serves its own HTML on GET, which would make the app look ready before the daemon accepted requests.

- [x] (2026-12-14 20:24Z) Diagnosed, fixed, reviewed cleanly, and pushed flaky proxy retry bug #2047 (`75c57dc24`).
- [x] (2026-12-14 20:39Z) Completed read-only reconnaissance for Milestone 1 (`window-craft`, `powerMonitor`, daemon AFK contract) and Milestone 2 (Electron 45 `Tray`, `globalShortcut`, `Notification`, `setOverlayIcon`, #2138 scoping, icons, preferences).
- [x] (2026-12-14 20:42Z) Authored ExecPlan and claimed #2138.
- [x] (2026-12-14 20:50Z) Milestone 1 implemented and focused checks and builds passed. The full web suite and Electron smoke checks passed during review.
- [x] Prepared the tray, template icons, global shortcuts, Windows overlay badge, connection-scoped notifications, Settings controls and translations. Verified the integrated features in a separate Electron build.
- [x] Milestone 1 passed review and shipped to master at `f1ec75046`. Electron under Xvfb recovered the Settings route after a renderer crash, reconnected the dashboard stream on wake and highlighted a Go diff in both themes.
- [x] Resolved the three #2156 review findings before merging the tray branch: the Windows Minimize-to-tray checkbox reads the saved preference offline and returns to it after a failed save; tray actions are validated against the current report and page identity so count changes keep valid clicks while removed targets and stale connections are refused; decision alert controls and their change detection share one rule, so resuming a suspended decision updates its alert once and review check-ins never offer Dismiss.

- [x] The owner chose one rule owner for Priority, the tray and OS alerts: preferences are read from the saved settings, tray clicks check the current report and document identity, and alert controls plus change detection derive from the same decision rules the card enforces.
- [x] Finished #2155 terminal wake recovery. Wake retires the active attachment (including a stalled first open), reattaches immediately by terminal id and output offset, and ignores a stale response or partial error body from the retired attempt. The shared client marks an explicit upgrade refusal; wake requeues those bytes ahead of already queued input so a large paste arrives once and in order with no warning. A lost acknowledgement or bare failure discards typeahead with one warning and preserves fresh typing; a stalled resize preserves queued typing. Terminal input is non-replayable in the desktop proxy, and the worker serialized-ensure lookup has its own concurrency test.
- [x] Fixed #2146 transport-level terminal input duplication. Each terminal document sends a random viewer attachment id and a monotonically increasing byte-write sequence on the session-terminal input headers; the daemon passes both through with inputs (protocol 123, stripped for older workers), and the worker records the highest applied sequence per attachment under its write lock, answering a retried write with success without touching the pty. Explicit refusals before the write are not recorded, so a later retry applies; a new attachment token has its own sequence; concurrent transport retries apply once. Malformed identities are refused by the server, legacy callers without headers stay accepted, and the Electron remote-connection test verifies the headers cross the proxy.

- [x] Integrated the second milestone with the published window changes. The isolated candidate passed desktop typechecking, localization and 65 desktop tests. Native activation is tied to the original document and connection, and desktop presence uses the same identity on every attempt.

- [x] Addressed window review findings. Native controls share the Window Controls Overlay insets across platforms. Restored windows fit the display with greatest overlap. Desktop streaming stays active in the background. The signed-in renderer sends lock AFK through the same presence action as its manual control. The proxy checks the lock and selected connection on each attempt.
- [x] Added syntax highlighting to the desktop Changes panel. A worker tokenizes each visible hunk's old and new sides independently using lowlight. The renderer paints plain text immediately, then applies token colors with React spans. Unknown file types keep their plain text.
- [x] At the third review check-in, the owner selected recovery fixes and syntax highlighting together. The stream now keeps a fresh snapshot requirement until a snapshot succeeds. Renderer recovery uses the active page. Scoped actions retry only on explicit refusal.
- [x] Shared the viewer's upgrade wait with lock-to-AFK. A marked 503 allows another attempt after a read-only readiness probe. Switching connections invalidates the pending request even if the user switches back.

- [x] At the sixth review check-in the owner chose one Mac window that hides on Close or ⌘W and quits on ⌘Q. The Dock, a second launch or a deep link restores the same window. Hidden windows keep their feed and drafts in memory. Startup, crash recovery and signed-out windows skip screen locks.
- [x] Replaced per-file worker listeners with one listener and a map of pending visible files. A 1,000-request test covers cancellation, duplicate results and late replies.

- [x] End unaccepted lock requests on unlock.
- [x] Integrate system attention, global shortcuts, Windows badges and actionable notifications with the desktop settings. The renderer posts a single attention report to update badges and tray items. Native clicks retain the originating connection. Mutations require the original renderer and a current daemon feed.

- [x] At the ninth check-in, the owner chose immediate cancellation in shared presence. The latest request supersedes any queued return, even if a cancelled lock request has yet to settle. The desktop checks sign-in and leaves pending or confirmed presence to the shared control.
- [x] Upgrade waits belong to the current sign-in. Recovery stays enabled when the installer returns without quitting.

- [x] Automatic AFK waits for a daemon acknowledgement or a new Away snapshot before offering “I’m back”. Manual AFK keeps immediate feedback. Unlock never infers that the daemon refused a request because the reply was cancelled.

- [x] Both manual and automatic presence changes use the existing dashboard PUT. Its response follows persistence. An explicit manual choice survives cancellation of a matching lock request.

- [x] At the twelfth check-in, the owner chose to finish a dispatched presence write before applying a newer choice. This refines the earlier cancellation rule. Unlock cancels unsent retries immediately, including the wait after an explicit upgrade refusal. A dispatched request stays pending for its response.

- [x] The pending write chooses the latest valid presence request once. An intervening lock that ends while waiting leaves the queued manual choice intact. A lock that remains active can still take effect after a manual request fails.

## Surprises & Discoveries

The daemon keeps admitted writes alive after the caller disconnects. In the Electron reproduction two lock writes arrived 21 ms apart while the first response was held. Waiting for the first write prevents a late Away change from overtaking an explicit return.

The generic actions endpoint can acknowledge a presence change before it writes the new state. The dashboard route waits for the same serialized write the terminal uses. This keeps explicit returns ordered and reports persistence errors without changing the daemon protocol.

On Electron the renderer's upgrade readiness probe sometimes received the desktop shell. An isolated daemon test recorded repeated refused actions without a single probe reaching the daemon. The client now uses `HEAD /` for readiness and the desktop routes that method to the daemon. Normal page loads still use `GET /`.

- Observation: `operator_away` on the daemon is durable global state with a monotonic `operator_away_revision` counter, not a per-window or compare-and-set value (`go/internal/daemon/daemon_snapshot.go:522-579`, `go/internal/server/server_actions.go:381-385`). Electron 45 emits `powerMonitor` `lock-screen`/`unlock-screen` only on macOS and Windows, not Linux.
  Evidence: Calling `setOperatorAway(false)` unconditionally on unlock would cancel AFK initiated manually before locking or from a phone/CLI while locked. Setting AFK on `lock-screen` (opt-in, only when not already AFK) and letting the user dismiss `AwayScreen` with Enter/Esc on unlock is both structurally race-free and preserves the "Waiting for you" return summary.
- Observation: `app.setBadgeCount` in Electron 45 is `@platform linux,darwin` (`desktop/node_modules/electron/electron.d.ts:1871`), so Windows currently receives no taskbar badge at all. `nativeImage.createFromBuffer` does not decode SVG.
  Evidence: Renderer Canvas2D drawing a 64x64 PNG dataURL validated in main (`<= 16384` bytes, `data:image/png;base64,...`) and applied via `BrowserWindow.setOverlayIcon` is the cleanest zero-dependency path, matching `t3code`'s `notificationBadge.ts`.
- Observation: `desktop/build/` ships only `build/icon.png` (1024x1024 color RGBA) in `desktop/package.json` `build.files`. Full-color PNGs render as solid black blobs when passed to macOS `nativeImage.setTemplateImage(true)`.
  Evidence: Dedicated monochrome alpha-only `build/trayTemplate.png` (18x18) and `build/trayTemplate@2x.png` (36x36) and the existing `build/icons/32x32.png` must be listed in `desktop/package.json` `build.files`.
- Observation: `runCommand('dictate')` in `desktop/src/app/App.tsx:69-74` silently does nothing when no live session is focused (for instance on Priority/Settings or on a suspended session whose `Composer` is not mounted).
  Evidence: `useDictation` attaches its `DICTATE_EVENT` listener only inside a mounted live `Composer`. Global dictation must show/focus the window and display a clear toast when no live session is focused.
- Observation: In `desktop/src/app/App.tsx:399`, `LoginView` currently has no top drag region; once Windows/Linux use `titleBarStyle: 'hidden'` + `titleBarOverlay`, the signed-out screen needs an explicit `.drag-region` top strip so the window remains draggable.

A notification can outlive a renderer or daemon selection. Native callbacks keep the connection and renderer identity from creation. The desktop proxy checks the identity again after asynchronous discovery and strips the local header before forwarding. Only navigation offers a switch to a different daemon.

## Decision Log

- Decision: Identify a session-terminal byte write by `(viewer attachment, sequence)` from the terminal document to the worker rather than replacing `net.fetch` in the Electron proxy. The viewer document keeps its random attachment id across wake reattaches, starts at sequence 1 for its first byte write, and increments per logical write; the worker owns dedup state for the live shell so it survives daemon replacement. The daemon only validates and forwards the optional headers, and the relay envelope strips the new protocol-123 fields for older workers.
- Decision: Mark an explicit upgrade refusal in the shared `rawFetch` attempt state (`ApiAttemptState.refused`) while waiting for the readiness probe, and clear it before every actual attempt. Terminal wake requeues a refused byte write ahead of its queued tail; any possibly delivered write (lost acknowledgement, bare failure, or a refused retry cut short) discards the typeahead with one warning while fresh typing after the warning continues in a new queue. The desktop proxy classifies terminal input as non-replayable beside presence and notification actions.
- Decision: Split persistence into two main-owned JSON files under `app.getPath('userData')`: `window-state.json` (ephemeral geometry/zoom/resolved-theme owned by `desktop/electron/windowState.ts`) and `desktop-prefs.json` (user-facing desktop toggles owned by `desktop/electron/prefs.ts`), keeping `connections.json` and `mj-language` untouched.
  Rationale: Geometry updates frequently on resize/move with a debounced write and asynchronous close flush, whereas user preferences change rarely and are mirrored to both the renderer Settings card and tray menu. Keeping them out of daemon `config.toml` avoids syncing desktop-only settings to phones or breaking older installed daemons.
  Date/Author: 2026-12-14 / Antigravity
- Decision: Host the Desktop Preferences card in `desktop/src/app/Pages.tsx` above `<SettingsView />` on the root Settings route (`route.path.length === 0 && bridge`), rather than branching inside `web/src/features/settings/SettingsView.tsx`.
  Rationale: Keeps `web/` free of desktop-only UI and ensures desktop preferences remain reachable even while daemon settings are loading or unreachable.
  Date/Author: 2026-12-14 / Antigravity
- Decision: Make `afkOnLock` opt-in (default `false`), macOS/Windows only, and one-way on `lock-screen` (no automatic unlock clear).
  Rationale: Prevents surprising global daemon AFK toggles on remote daemons, avoids multi-client unlock races without changing daemon protocols, and lets the user see the AFK waiting summary on unlock.
  Date/Author: 2026-12-14 / Antigravity
- Decision: Use low-conflict default global accelerators (`CommandOrControl+Shift+Alt+P` for Priority, `CommandOrControl+Shift+Alt+M` for Dictate), distinct from in-window menu accelerators (`CmdOrCtrl+P`, `CmdOrCtrl+Shift+M`), and verify each with `globalShortcut.isRegistered()` while exposing live status to the Desktop Settings card.
  Rationale: Prevents macOS double-firing with menu accelerators, avoids stealing standard IDE/browser chords, and degrades honestly on Wayland portals or taken chords.
  Date/Author: 2026-12-14 / Antigravity
- Decision: Route all tray and OS notification actions back through the renderer (`mj:notification-action`) to validate live store state before calling `dispatchAction`. For cross-daemon notifications (#2138), body clicks confirm and switch+reload via `pendingTarget`; cross-daemon actions/replies are refused with a localized notice instead of mutating the wrong daemon.
  Rationale: Keeps the renderer store as the single owner of pending/suspended/review-checkin guards and prevents cross-daemon mutations or ID collisions.
  Date/Author: 2026-12-14 / Antigravity
- Decision: On Windows, intercept window close for minimize-to-tray only when `!quitting && prefs.showTray && prefs.minimizeToTray && tray.isActive()`.
  Rationale: On Linux environments without a StatusNotifierHost, hiding the window with no reachable tray icon would strand the user.
  Date/Author: 2026-12-14 / Antigravity
- Decision: Closing the window now hides Mjolnir Desktop to the tray by default on Windows and Linux too: `minimizeToTray` defaults to true and is offered on both platforms. On Linux, Electron creates a Tray without a display host, so close queries the session bus StatusNotifier watcher (`IsStatusNotifierHostRegistered`, via `dbus-send` with `gdbus` fallback) and closes normally when no host is visible. On macOS close keeps hiding the window as before. Quit from the tray or app menu is the explicit exit.
  Rationale: Tray applications stay available when the window closes, and the person exits deliberately. Probing the actual tray host avoids hiding a window into a tray icon that stock GNOME and other hostless desktops cannot show.
  Date/Author: 2026-12-16

## Outcomes & Retrospective

In an isolated Linux Electron run, the Changes panel rendered a Go keyword in both light and dark theme colors. After a forced renderer crash the app reopened Settings at the same URL. A separate test against the real Go daemon exercised sign-in and reconnection after a daemon stop. Disabling automatic AFK while a lock request awaited upgrade readiness prevented a retry. Dockerfile highlighting now recognizes FROM, COPY and RUN.

The Linux smoke test registered both shortcuts and opened Priority from a global key press. Two simulated daemons and instrumented Electron notifications showed that clicking a notification after switching daemons asked for confirmation and opened the originating session or decision. A stale approval sent no action. A current approval submitted the recommended option once. Native notification delivery and the Windows and macOS desktop surfaces still need verification on their own platforms.

## Context and Orientation

Mjolnir Desktop lives under `desktop/` with the Electron main process in `desktop/electron/` (bundled via esbuild to `desktop/dist-electron/main.cjs` and `preload.cjs`), the React renderer shell in `desktop/src/app/` (which imports shared stores and views from `web/src/` via the `@` alias configured in `desktop/vite.config.ts`), a separate terminal iframe document in `desktop/src/terminal/main.ts`, and Node unit tests in `desktop/test/*.test.ts`. Main-process translations live in `desktop/electron/l10n.ts` and share catalogs under `web/src/l10n/catalogs/{source,es,fr,pt-BR}.json`, verified by `npm --prefix web run l10n`. Shared SSE streaming lives in `web/src/api/events.ts` and is owned by `web/src/stores/useSessionStore.ts`. Note that any change under `web/src/` also requires running `npm --prefix web run build` so the Go-embedded bundle under `go/internal/server/data/web/dist` stays in sync.

## Plan of Work

### Milestone 1: Window craft, crash and wake recovery, and syntax highlighting

Create three modules under `desktop/electron/`.

1. `desktop/electron/windowState.ts`: Defines `WindowBounds`, `DisplayRect`, `PersistedWindowState`, pure `resolveInitialBounds(saved, displays, defaults)` that validates saved rectangles against connected display work areas (requiring reachable titlebar drag area and clamping sizes to work area), pure `clampZoomLevel(level)`, `windowAppearanceFor(resolvedTheme)` returning Mjolnir's exact `--mj-bg` / `--mj-fg` colors (`#0b0d12` / `#e7eaf0` dark, `#f5f6f9` / `#141821` light), and `WindowStateStore` with 300ms debounced async writes with an asynchronous flush for `close` and a bounded wait on quit.
2. `desktop/electron/contextMenu.ts`: Defines pure `buildContextMenuTemplate(params, handlers)` producing localized Electron menu item descriptors for spellcheck suggestions (up to 5 + disabled "No spelling suggestions" + "Add to dictionary"), safe `http:`/`https:` links ("Open link" + "Copy link"), images ("Copy image"), editable fields (Undo/Redo/Cut/Copy/Paste/Select All gated by `editFlags`), and non-empty text selections (Copy). Returns an empty array when nothing applies so right-clicking empty chrome shows no popup.
3. `desktop/electron/crashRecovery.ts`: Defines pure `CrashRecoveryTracker` tracking recoverable renderer exit reasons (`crashed`, `oom`, `killed`, `abnormal-exit`, `memory-eviction`) over a rolling 60-second window (max 3 automatic reloads with 500ms delay), ignoring `clean-exit`, and returning `prompt` when the budget is exhausted or the exit is non-recoverable (`launch-failed`, `integrity-failure`).

Wire these into `desktop/electron/main.ts`, `desktop/electron/preload.ts`, and `desktop/src/app/`:

- In `desktop/electron/main.ts`:
  - Load `WindowStateStore` in `whenReady` before creating the window.
  - Create the `BrowserWindow` with validated bounds from `resolveInitialBounds`, `backgroundColor` from `windowAppearanceFor`, macOS `titleBarStyle: 'hiddenInset'` with `trafficLightPosition: { x: 14, y: 14 }`, and Windows/Linux `titleBarStyle: 'hidden'` with `titleBarOverlay: { color: '#00000000', symbolColor, height: 40 }`. Apply `win.maximize()` if saved maximized.
  - Track `move`, `resize`, `maximize`, `unmaximize` (skipping minimized/fullscreen, using `getNormalBounds()`), flush asynchronously on `close` and wait for pending writes on `before-quit`.
  - Replace menu zoom roles with localized click handlers calling one `applyZoom(win, level)` helper, handle `webContents.on('zoom-changed')`, and reapply persisted `zoomLevel` on `'did-finish-load'`.
  - Attach `webContents.on('context-menu')` using `buildContextMenuTemplate`.
  - Attach `webContents.on('render-process-gone')` using `CrashRecoveryTracker`.
  - Forward `powerMonitor.on('resume')` to the renderer.
  - Expose `setTheme` and `onResume` via `preload.ts` and `desktop/src/app/bridge.ts`.
- In `web/src/api/events.ts` and `web/src/stores/useSessionStore.ts`:
  - Add `reconnectNow()` to `ViewerEventStream` (closes existing EventSource, clears pending timer, resets backoff, and immediately reconnects from the last applied cursor if open and online, including hidden desktop windows) and expose `reconnectAfterResume()` on `useSessionStore` delegating to it.
- In `desktop/src/styles/desktop.css`, `desktop/src/app/Chrome.tsx`, and `desktop/src/app/App.tsx`:
  - Use CSS Window Controls Overlay `env(titlebar-area-x, 0px)` and `env(titlebar-area-width, 100vw)` on Windows/Linux Electron windows so `TitleBar` reserves exact safe space for native window controls on either side.
  - Add a top `.drag-region` strip to the signed-out `LoginView` wrapper in `App.tsx`.
  - Sync the resolved `'dark' | 'light'` theme to `bridge.setTheme(...)` on mount, theme changes, and `prefers-color-scheme` changes.
  - Subscribe to `bridge.onResume` to reconnect the dashboard event stream.
- Add pure unit tests in `desktop/test/windowState.test.ts`, `desktop/test/contextMenu.test.ts`, `desktop/test/crashRecovery.test.ts`, plus a focused Vitest test for `ViewerEventStream.reconnectNow` in `web/src/`. Update l10n catalogs (`source`, `es`, `fr`, `pt-BR`) and rebuild `go/internal/server/data/web/dist`.

### Milestone 2: System tray, global hotkeys, actionable connection-scoped notifications (#2138), and Windows taskbar overlay badge

Persist desktop preferences in `desktop-prefs.json`. Add an opt-in setting for macOS and Windows to request AFK on screen lock from the signed-in window. Reuse the document and daemon identity used for notification actions. Unlock cancels unsent retries and never sends a return action. Let dispatched writes finish before applying a newer choice. Verify this with a held upgrade probe across a daemon switch and a lost response across two locks.

1. Package these tray icon assets under `desktop/build/`: `trayTemplate.png` (18x18 monochrome alpha hammer silhouette), `trayTemplate@2x.png` (36x36 monochrome alpha hammer silhouette), and `icons/32x32.png` (32x32 color/crisp hammer icon), and add all three to `build.files` in `desktop/package.json`.
2. Create four focused modules under `desktop/electron/`:
   - `desktop/electron/badge.ts`: Pure validation (`parseBadgePayload`) for count and PNG dataURL (`<= 16384` chars, `^data:image/png;base64,...$`), applying `win.setOverlayIcon` on `win32` and `app.setBadgeCount` on `darwin`/`linux`, with clear on `before-quit` and connection switch.
   - `desktop/electron/tray.ts`: `TrayController` wrapping Electron `Tray` creation in try/catch (graceful no-op on headless/no-host Linux), macOS template icon + `setTitle` count, localized tooltip, localized context menu rebuilt on state/language/pref changes (status header, Open Priority, up to 6 urgent decision/session items gated by active `connectionId`, Show Mjolnir, Go AFK / I'm back, Windows Minimize-to-tray checkbox, Quit), `clearState()` on every connection change or navigation, and `isActive()` guard for minimize-to-tray close interception.
   - `desktop/electron/shortcuts.ts`: `GlobalShortcutManager` registering `CommandOrControl+Shift+Alt+P` (summon Priority) and `CommandOrControl+Shift+Alt+M` (global dictation), checking `globalShortcut.isRegistered()` per shortcut, publishing `ShortcutStatus` to the renderer, queueing commands when the renderer is not yet ready (`pendingCommand`), and unregistering its own shortcuts on quit.
   - `desktop/electron/notifications.ts`: `NotificationManager` owning OS notification creation, a unique native ID per offer and a replacement key per connection and target, live instance tracking (replacing prior toasts for the same target and closing tracked toasts when a connection is removed), `silent: !prefs.notificationSound`, platform-appropriate `actions` (accept recommendation, dismiss when allowed, mute session) and `hasReply`/`replyPlaceholder` for open non-suspended Decision Cards, connection-scoped `click` routing (#2138: direct open if active, confirm-then-switch+reload via `pendingTarget` if another configured daemon, honest notice if removed), and active-connection-only `action`/`reply` forwarding to the renderer via `mj:notification-action`.
3. Renderer integration:
   - `desktop/src/app/badge.ts`: Canvas2D 64x64 PNG badge renderer (`1`–`9`, `9+`) used on `win32`.
   - `desktop/src/app/App.tsx`: Push `TrayState` and Windows badge dataURL alongside `attentionCount`; stamp `connectionId` and safe action metadata onto `bridge.notify(...)`; implement `prefs.notifyUnfocusedSessions` (suppressing only sessions currently visible in the focused main/split pane or Priority view when the window is focused); handle `mj:notification-action` by re-checking live store state (`countsDecisionCard`, `!pending`, `!suspended`, `kind !== 'review_checkin'`, `dismissalTarget(row) !== null`) before calling `dispatchAction`; handle `'end-afk'` command from tray; show a localized info toast when `dictate` runs with no live focused session instead of silently dropping it.
   - `desktop/src/app/DesktopSettings.tsx`: Extend the Desktop Settings card with Tray icon toggle, Windows Minimize-to-tray toggle, Global shortcuts toggle + live per-shortcut status readout, Notification sound toggle, and Notify-for-background-sessions toggle.
   - Add unit tests in `desktop/test/badge.test.ts`, `desktop/test/shortcuts.test.ts`, and `desktop/test/notifications.test.ts` (including #2138 cross-daemon click/action tests and tray stale-clear tests), update l10n catalogs, rebuild bundles, validate, review, and push.

## Concrete Steps

All commands run from the repository root (`/home/jonathan/Projects/mjolnir/.mj/clones/66695e9c93fa7191b1183007861ae720`):

    npm --prefix web run l10n
    npm --prefix web run typecheck
    npm --prefix desktop run typecheck
    npm --prefix desktop test
    npm --prefix web test
    npm --prefix web run build
    npm --prefix desktop run build
    go/scripts/go-dev test -run ^$ ./internal/server

## Validation and Acceptance

- Milestone 1 acceptance:
  - `npm --prefix desktop test` passes all existing tests plus new unit tests proving: off-screen/disconnected-monitor bounds clamp onto visible display work area; valid multi-monitor bounds preserve exact coordinates; zoom clamping works across bounds; context menu template includes spellcheck suggestions, safe links only, images, edit flags, and returns empty for non-editable unhighlighted clicks; crash recovery allows 3 reloads in 60s, ignores `clean-exit`, and escalates to `prompt` on the 4th crash or non-recoverable reasons.
  - `npm --prefix web test` passes all tests including a new `ViewerEventStream.reconnectNow()` test proving an active or backed-off stream immediately reconnects from the last cursor.
  - `npm --prefix web run l10n`, `typecheck`, `build` (web + desktop), and Go server compile check all pass with zero errors.
  - Pre-push review (`request_review`) returns clean before pushing Milestone 1.
- Milestone 2 acceptance:
  - `npm --prefix desktop test` passes new unit tests proving: badge validator accepts valid PNG dataURLs and rejects oversized/non-PNG/malformed strings; `GlobalShortcutManager` verifies `isRegistered`, surfaces `unavailable` when registration fails, and unregisters its own shortcuts on dispose; `NotificationManager` routes same-connection clicks directly, prompts before switching on cross-connection clicks (#2138), refuses removed connections and cross-connection actions without mutating the active daemon, suppresses `Dismiss` for `review_checkin` decisions, and replaces duplicate toasts for the same target; `TrayController` clears items on connection change and refuses minimize-to-tray close interception when inactive.
  - `desktop/package.json` `build.files` includes all new tray icon assets and those files exist with expected dimensions (18x18, 36x36, 32x32).
  - Full `l10n`, `typecheck`, `web test`, `desktop test`, `web build`, `desktop build`, and `request_review` pass cleanly before pushing Milestone 2.

## Idempotence and Recovery

All new persisted state files (`window-state.json`, `desktop-prefs.json`) tolerate missing, empty, or malformed JSON by falling back cleanly to defaults. Milestone 1 and Milestone 2 are independent, additive commits on `master`; if any step fails, fix and re-verify before committing. Never stage untracked harness files or run `git add -A`.

## Interfaces and Dependencies

Native integration uses Electron 45. Vite bundles lowlight and its common highlight.js grammars in a separate worker for desktop diffs. A hunk starting inside a multiline construct can lack the opening delimiter required to color that construct correctly.

Preload bridge additions (`desktop/electron/preload.ts` and `desktop/src/app/bridge.ts`):

    setTheme(theme: 'dark' | 'light'): void;
    getDesktopPrefs(): Promise<DesktopPrefsSnapshot>;
    setDesktopPrefs(patch: Partial<DesktopPrefs>): Promise<DesktopPrefsSnapshot>;
    onDesktopPrefs(listener: (snapshot: DesktopPrefsSnapshot) => void): () => void;
    onResume(listener: () => void): () => void;
    onScreenLock(listener: (lockId: string | null) => void): () => void;
    getAttentionContext(): Promise<AttentionContext | null>;
    setSystemAttention(state: SystemAttention): void;
    onNotificationAction(listener: (action: NotificationActionPayload) => void): () => void;
