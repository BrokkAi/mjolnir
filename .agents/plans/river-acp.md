# Use a local River Pilot profile from Mjolnir

Maintain this ExecPlan under `.agents/PLANS.md`.

## Purpose / Big Picture

A person with Linux and an installed river-acp can configure a River Pilot coding session in an existing checkout, use terminal login, choose a model and continue the conversation after a restart. River Pilot (RP) runs the tools. The Agent Client Protocol (ACP) carries turns between the worker and river-acp over standard input and output.

## Progress

- [x] 2027-01-01 Inspect login, worker staging, model discovery and RP ownership.
- [x] 2027-01-01 Register the harness and implement the local runtime, login and model discovery.
- [x] 2027-01-01 Verify a live session in an isolated instance, fix failures and document usage.

## Surprises & Discoveries

The normal discovery worker opens a temporary session with a staged profile. An RP profile owns a database and a rotating grant. A copy would identify the wrong daemon and create another writer.

## Decision Log

On 2027-01-01 scope launches to local bare Linux targets with one checkout. The adapter is available as a local native build. No trusted published artifact exists for an image or remote install. Keep login and inference in RP and select the same persistent home on each launch.

## Context and Orientation

The Go module lives in go/. A harness is the agent program selected by a profile. go/internal/core/config_harness.go owns its identity and credential policy. go/internal/accounts/harness_login_acp_login.go already discovers terminal login. go/internal/harnessinstall/harness_install.go locates executables. go/internal/workerstaging/worker_binary_launch.go constructs the environment and go/internal/worker/acp_launch.go sends session requests. go/internal/profilecatalog/profile_config.go discovers models.

## Plan of Work

First add HarnessKindRiver, teach the existing switches about unsupported features, exclude River from baked images and restrict target selection. In the installer, use the local river-acp. For accounts, use ACP login and the adapter's sanitized JSON status. Ensure profile staging never imports the database or sign-in. For the second milestone run the real worker and adapter, check model discovery and an edit followed by a second prompt, then document the supported configuration and ownership limits.

## Concrete Steps

From the worktree root run go/scripts/go-dev test ./internal/core ./internal/accounts ./internal/workerstaging -run River and go/scripts/build.sh. Install the separate river-acp executable on PATH. Use a fresh HOME and clear MJ_CONFIG_DIR, MJ_DATA_DIR and MJ_SESSION_ID. Run go/bin/mj --instance river-check doctor --json, configure a river profile with its own absolute home, and run go/bin/mj --instance river-check new --help for local session arguments. Point RP at an isolated loopback chat server (one on the same machine), using a synthetic Git repository. Verify a tool-created file and a reply in mj.

## Validation and Acceptance

Exercise login method selection and the profile boundary without account material. Run focused Go tests and vet, and check formatting with gofmt -l. Confirm the live worker can open the profile after restart without a copy of its state.

## Idempotence and Recovery

Use a fresh test directory for each independent run. Stop only the named daemon with go/bin/mj --instance river-check daemon stop and verify its PID exits. Real credentials and the main instance must stay untouched.

## Artifacts and Notes

The worktree starts from 2bd75a1737. Model tests must not send private code to an external service.

## Interfaces and Dependencies

Use the existing core.HarnessKind, core.HarnessProfile and harnessinstall.Located. RP owns sign-in, refresh, tools and thread history. No new Go dependency is needed.

## Outcomes & Retrospective

The login client negotiated river-login and appended login in a PTY with a scripted River sign-in. A separate worker used that profile and the restricted catalog. The real installed River daemon and a scripted loopback provider created proof.txt, took a follow-up, cancelled a long turn, continued, changed effort and reopened the thread after worker restart, suspension and daemon restart. A second model fixture verified that choosing a non-default model controls the first inference request. Discovery requires a valid profile default. The isolated instance stopped without active workers.

The first suspension test exposed a second-thread bug. Checkpoint recovery now treats a saved River thread ID as durable even without local history files. The adapter verifies the binding at load. A model-discovery companion avoids opening a temporary thread. The adapter waits briefly when a cold model probe wins ownership, while separate workers remain exclusive. Migration checks all proposed sources against every configured River home, including inactive profiles. The profile docs describe installation and limits.

Regression checks include the River-focused Go tests in core, accounts, checkpoint, worker, controller and workerstaging, the CLI login isolation test, the adapter process suite and its real RP loopback test. The shared authorized catalog reported both promotional models. No prompt went to a commercial model. Use a clean Git environment with TMPDIR=/var/tmp for the broad Go suites on this host because /tmp/.git exists and the worker wraps Git.

Initial plan recorded after tracing profile ownership and discovery.

## Container milestone

The user requested full container support following existing conventions. On 2027-01-01 merged origin/master 3192f9bc97 into this worktree before editing. River ACP was already current. The Linux controller has rootless Podman, the session image and local native binaries. The Docker socket is inaccessible.

Use one target-bound profile per independent sign-in. Keep durable state on the target engine, outside workspace and credential archives. Reuse target image resolution and SSH commands for interactive login and noninteractive probes. The session must receive the same runtime paths and durable storage on every launch, including restore. Keep the private daemon inside the container. Do not copy sign-in files or use a controller daemon to run tools.

- [x] Inspect new target and image paths and merge upstream.
- [x] Implement the target binding and runtime provision, login and probe paths.
- [x] Verify with real Podman, a disposable instance, synthetic repositories and a loopback provider. Exercise full suspension and restoration and check for leftover resources. Run focused tests, lint, vet and update user docs.

The profile specifies MJ_RIVER_TARGET and MJ_RIVER_VOLUME. One labelled local volume keeps the account and thread store separate from session volumes and migration. The login and discovery containers use the engine host from that target. Both the session and the temporary containers use binaries from the image or read-only executable file mounts on the engine host. The stock image does not need to distribute River. Only Podman and Docker have this combination of persistent local storage, private daemon sockets and interactive login. Apple container and Nitro need separate work.

Verified on rootless Podman in the isolated river-ctr-c081 instance. Tested a fake sign-in with a real PTY and declined sharing, and a real River daemon with a scripted loopback model, a synthetic Git mirror and no commercial prompts. Recovered from a failed fixture response, wrote and staged proof.txt, checked the model catalogue alongside an active worker, interrupted a streaming reply and sent another turn. Recreated the worker on the stock image, a locally built image containing both executables, and the stock image again. The same single binding and staged edit survived each resume. The wrong profile and target combination returned a 422 refusal. Stopped the instance and servers and removed its test containers, image and volumes.

The full core, accounts, setup, workerstaging, harnessinstall and profilecatalog packages passed. Ran focused controller, daemon, CLI, checkpoint and worker tests, go vet for Linux, Darwin and Windows, localization checks and full Go lint. SSH and Docker command paths have offline coverage. No live SSH, Docker or commercial account test was performed.
