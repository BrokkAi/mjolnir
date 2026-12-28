---
title: Priority and Decision Cards
description: Triage Decision Cards and notifications in Priority, with Web Push and AFK support.
---

**Priority → Activity** shows up to 1,000 events in the order the daemon receives them. New events appear at the bottom. When the feed fills up, each new event replaces the oldest one.

Activity records what the daemon publishes. If a request opens and closes while the worker is disconnected and the daemon never sees it, it won’t appear in Activity after reconnection.

The terminal, desktop app, [Web UI](/web-viewer/) and phone share one Activity count. Viewing Activity marks updates through the latest displayed event as seen on all devices. Important replies stay in the feed after you read them, even after a restart. Opening a conversation clears its unread marker independently.

Questions, input requests, work completions and failures stay in Activity when their controls go away. Answering a Decision Card adds a separate entry with the headline, your choice and any note. Dismissing a card also adds an entry.

**Decisions** groups open cards, input requests, answers and work completions by session. A `?` marks an explicit request, including one from a child session. A reply that looks like a question gets an `!` until you view Activity. The AFK screen’s **Waiting for you** list follows Decisions.

On an answer or work completion, **Dismiss** clears just that item. **Ignore** hides current and future answers and work completions for that session in Decisions. They still appear in Activity. To undo Ignore, choose **Show answers and work completions in Decisions** from the session menu.

**Go to Session** in the terminal and **Open Session** in the Web UI or desktop app dismiss the Work Complete notice you opened. The event stays in Activity.

Muting a session hides Activity updates, answers, work completions and failures, and silences terminal alerts. Decision Cards and input requests stay visible in **Notifications** and **Activity**. Unmuting shows only new updates.

## Decision Cards

Top-level agents use `propose_decision` to present an immutable headline and one to nine consequence-labeled options, an opinionated recommendation, structured Markdown and comparison tables, and pre-loaded context questions and answers with citations. `append_decision_context` adds evidence or Q&A without changing options; `withdraw_decision` withdraws a card. For a paused review check-in the agent proposes a card with options tailored to the findings; withdrawing it leaves review paused until a replacement is answered. Managed sub-agents and orchestrators do not receive these tools: they check in with their lead.

Choose an option, send an inline Quick Reply, or dismiss an eligible card. The reply enters the session's durable mailbox as trusted user input: it reaches a running agent at its next tool boundary when hooks are configured, or wakes an idle session immediately. Agents can continue independent work while you decide. Decision Cards work independently of the GLiDE turn classifier.

In the terminal, Priority and the conversation share the same Quick Reply draft for each decision. Pressing `Enter` in the text field does nothing. After typing, press `Tab` once to focus **Ask** or twice to focus **Steer**, then press `Enter`. Use `Shift+Tab` to move back. You can also click a button.

**Ask** sends a question and keeps the card open. **Steer** sends your instructions and closes the card. Neither button selects an option. If you highlighted an option, tab to **Confirm** to send it with your note.

In a conversation, Quick Reply stays visible as you scroll the decision. On short screens, the buttons that don't fit scroll with the card. Press `Esc` to return from a button to the field or from the field to card navigation. In card navigation, use the left and right arrows to switch cards. Press `Enter` to focus Quick Reply, even with an option highlighted. To confirm without a note, clear the draft first. The separate Prompt field stays available for messages unrelated to the decision.

On a review check-in, **Ask (keep paused)** sends your Quick Reply as a question and leaves the card open. The agent can add its answer to the card. **Steer & resume** sends an instruction and unlocks the review.

## Priority in the terminal and Web UI

Priority is pinned at the top of the terminal Sessions list. Click the update count to open **Activity** and clear the count. Click the decision preview below it to open **Decisions**. Its full-height view lets you scroll the Activity or Decisions stream, reply inline, or go to the session. In the terminal, `Alt+a` switches tabs and `Alt+[` / `Alt+]` step between events on the current tab. The Web UI opens **Priority** at `/#priority`. Bookmarks and Web Push URLs using `/#notifications` and `/#notifications/<id>` still work. Use **Dismiss failure** to clear a reported failure without answering an open request.

The `prefix+o` attention walk selects failures first, then unreachable sessions, sessions waiting for input, important updates, and unread answers across workspaces. **Settings → Advanced → Session order → Priority** is a separate session list layout.

## Terminal alerts

In the terminal dashboard, open **Settings → Notifications**. These values live in `config.toml` under `[notify]`:

```toml
[notify]
mode = "terminal"       # "off", "terminal", or "system"
bell = true
delay_seconds = 2
title = true
```

`mode = "terminal"` is the default and uses the terminal bell. It works through SSH and terminal multiplexers that pass the bell through. `mode = "system"` uses the local operating system's notification helper: `osascript` on macOS, `notify-send` on Linux, or a PowerShell toast on Windows. `mode = "off"` disables these terminal-client alerts. `bell` controls the bell independently, including whether it accompanies a system notification. `delay_seconds` is the number of seconds a session must remain in need of attention before an alert is emitted; the default delay filters out requests the agent answers itself. `title` independently controls the terminal window title's waiting and unread counts, including when `mode` is off.

These alerts belong to the attached terminal client. They do not change [Priority](#priority-in-the-terminal-and-web-ui), daemon attention, or browser push subscriptions.

## Going AFK

Choose **Go AFK** from the command palette (or **Go AFK** in the Web UI Priority, or in the [desktop app](/desktop/#going-afk)'s title bar) to set daemon-owned operator presence to away. Presence is persisted in the daemon database, so closing the terminal window or browser tab does not clear it. While you are away, an agent that asks a question or needs permission is asked to continue useful work if possible. If it repeats the same request, the request waits for you and appears in the AFK screen. Return from the AFK screen, turn AFK off in the Web UI Priority, or run `mj daemon afk off` when you are back.

You can set **Settings → Advanced → Auto-AFK after (minutes)**, or `advanced.auto_afk_minutes` in `config.toml`. Its default is `0`, which disables automatic AFK. A positive value enters AFK after that many minutes without reported operator input. The terminal dashboard, the Web UI and the desktop app report activity while open: any key press, click, paste or typing in them resets the timer. To change daemon presence from a script, use `mj daemon afk on`, `mj daemon afk off`, or `mj daemon afk status`.

Open Decision Cards remain open in AFK mode. Leads receive trusted `OperatorAway` and `OperatorBack` notices and can use a reversible default where appropriate. AFK is not a notification mute. Requests that wait for you still appear in the terminal and Web Priority views. While you are away, the worker answers the first ACP question or permission request of each kind and asks the agent to continue, even when Jev is disabled. Jev is consulted on later questions to tell whether a new question differs from one already answered; with Jev disabled, later requests wait for you.

## Web Push

Web Push sends a browser or device notification when a session needs attention, even when the Web UI is not open. Enable it from the push banner in **Priority** or **Settings → Notifications**. Each browser profile and device has its own subscription. In Settings, you can disable the current device's subscription or send it a test notification. The status reports whether this browser has permission, an active subscription, and a working delivery route. Dismissing the banner only hides the offer; it does not subscribe or disable push.

Web Push requires a secure browser context, the browser Notifications and Push APIs, and an active service worker. Use HTTPS; plain HTTP on loopback may be considered secure by the browser only on that same device, so it will not make a remote phone connection secure. A Tailscale HTTPS certificate or an explicitly configured TLS certificate provides HTTPS for remote devices. On iOS, open the site in Safari, use **Add to Home Screen**, and enable notifications from the installed Web App.

A push notification opens the matching session in the Web UI. If the Web UI is already open, the click focuses it and navigates within the app so an unsent draft is preserved.

## Suppression, privacy, and troubleshooting

`[notify]` controls alerts from the terminal client. It does not turn Web Push on or off. Web Push enablement and browser permission are per device. Sessions created with `mj new` start with answers and work completions ignored in Decisions while keeping explicit requests, failures, and Activity visible (undo from the session menu with **Show answers and work completions in Notifications**). `mj new --ignore-notifications` (also available as **Start with notifications ignored** when creating a session) mutes Activity updates, answers, work completions, failures and terminal alerts. Decision Cards and input requests still appear in **Notifications** and trigger desktop notifications; Decision Cards also remain eligible for Web Push (input requests stay off Web Push while muted).

The daemon creates and stores its VAPID signing private key in its local data directory. It stores each browser's Web Push endpoint and encryption keys in its local database so it can deliver encrypted push messages. The encrypted payload contains a title, a short message body, a link to the session in the Web UI, and identifiers used to update the corresponding notification. The browser push service sees the destination endpoint and delivery metadata; the Web Push payload is encrypted for the browser subscription. Treat the daemon database and browser subscription as sensitive. The full trust boundaries and data flows are described in [Security](/security/).

If alerts do not arrive:

- For the terminal bell or desktop alert, check **Settings → Notifications**, the terminal or operating-system notification permissions, and whether a terminal multiplexer or remote terminal passes bell events. `mode = "system"` also requires the platform helper to be available.
- For push, open **Settings → Notifications → Push notifications** and check the status. Use **Send test** to distinguish delivery from a missing session alert. If browser permission is denied, allow notifications in that browser's site settings first.
- Confirm that the page is loaded over HTTPS for remote devices. A local `http://127.0.0.1` address is only usable by a browser on the controller; it does not provide secure remote access. See [Web UI access](/web-viewer/) for HTTPS and Tailscale setup.
- On iOS, use the Home Screen Web App. A normal Safari tab does not provide the required push support.
- Check Jev's status if an ambiguous text-only request was not classified as attention. Explicit forms and recorded failures do not depend on Jev. See [Sessions](/sessions/) and [Troubleshooting](/troubleshooting/).

For the complete configuration schema, see [Configuration](/configuration/); for how browser access is secured, see [Web UI](/web-viewer/).
