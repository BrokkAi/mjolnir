---
title: GitHub Watch
description: Follow relevant issues, pull requests, and repository activity in live Mjolnir sessions.
---

GitHub Watch is a daemon service that polls repositories used by live sessions. It finds new issues and pull requests, checks them for relevance to the session, and follows activity on relevant items. Relevant events are placed in a durable session mailbox and supplied to the agent through its harness hook. The daemon keeps repository cursors and event keys, so polling can continue after a daemon restart without starting over.

GitHub Watch needs Jev enabled as well as GitHub Watch itself. Jev's classifier compares the item and bounded session context to decide whether the agent should receive it. You can optionally enable local relevance inference; the local model filters likely irrelevant items and the classifier uses Jev for items that need further classification. Local inference is off by default.

## Configure GitHub Watch

The settings are in `config.toml` under `[github.watch]`:

```toml
[github.watch]
enabled = true
interval_seconds = 60
local_inference = false
use_gpu = true
api_base = "https://api.github.com"
```

`enabled` defaults to `true`, but the service produces no events while `[jev] enabled = false`. `interval_seconds` defaults to 60 seconds; the daemon enforces an interval between 10 seconds and one hour. `local_inference` defaults to `false`. When it is `true`, `use_gpu` defaults to `true` and selects a measured GPU when available; set it to `false` to keep local scoring on CPU. `api_base` defaults to GitHub's REST API URL and normally does not need to be changed.

The daemon polls GitHub for repositories referenced by live sessions and repositories whose items it is already following. An item must be relevant to a session before the daemon queues an event for it. Session activity includes issue and pull request comments, reviews and review comments, and pull request lifecycle changes such as merge, close, or reopen. Mailbox delivery is durable and waits for a supported harness hook; a busy agent can receive the event at a later hook rather than having its current tool call interrupted.

At session creation, use `mj new --no-github-events` or the **No GitHub events** option to keep that session out of GitHub event delivery. Its Mjolnir sub-agents inherit the opt-out. This setting is separate from GitHub credentials: an opted-out session does not become a delivery target even if it has a token. The global `[github.watch] enabled` switch controls production for the daemon, while `[jev] enabled` controls Jev services. See the [CLI reference](/cli-reference/) and [API reference](/api-reference/) for creation options.

GitHub Watch uses the daemon's credential lookup for a session associated with each repository. A configured [GitHub App](/github-app/) supplies installation credentials. Alternatively, `[github] session_token_path` points to a PAT file on the controller host and overrides App tokens. With neither configured, Mjolnir uses `GH_TOKEN`, `GITHUB_TOKEN`, or `gh auth token` from the controller environment. GitHub credentials let the watcher access repositories; they do not enable or disable Watch. See [GitHub App setup](/github-app/) for token scope and setup.

## What the agent receives

When the classifier decides an issue or pull request is relevant, the event is queued for eligible sessions working with that repository. Later activity is matched to the watched item and delivered to its interested session or, for some pull request lifecycle updates, the session that created the watch. The event gives the agent the repository and item identity, the relevant change or comment, and its author where available. Mjolnir supplies the event as additional context at a supported post-tool hook; it does not send a new prompt in the middle of a tool call.

If no event appears, check that the daemon is running, `[github.watch].enabled` and `[jev].enabled` are true, and the session was not created with `--no-github-events`. Confirm the session has a repository that GitHub Watch can identify and that the daemon can authenticate to that repository. A local inference fallback or unavailable Jev service can delay classification; the daemon reports local-model degradation and recovery as notices. After enabling a setting or changing credentials, allow the poller to run again. The default interval is one minute.

You can inspect the session conversation and agent response to see whether the event was used. The mailbox is durable, so an event can be waiting for the next supported hook rather than missing. GitHub authentication and repository permissions are covered by [GitHub App setup](/github-app/). For general diagnosis, see [Troubleshooting](/troubleshooting/).

## Privacy and data flow

GitHub Watch sends requests to the configured GitHub API using the daemon's GitHub credentials. Jev classification uses GitHub item text and bounded recent session conversation history. By default, that classification is sent through Mjolnir's Jev proxy to GLiDE. Enabling `local_inference` lets a local model score items first and can reduce the number of items sent to GLiDE; it does not guarantee that no item or session context leaves the machine. Disable `[github.watch].enabled` or `[jev].enabled` to stop GitHub event production and classification. See [Security](/security/) for the full data-flow table and [Configuration](/configuration/) for the settings reference.
