# Brief: replaying Rust commits into the Go build

Read `.agents/plans/go-port.md` first, sections "How to work" and "Test
fidelity rules", then `.agents/docs/go-port/core-brief.md` for the translation
rules (which Go package replaces which Rust library, naming, serde, tests).
This brief adds the rules for one job: bringing `go/` forward by replaying the
Rust commits it has not seen yet.

Rust's mj-cli glob-imports mj_daemon::pollers. In Go, any newly used
pollers type or helper referenced by cli belongs in go/internal/daemonfeed,
which imports only client, core, sessionruntime, and targets among workspace
packages. Operations requiring daemon-private state go behind cli.DaemonHooks,
wired by go/cmd/mj. Never add an internal/cli to internal/daemon import;
a CI test enforces this boundary. The logfmt package is also an exception to
the one-package-per-crate rule.

## What a replay is

`go/RUST_TARGET` names the Rust commit the Go build is meant to match
(`target`) and the Rust commit whose changes are all in `go/`
(`replayed-through`). `go/scripts/rust-replay.py` lists what lies between them
as steps. A step ends at one Rust commit, its tip; after the step, `go/` must
match the Rust tree at that tip. A step holds one Rust commit, or, when its
tip is a merge, the commits the merge brought in. The script lists only
commits that touch something `go/` has, and for each one the files that
matter and the Go files that port them.

Each listed Rust commit becomes exactly one Go commit, in the listed order.
Order matters: never skip ahead. If you cannot finish a commit, stop there and
report.

## Where the Rust source is

The working tree's Rust files are at the target, newer than the commit you are
replaying. Never read Rust from the working tree. Read it from the commit:

    git show <sha>                     the commit, for its message and whole diff
    git show <sha> -- <path>...        the diff of the files that matter
    git show <sha>:<path>              a file as of that commit
    git diff <previous>..<tip> -- <path>...   a step's net change

For searching, the coordinator keeps a detached checkout at
`/tmp/goport/rust-ref`. Move it to the commit you are on with
`git -C /tmp/goport/rust-ref checkout -q --detach <sha>` and search there. Only
the one writing agent may move it.

## Replaying one Rust commit

1. Read the whole commit to understand what it does and why. Then take the
   files the worklist names. Find further Go files of a Rust file with
   `grep -rln "<rust path>" go --include=*.go`.

2. Make the same change in Go. The worklist marks why each file matters:

   - `ported`: Go files name this Rust file. Translate the diff into them,
     code and tests, keeping doc comments in step with the Rust ones.
   - `copy`: the Go tree holds a copy of this fixture, golden file or asset.
     The copy must end each step byte-identical to the Rust file at the
     step's tip. When the commit is its own step, write the file as of the
     commit over the copy (`git show <sha>:<path> > <copy>`). When a merge
     brought the commit in, the commit's own file comes from an older base
     and may undo other changes: take the file from the step's tip
     (`git show <tip>:<path>`) in the step's last commit that touches it.
     When the Go copy is already ahead of the tip, because an
     `already-applied` commit changed it, apply the commit's diff to the copy
     instead and say so in the commit body. Delete the copy when the commit
     deletes the file; keep a copy whose Rust file stays, even when nothing
     reads it any more. Never edit a copy to fit Go output. Do not run
     `go/scripts/sync-assets.sh` during the replay; it copies from the
     working tree, which is at the target.
   - `new-file`: a new fixture or asset in a ported crate. Copy it into the
     package's `testdata/` (test-only) or `data/` (read at run time), laid out
     as that package's existing copies are.
   - `unnamed`: a Rust file no Go file names. A new module becomes a new Go
     file named by the core-brief rules, starting with
     `// Port of <rust path>.` A change to `lib.rs`, `mod.rs`, `main.rs` or
     `build.rs` is usually only module wiring; port what has a Go
     counterpart. A change to a Rust test module that was never ported is not
     ported now: list it under "Not ported".
   - `version`: the workspace version. Set `PackageVersion` in
     `go/internal/core/worker_build.go`. Since #1903 the release commit sets
     it itself (release.toml's hook runs `scripts/sync-go-version.sh`), so it
     is usually already there; never set it lower than master has it, because
     released Go archives must report their tag's version.
   - `read-in-place`: a Go test reads this file from the repository, where it
     is already at the target. Nothing to copy. If such a test fails only
     because the file is ahead of the code, say so in your report and leave
     the test alone.

3. Rules that decide the hard cases:

   - Tests: port every test the commit adds, changes or removes, with the
     same inputs and the same assertions. The plan's "Test fidelity rules"
     list what a reviewer rejects. Keep `Hard-won:` markers. When the commit
     changes a Rust test whose Go port turns out to be missing a part, port
     the whole test.
   - Test-only items: a Rust item under `#[cfg(test)]` goes in a `_test.go`
     file of the package, not in the production file.
   - Rust itself red: when a Rust test or golden file is wrong at the commit
     you are on and a later Rust commit corrects it, keep the Go side as
     Rust has it and let the Go test fail. Name the Rust commit that
     corrects it in the commit body and in your report. If you find it only
     after the commit is pushed, name it in your report; the coordinator
     records it in the plan's list of tests red until a later Rust commit.
   - Declarations only: where the Go body is `panic("unported: ...")`, keep it
     unported. Keep the declarations in step with Rust: add, rename and remove
     functions, types and constants, and change signatures, giving new
     functions the same unported panic. Do not port the tests of unported
     code.
   - Unported crates: skip the parts of a commit that land in Rust files no
     Go file names in `mj-daemon`, `mj-controller`, `mj-server`,
     `mj-session-runtime`, `mj-review-host` and `mj-setup`. When a commit
     moves code between crates, the Go code moves to the matching package and
     keeps its Go names.
   - Shared formats: relay protocol numbers and frames, store schema and
     migrations, archive and checkpoint formats, config keys and JSON shapes
     must come out byte for byte as Rust writes them. Port them exactly. A Go
     decoder must accept everything serde accepts; never make one stricter
     than Rust. Where the commit you replay adds or changes a type, make its
     Go decoder require the fields serde requires, as the neighbouring code
     does. Do not go looking for other decoders that accept malformed input
     serde rejects: that is a known gap with its own planned fix (see the
     plan), not part of a replay.
   - Library and std behaviour: when Go must reproduce what a Rust crate
     or std does (an escaping rule, a decoder's tolerance, an ordering), read
     that crate's source in the offline cargo registry or the toolchain's std
     source, and where the bytes matter compile a small Rust program and
     compare outputs. Reviews found defects where a port assumed the
     behaviour (`OsStr` Debug escaping `'`; reqwest decoding past the first
     compressed stream).
   - A new Rust dependency: use the Go equivalent from the plan's table. Add a
     Go module only when the commit needs one, and name it in your report.
   - Already there: an earlier Go commit may have carried part of this change.
     Check it is complete, add what is missing, and say so in the commit body.
   - Merges: a commit that came in through a merge was written against an
     older parent. Where `go/` already has the other side's changes, apply
     what the commit intends so the result matches the Rust tree at the
     step's tip.
   - Go-only helpers: a helper with no Rust counterpart that sits beside code
     the commit removes moves to the file of the code that still uses it, or
     goes when nothing does.
   - Differences from Rust made on purpose are explained in a comment where
     they are (for example `claimPendingForDispatch` in the worker, which
     closes a race Rust's two lock holds leave open). Keep them when a commit
     changes the code around them, and say so in the commit body.
   - A defect you find in existing Go code that the commit does not touch:
     report it, do not fix it in the replay commit.

4. Build and test once per batch, not per commit. Write the Go for every
   Rust commit of the batch first, committing each as its own Go commit, with
   no vet or test in between; run `gofmt -w` on the files you touched. When a
   commit rewrites one package heavily, `go -C go build ./internal/<pkg>/` on
   that package alone (seconds) keeps compile errors from piling up across
   commits; do not build the whole module. Every `go build` recompiles most of the module, because almost
   every commit touches `go/internal/core`, which every package imports; one
   build takes about a minute, and building after every commit cost a third
   of a batch's time. When the batch's code is written, from the repository
   root with `LC_ALL=C.UTF-8 LANGUAGE=en` set, run once:

       gofmt -l go/internal go/cmd            must print nothing
       go -C go/scripts/fmacheck run . ../..  must print nothing (see below)
       go -C go build ./...
       go -C go vet <the packages the batch changed>
       go -C go test <the packages the batch changed, and those that use an
                     exported name you changed>

   The packages `worker` and `store` are slow (`worker` takes about ten
   minutes, Go's default test timeout); for those, pass `-run` with the tests
   the batch touches and the tests of the functions it changes, in one
   invocation per package; never run them whole. `tui` takes about two
   minutes since `SnapshotMap` stopped copying itself on every edit; run it
   whole, with `TZ=UTC`. The coordinator runs worker and store whole on your
   pushed commits in a separate checkout and sends you failures. Do not
   stress-test or investigate flaky tests inside a batch; report them. Fix what
   the batch run finds in follow-up commits titled
   `go port: fix <what> (rust <sha>)`, then rerun only the failing tests.

   `fmacheck` lists floating-point products Go may fuse with an addition or
   subtraction (arm64, and amd64 at GOAMD64=v3), where Rust always rounds the
   product first. Wrap each in a conversion to its own type,
   `float64(x*y) + z`; `run . -fix ../..` does it for you. This holds for
   test files too.

   Run any command that may take longer than two minutes with a longer tool
   timeout or in the background, so it does not hang until the tool's
   default timeout.

   Run tests through `go test`, never by running a `go test -c` binary
   directly: tests that start Python helpers need the environment the `go`
   shim sets up, and fail without it. A temporary detached worktree under
   `/tmp` is fine for comparing behaviour before and after your change;
   remove it when you are done.

   A test must pass because the code is right. Never weaken, skip or delete a
   test to get there. The coordinator's prompt lists tests that already
   failed before your batch; do not count those, and do not add to them.

5. At the last commit of a step, check the step as a whole: read
   `git diff <previous>..<tip>` for the files that matter and confirm the Go
   files now say the same thing, including anything the merge itself
   resolved. Put any correction in that last commit. Then set
   `replayed-through` in `go/RUST_TARGET` to the step's tip, in that same
   commit. A step with nothing to replay needs no commit: the next step's tip
   covers it.

6. Commit only the files you changed (`git add <paths>`, never `git add -A`):

       go port: <Rust subject> (rust <first 9 digits of the sha>)

       <What changed in Go, in one to five lines.>
       <Not ported: what, and why. Omit when there is nothing.>

       Co-Authored-By: <the Claude model you run on> <noreply@anthropic.com>

   Every listed Rust commit gets its Go commit, so `git log --grep` finds it.
   When a commit needs no Go change (a Rust-only refactor, a comment in
   unported code), commit with `--allow-empty` and say why in the body.

7. Push after every commit: `git push origin HEAD:master`. The owner wants
   work pushed as it is made, not held for the end of a batch; CI does not
   build `go/`, and the batch's build and test run (step 4) checks the result,
   with fixes pushed the same way. When the push is refused because master
   moved, run `git fetch origin` and `git merge --no-edit origin/master`,
   then push again. Never rebase and never force a push. The merge brings in
   only other people's changes; if it conflicts under `go/`, stop and
   report.

## Limits

Edit only files under `go/`. Do not edit Rust, the plan, or this brief. Do not
create or change branches, rebase, force a push, stash, or amend a commit
once it is pushed. Do not start `mj`, a daemon or a worker, and make no
model calls. Follow the subprocess, path and test rules in `AGENTS.md`.

## Report

End with, for each Rust commit in order: the Go commit, the packages tested
and the result, anything not ported and why, and anything surprising (a Go
defect, a place where `go/` did not match Rust before the commit, a
dependency added). Say plainly where you stopped if you did not finish.

## Reviewing a batch

A reviewer did not write the batch and changes nothing. For each Go commit of
the batch, compare the Go change with the Rust commit it names
(`git show <go sha>` against `git show <rust sha>`): is every part of the Rust
change that lands in ported code present and translated correctly, and is
each added or changed Go test as strong as its Rust original by the plan's
"Test fidelity rules"? A Go decoder that rejects input serde accepts is a P1.
One that accepts malformed input serde rejects (a missing required field, a
`null` where serde wants a value) is the known gap the plan tracks: report it
as P3 unless the commit under review introduced that type. Report findings by severity with file and line, the
Rust lines they differ from, and what the fix is. Report nothing you have not
checked against the Rust source.
