# Run the built-in Podman target on native Windows with Podman Desktop

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root.


## Purpose / Big Picture

A person running `mj` natively on Windows with Podman Desktop (a Podman machine) can create a session on the built-in `podman` target, with no SSH setup. Today `mj doctor` reports the target unsupported ("requires Linux or WSL2"). After this plan it reports ready, a session runs in a rootless container inside the machine, and stopping and removing it cleans up its containers and volumes.


## Progress

- [x] (2026-12-14 15:25Z) Experiments on a Windows 11 host; design; plan written.
- [x] (2026-12-14) Milestone 1: choose the machine's rootless connection, pass preflight and the doctor gate.
- [x] (2026-12-14) Milestone 2: Windows forms of the short host steps (PowerShell).
- [x] (2026-12-14) Milestone 3: Git clone cache in Go, in process for local hosts.
- [x] (2026-12-14) Milestone 4: the same Go cache on SSH hosts through the worker binary; delete the shell cache.
- [x] (2026-12-14) Moves between containers on a Windows computer run each end inside its container.
- [x] (2026-12-14) Milestone 5: docs; a real session on Windows was created, prompted, suspended, resumed, moved between two Podman targets and destroyed, leaving no container or volume.


## Surprises & Discoveries

- The keep directory of a container checkout was joined with `\` on a Windows controller, so suspend failed.
- A move to another target never released the source connection's permit and session hold, so `destroy` waited until the daemon restarted. This was not specific to Windows.

- The user's machine was rootful, so the default connection is the root one. The sibling connection without `-root` is rootless and passes every preflight condition except `serviceIsRemote`.
  Evidence: `CONTAINER_CONNECTION=podman-machine-default podman info` reports `rootless=true`, `serviceIsRemote=true`.
- Bind mounts of Windows paths with spaces, `podman cp` with Windows paths, and 3 MB of binary data through `podman exec -i` both ways work unchanged.
- Windows PowerShell 5.1: typographic quotes (U+2018 to U+201B) end a single-quoted string, so arguments must reach scripts as data, never as script text. `[IO.Directory]::Delete` refuses read-only files. Paths over 260 characters work with the `\\?\` prefix.
- A copy-on-write (`:O`) overlay works on a Windows folder shared into the machine, so attached directories need no read-only fallback.
  Evidence: a container read, changed, created and deleted files under the overlay; the Windows folder did not change.
- Git for Windows: `git upload-pack` run by a fetch does not inherit the client's `-c core.longpaths=true`, so a long mirror path failed with "Filename too long" until the option was passed to the upload-pack command too.
- Mjolnir stops a command by killing its process group, so a stopped Git leaves `*.lock` files in the shared mirror. The shell version cleaned up in a signal trap that a kill never runs; the next refresh now removes them while it holds the mirror lock.
- A transfer between two containers ran `bash` on the host, which a Windows computer may not have.


## Decision Log

- Decision: short host steps are PowerShell on a Windows controller's own computer and stay `sh` elsewhere, including every SSH host.
  Rationale: owner direction; the scripts are short. The 2026-12-10 decision in `.agents/plans/windows-target-commands-without-powershell.md` covers commands sent to Windows SSH targets, not the controller's own host steps.
  Date/Author: 2026-12-14, Ryan.

- Decision: the Git clone cache (about 380 lines of shell) is rewritten in Go and used on every platform, SSH hosts included; the shell version is deleted.
  Rationale: owner direction: one implementation. SSH hosts run it from the worker binary, which already cross-compiles for Linux and macOS and already has a store on those hosts.
  Date/Author: 2026-12-14, Ryan.

- Decision: the Go cache keeps the shell version's lock files (`locks/<key>`, exclusive create, holder PID and `ps -o lstart=` start time), so an older controller sharing a host still excludes and is excluded. On Windows the holder opens the file delete-on-close, so a dead holder leaves no lock behind.
  Date/Author: 2026-12-14, implementer.

- Decision: a command carries its Windows form; the three places that start a process render it. Plans, their tests and SSH commands are unchanged.
  Rationale: one owner for the platform choice.
  Date/Author: 2026-12-14, implementer.

- Decision: Mjolnir sets `CONTAINER_CONNECTION` on each local Podman command, never in its own environment, and leaves a user's `CONTAINER_HOST` or `CONTAINER_CONNECTION` alone.
  Rationale: Mjolnir's environment reaches local agents' shells.
  Date/Author: 2026-12-14, implementer.


- Decision: a move between containers on a Windows computer runs each end inside its container (`podman exec`), and the daemon pipes one into the other.
  Rationale: no shell is needed on Windows, and no archive is written on the host.
  Date/Author: 2026-12-14, implementer.


## Outcomes & Retrospective

The built-in `podman` target works on native Windows with a Podman machine. The session lifecycle was checked on one Windows 11 computer with Podman 6.2.0; SSH hosts using the Go clone cache are covered by tests, not by a live host.


## Context and Orientation

Read `AGENTS.md` first. A "host step" is a command run on the computer that runs the container engine, as opposed to inside a container (`podman exec`, which stays `sh`). Host steps on the local Podman path:

- `go/internal/targets/targets_container.go`: the launch script (`podmanContainerRunGated`).
- `go/internal/targets/targets_cleanup.go`: quiesce, container and volume removal, absence check.
- `go/internal/targets/targets_recovery.go`: the existence check.
- `go/internal/targets/targets_bootstrap.go`: `InitializeContainerHome`.
- `go/internal/targets/targets_provision.go`: the smoke test's removal step.
- `go/internal/core/targets.go`: `ProvideTargetEnvironmentSecrets` wraps the launch in `sh` to read secrets from stdin.
- `go/internal/targets/targets_preflight.go` (`ProbeFilesystemTypes`) and `targets_container_upgrade.go` (`test -d`).
- `go/internal/buildcache/git_cache.go`: the clone cache.

Processes are started by `configuredCommand` (`go/internal/core/targets.go`), `SpawnSessionProxy` (`go/internal/targets/streamed_child.go`) and `buildStdCommand` (`go/internal/controller/controller_move_session_transport.go`). The gate is `LocalPodmanRuntimeCheck` (`go/internal/setup/doctor_harness.go`) and `verifyPodmanProbes` (`targets_preflight.go`).


## Plan of Work

Milestone 1. Add `go/internal/core/local_podman.go`: on Windows, read `podman system connection list --format json` and choose the default machine's connection whose user is not root; cache it briefly. Apply it at the three spawn sites. Preflight accepts `serviceIsRemote` on Windows only for a machine connection and words its fixes for Windows. The doctor gate allows Windows.

Milestone 2. Add the Windows form to `CommandSpec`. One embedded script holds a function per step and reads its steps as JSON from the environment. Give every host step above a Windows form.

Milestone 3. Rewrite the clone cache in Go inside `go/internal/buildcache` (prepare, garbage collection and removal, running Git through a `core.CommandExecutor`), called in process for local hosts. The existing clone-cache tests run against it.

Milestone 4. `mj-worker` gains a hidden `git-cache` subcommand that reads its request from stdin and cancels on end of input. For an SSH host, `buildcache` publishes this build into the host's worker store when it is missing and runs that. Delete the shell scripts.

Milestone 5. Update `docs/src/content/docs/{containers,targets,install,overview}.md`, `go/internal/targets/data/docs/PODMAN.md` and the `mj` skill reference.


## Concrete Steps

From `go/`: `scripts/go-dev test ./internal/<pkg> -run <filter> -count=1`, `go vet` (also with `GOOS=linux` and `GOOS=darwin`), `gofmt -l`, `golangci-lint run ./...`, and `scripts/build.sh`. Test with `--instance winpodman`, with `MJ_CONFIG_DIR`, `MJ_DATA_DIR` and `MJ_SESSION_ID` cleared, and stop that daemon afterwards. Commit to the current branch and push to `origin/master`, merging when rejected.


## Validation and Acceptance

On Windows with a running Podman machine, in an isolated instance: `mj doctor` reports rootless Podman ready; `mj doctor --smoke` passes; a session on the built-in `podman` target clones a network repository and a local-only repository, answers a prompt, stops, resumes and is removed, leaving no container or volume. The Go and Go Windows CI lanes pass.


## Idempotence and Recovery

All changes are code. Test sessions live in the isolated instance and can be removed with `mj --instance winpodman destroy`.


## Artifacts and Notes

`mj doctor` before this plan: "Mjolnir's local Podman target requires Linux or WSL2."


## Interfaces and Dependencies

`core.ApplyLocalPodmanConnection` owns the connection choice. `CommandSpec` carries the Windows form of a host step. `buildcache.Prepare`, `PreparedCloneCache.Cleanup` and `PendingCloneCacheGc.Run` are the whole clone cache; on SSH hosts they run `mj-worker worker git-cache`.
