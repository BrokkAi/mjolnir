# Run the built-in Docker target on native Windows with Docker Desktop

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md` at the repository root. It extends `.agents/plans/windows-local-podman.md`, which gave the controller's own Podman a Windows form; read its "Context and Orientation" first.


## Purpose / Big Picture

A person running `mj` natively on Windows with Docker Desktop (its Linux engine) can create a session on the built-in `docker` target. Today every launch fails with `start session container failed with status 127: sh: command not found`, and the cleanup that follows fails too (`exec: "sh": executable file not found in %PATH%`). After this plan the session launches, runs, stops, resumes and is removed, leaving no container or volume.


## Progress

- [x] (2026-12-15) Found the cause: the Windows host steps (`go/internal/core/host_steps.go`, `go/internal/core/assets/host-steps.ps1`) drive only Podman. The Docker launch, stop, close, absence check and existence check are POSIX `sh` scripts with no Windows form, so a Windows controller runs the program `sh`, which it does not have. `ProvideTargetEnvironmentSecrets` wraps such a command in a `HostExec` of `sh`, which is the status 127 the user saw.
- [x] (2026-12-15) Milestone 1: the host steps take an engine; Docker gets Windows forms of launch, stop, close, absence and existence.
- [x] (2026-12-15) Milestone 2: `TestDockerHostStepsDoWhatTheHostScriptsDoGolden` passes in both forms on Windows. In an isolated instance on Windows 11 with Docker Desktop 29.10.1, `mj doctor --smoke` passed for the `docker` target, and a `muse` session on it launched, answered a prompt, was suspended (container and volume removed), resumed and destroyed, leaving no container, volume or cleanup notice.
- [x] (2026-12-15) Milestone 3: docs (`install.md`, `containers.md`, `targets.md` and `DOCKER.md`, which the docs site publishes as `/docker/`). Their translations are stale until refreshed.


## Surprises & Discoveries

- `dockerAttachmentMode` already reports every non-Linux host as read-only, so a Windows launch never carries a copy-on-write attachment and needs no overlay volumes, helper container or `docker-overlays` directory. `dockerContainerRun` only needs a Windows form for the no-overlay launch.
- Docker has no `--ignore` flag on `stop` or `rm`, and no `image exists`. The steps look the container up before they stop or remove it, so `--ignore` is not needed; a Docker launch never sets `HostLaunch.Image`.


## Decision Log

- Decision: generalize the existing host steps with an `Engine` field instead of adding Docker-only steps or running the `sh` scripts through Git for Windows' `sh.exe`.
  Rationale: owner direction in `windows-local-podman.md` (PowerShell host steps on a Windows controller's own computer; `sh` everywhere else). One mechanism per job; MSYS `sh` rewrites container paths such as `/workspace` into Windows paths when it starts `docker.exe`.
  Date/Author: 2026-12-15, implementer.

- Decision: the Engine of a step is always set by its constructor, and the PowerShell script refuses a step without one.
  Rationale: a missing engine silently meaning Podman would hide the very mistake this plan fixes.
  Date/Author: 2026-12-15, implementer.

- Decision: a launch with a copy-on-write attachment keeps only its `sh` form, and `dockerContainerRun` adds no runtime guard against one on Windows.
  Rationale: the launch also serves SSH Docker hosts, which a Windows controller drives over SSH with the script, so the function cannot tell a local launch from a remote one. That no local Windows launch carries such an attachment is guaranteed by construction (`dockerAttachmentMode` reports every non-Linux host read-only), not checked at each launch.
  Date/Author: 2026-12-15, implementer.

- Decision: the Docker transcript test compares the two forms on status, on every engine call that changes something, and on what is left; not on what a command prints or on the inspections and listings it makes first.
  Rationale: the `sh` close and stop scripts word their refusals differently from the shared PowerShell steps, print engine output the steps discard, and inspect where the steps list. Those differences do not change what happens to the engine. One status differs on purpose: a foreign temporary volume is refused with 1 by the `sh` close script and 2 by the shared step, so that scenario is left to the Podman transcript, which covers the step.
  Date/Author: 2026-12-15, implementer.

- Decision: the tests of the Docker `sh` scripts (`executeWithFakeDocker`, the retirement test) strip a command's Windows form.
  Rationale: they are about the script and its fake `docker`, and on Windows `OnThisHost` would otherwise run the PowerShell form against a fake that only knows the script's calls.
  Date/Author: 2026-12-15, implementer.


## Outcomes & Retrospective

The built-in `docker` target works on native Windows with Docker Desktop's Linux engine, to the extent verified above: one Windows 11 computer, Docker Desktop 29.10.1, the `muse` profile, no attached directory in the session (the smoke test attaches one read-only). A Docker target on an SSH host is unchanged and still runs the scripts. The whole `targets`, `core` and `setup` test packages passed on Windows, and `go vet` for Linux, macOS and Windows. Resume and destroy needed no change beyond the five sites. Moves between two Docker targets on a Windows computer and a session with a real attached directory were not tried.


## Context and Orientation

A "host step" is work the controller does on the computer that runs the container engine, as opposed to inside a container (`docker exec`, which stays `sh`). A command carries its Windows form with `CommandSpec.WithWindowsHostSteps`; `OnThisHost` swaps it in on Windows only, and SSH hosts always keep the script. The Docker sites are in `go/internal/targets`:

- `targets_container.go`: `dockerContainerRun`, the launch.
- `targets_cleanup.go`: `StopContainerPlan` (`dockerStopContainerScript`), `closePlanScoped` for `TargetsTargetLocatorLocalDocker` (`localDockerCloseScript`), and `CleanupTargetIsConfirmedAbsent`.
- `targets_recovery.go`: `TargetRecoveryPlan`, the `docker` existence check.
- `targets_bootstrap.go`: `InitializeContainerHome` already passes its engine.
- `targets_provision.go`: the setup smoke test composes the close plan's steps.
- `go/internal/core/targets.go`: `ProvideTargetEnvironmentSecrets` wraps a launch in `sh` to read secrets from stdin and, on Windows, runs the command's own host steps after reading them; a command with none becomes a `HostExec` of its program. A Docker launch had none and its program is `sh`, which is the `sh: command not found` the user saw.


## Plan of Work

Milestone 1. Add `Engine` to `HostLaunch`, `HostContainerExists`, `HostStopContainer`, `HostRemoveContainer`, `HostRemoveVolume` and `HostConfirmAbsent`, and `ExecUser` to `HostLaunch` (Docker runs the `/tmp` fix as user 0). `drivesPodman` becomes true only for the Podman engine, so no Podman connection is chosen for Docker. Make every function of `host-steps.ps1` run `$Step.engine`, and word its messages with the engine's name. Give Podman's constructors `Engine: "podman"`. Give the five Docker sites their Windows forms: launch as `HostLaunch`; stop as `HostStopContainer`; close as `HostRemoveContainer`, `HostRemoveVolume` of the temporary volume and, when asked, `HostRemoveTree` of the Git snapshot; absence as `HostConfirmAbsent`; existence as `HostContainerExists`.

Milestone 2. Add `TestDockerHostStepsDoWhatTheHostScriptsDoGolden` beside the Podman test: the same fake engine installed as `docker`, one transcript for the `sh` form and, on Windows, the PowerShell form. Then, from `go/`, `scripts/build.sh`, and in an isolated instance on Windows with Docker Desktop running: `mj --instance windocker doctor --smoke`, then a session on the `docker` target that answers a prompt, stops, resumes and is destroyed.

Milestone 3. Replace "Containers through Docker Desktop's Linux engine have not been verified end to end yet" in `docs/src/content/docs/install.md` with what was verified, and add a Docker Desktop section where the Podman docs describe native Windows.


## Concrete Steps

From `go/`: `scripts/go-dev test ./internal/targets -run <filter> -count=1`, `go vet` (also with `GOOS=linux` and `GOOS=darwin`), `gofmt -l`, `golangci-lint run ./...`, and `scripts/build.sh`. Test with `env -u MJ_CONFIG_DIR -u MJ_DATA_DIR -u MJ_SESSION_ID mj --instance windocker ...`, and stop that daemon afterwards. Commit to the current branch and push to `origin/master`, merging when rejected.


## Validation and Acceptance

On Windows with Docker Desktop running, in an isolated instance: `mj doctor --smoke` passes for the `docker` target; a session on it answers a prompt, stops, resumes and is removed, leaving no container or volume (`docker ps -a` and `docker volume ls` show nothing labelled `dev.mj.managed=true`). The transcript test passes on Linux and on Windows.


## Idempotence and Recovery

All changes are code. Test sessions live in the isolated instance and can be removed with `mj --instance windocker destroy`.
