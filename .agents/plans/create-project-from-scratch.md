# Create a new project from scratch when starting a session

This ExecPlan is a living document. The sections `Progress`, `Surprises & Discoveries`, `Decision Log`, and `Outcomes & Retrospective` must be kept up to date as work proceeds. It is maintained in accordance with `.agents/PLANS.md`.

## Purpose / Big Picture

Before this change a person could only start a session on code that already existed: a container session needed an existing Git repository, and a session that runs directly on a machine needed an existing folder. Starting something new meant leaving Mjolnir, creating a repository on GitHub, cloning it, and coming back. After this change the New session screens, in the terminal and in the web viewer (which the desktop app shares), can create the GitHub repository themselves. For a container the new repository becomes the session's project. For this computer or an SSH machine the new repository is also cloned into the folder the person names, and the session starts there.

To see it, open New session, pick a container target, and choose the `New` tab in "Choose a project"; or pick a target that runs directly on a machine, type a folder that does not exist yet, and tick "Create a new GitHub repository here".

## Progress

- [x] (2026-12-17) Read the project picker, bundle creation, directory validation and their web counterparts; settled the design below.
- [x] (2026-12-17) Shared types, GitHub repository creation, host clone, and `POST /api/v1/projects/create`.
- [x] (2026-12-17) Terminal: `New` tab and the directory step's checkbox.
- [x] (2026-12-17) Web viewer: the same two places.
- [x] (2026-12-17) Translations, documentation, tests and the isolated-instance check.
- [x] (2026-12-17) Review and push.

## Surprises & Discoveries

- A daemon started for a client gets a fixed system `PATH` and not the client's environment, so a stand-in `gh` on the client's `PATH` is ignored and the real one runs. Start `mj --instance new-project-test daemon-run` directly, with the stand-in first on `PATH` and an empty `GH_CONFIG_DIR`, and read `/proc/<pid>/environ` before sending a request.
- A repository name that starts with `-` would reach `gh` as a flag, so such names are refused.

- The review of the first version found ways to lose the recovery path: a clone cut off by the deadline left a filled folder, an SSH machine without an HTTPS login could never clone, and an offer to use an existing repository survived a change of folder. The decisions below marked "after review" answer them.
- A bare `owner/name` passed to project creation is first read as a path relative to the daemon's working directory, so the created repository is saved by its URL.

## Decision Log

- Decision: Create the repository with the GitHub CLI (`gh`) login of the computer the daemon runs on, for every target. Rationale: the project picker already lists repositories with that login, a container has no login before it exists, and an SSH machine often has no `gh`. Date: 2026-12-17.
- Decision: Ask GitHub to add a README. Rationale: an empty repository has no default branch, and a container session refuses to start from one ("the network remote has no usable default branch"). Date: 2026-12-17.
- Decision: Clone with `gh repo clone` on this computer and with the machine's own Git over SSH. Rationale: bare SSH targets use the host's GitHub configuration by rule, and the same Git runner already works for Windows hosts. Date: 2026-12-17.
- Decision: Check everything about the folder and the machine before creating the repository, and never delete a repository. Rationale: creation cannot be rolled back safely. When a later step fails, or the name is taken, the refusal carries the code `github_repository_exists` and each surface offers "Use the existing repository", which repeats the request with `use_existing`. That one path covers a taken name, a failed clone and a lost reply. Date: 2026-12-17.
- Decision: New repositories are private unless the person ticks "Public". Rationale: publishing is the choice that cannot be taken back. Date: 2026-12-17.
- Decision: No `mj new` flag in this change. Rationale: the request is about the interactive flow; the HTTP route serves scripts. Date: 2026-12-17.
- Decision (after review): Clone into a `.mj-new-project-*` folder inside the project folder, made before the repository is created, and move the result up. Rationale: it proves the folder can be written to before anything irreversible, and a clone that is cut off leaves nothing a later attempt would refuse. Date: 2026-12-17.
- Decision (after review): Before creation, ask the SSH machine's own Git with `git ls-remote` whether it has a GitHub login, over HTTPS and then SSH, and clone with the URL that answered. GitHub says "Repository not found" to a login it knows and asks for one otherwise. Rationale: only that machine's Git knows its helpers, keys and URL rewrites, and the same call works through the Windows helper. Date: 2026-12-17.
- Decision (after review): The choices that decide where the repository goes are locked while it is created, in both surfaces. Rationale: the answer then always fits the draft. Date: 2026-12-17.
- Decision (after review): One creation owns a folder at a time, by target and path, in the daemon. Rationale: a creation outlives a disconnected client, so a retry could otherwise clone into the folder the first is finishing. Date: 2026-12-17.
- Decision (after review): No separate time limit on each GitHub sign-in check. Rationale: it would guard against a machine whose HTTPS hangs while its SSH works, which nobody has seen; the whole operation has its limit. Date: 2026-12-17.
- Decision (after review): A Windows SSH host that lacks the helper gets it while the request holds its upgrade admission, as the directory check of the New session screens already does. Date: 2026-12-17.

## Outcomes & Retrospective

Both New session screens can create a GitHub repository: as the saved project of a container session, or cloned into a folder on this computer or an SSH machine. In an isolated instance with the stand-in `gh`, the route created and saved a project, refused the taken name with the code, accepted it with `use_existing`, cloned into a new local folder, and refused a filled one.

Not shown: a repository created on the real GitHub, and a Windows SSH host. On Windows any existing folder is refused, even an empty one, because the host helper does not tell the two apart, and Git clones straight into it, so a clone cut off there leaves a folder that the person has to remove or avoid. An SSH machine signed in to a different GitHub account than the daemon's `gh` passes the sign-in check and fails at the clone, because GitHub does not tell the two cases apart; the repository can then be used once that login has access.

## Context and Orientation

The daemon is the background process that owns sessions and serves the HTTP API. A "bundle" is a saved project: one or more Git repositories that a container session clones. A "bare" target runs the agent directly on a machine, this one or one reached over SSH, in a folder there; it takes a directory rather than a bundle.

`go/internal/core/project_picker.go` holds request and response types shared by the daemon, its client package and the terminal. `go/internal/mjimport/project_picker.go` runs `gh` for discovery. `go/internal/controller/controller_worktree.go` resolves a project directory on a target. `go/internal/server/server_handlers.go` holds the HTTP handlers, `server_api_subagent_backend.go` the interface they call, and `go/internal/daemon/server_runtime_api.go` its implementation. `go/internal/client/http_projects.go` is the client side.

In the terminal, `go/internal/tui/wizards_projects.go` is the "Choose a project" step and `renderNewWizardProjectDirectory` in `wizards_render.go` the directory step. They only edit the draft and return actions; `go/internal/cli/dashboard_actions.go` runs an action in the background and `dashboard_io.go` applies its reply. The web screen is `web/src/features/new-session/NewSessionView.tsx`.

## Plan of Work

Add `core.CreateProjectRequest` (`repository`, `public`, `use_existing`, and `target_id` with `directory` for a bare target) and `core.CreatedProject` (`repository` as `owner/name`, plus `project` or `directory`). In `mjimport/project_create.go` add the `gh` work: create the repository, or look up an existing one. In `controller/controller_create_project.go` add the operation that checks the folder, creates the repository and clones it. The daemon then saves the bundle when there is no directory. The route is `POST /api/v1/projects/create`; like bundle creation it finishes even if the caller disconnects and is refused while an upgrade waits. Errors are refusals worded in the caller's language; raw `gh` or Git clone output is never returned or logged, because it can hold account details.

Then add the two terminal forms and the two web forms, each with a name, a "Public" checkbox and, after a refusal with the code above, the "Use the existing repository" action. On a bare target an empty name means the folder's own name. After success the terminal directory step runs its normal validation on the new folder.

## Concrete Steps

From the repository root, build with `go/scripts/build.sh`, run focused tests with `go/scripts/go-dev test ./internal/<pkg> -run <filter> -count=1`, refresh catalogs with `go -C go/scripts/l10ncheck run . -update ../..` and `npm --prefix web run l10n -- --update`, and fill every empty entry.

## Validation and Acceptance

An end-to-end test drives the real operation with a stand-in `gh` and real Git: a new folder is cloned with one commit; a folder with files is refused before GitHub is asked; a taken name is refused with the code and succeeds with `use_existing`; a failed clone reports that the repository exists. Golden renders show both terminal forms. A web test drives both forms against a fake API. By hand, in an isolated instance (`--instance new-project-test`) with the stand-in `gh` first on the daemon's own `PATH` (see Surprises), the HTTP route answers with the project or the directory.

## Idempotence and Recovery

Nothing is deleted on failure. Repeating a request whose repository was already created is refused with `github_repository_exists`, and repeating it with `use_existing` completes the remaining steps.

## Interfaces and Dependencies

No new dependencies, stored formats or database changes. The daemon needs `gh`, logged in, as project discovery already does.
