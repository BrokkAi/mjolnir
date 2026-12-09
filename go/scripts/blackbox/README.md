# Black-box comparison of the Rust and Go builds

The scripts in `go/scripts/parity/` read source. These run the two builds.
Each one gives the Rust `mj` and the Go `mj`, built at the same commit, the
same input and compares what a person or a client gets back: standard
output, standard error, exit status, files written, HTTP status, headers
and bodies. Rust's answer is the specification. A difference is a Go defect
unless it names the build (`mj --version` prints `(rust)` or `(go)`) or
comes from timing.

None of them uses a model or a login. They never touch the default
instance: every `mj` runs with a clean environment, its own scratch `HOME`
and XDG directories under `--out`, and the named instance `bbx-run` (the
command-line check gives each build private `MJ_CONFIG_DIR` and
`MJ_DATA_DIR` instead, and starts no daemon). Each script stops the daemons
it starts and prints any process left running from its scratch directory.

Build first:

```sh
cargo build -p brokk-mjolnir -p brokk-mj-worker
go/scripts/build.sh
```

## Command line: `cli_surface.py`

Walks the command tree from the Rust build's `--help` and runs, for every
command, `--help`, `-h`, `help <command>`, `--version`, and usage errors:
unknown options and subcommands, near misses, a missing value, a refused
value, a repeated option, an option followed by another option, extra
positionals. Every command line either prints help or fails in clap's
parser in the Rust build, so nothing runs. Hidden commands are not in the
help and are named with `--hidden`. `extra_cases.py` writes about 360 more
command lines by hand for what the walk cannot derive: conflicts, groups,
required arguments, value parsers, the `help` subcommand, and the
`MJ_INSTANCE` and `MJ_NO_SPLASH` variables.

```sh
python3 go/scripts/blackbox/extra_cases.py /tmp/bbx-extra.json
python3 go/scripts/blackbox/cli_surface.py --rust target/debug/mj --go go/bin/mj --out /tmp/bbx-cli \
    --extra /tmp/bbx-extra.json --hidden daemon-run --hidden daemon-wait-exit --hidden migrate-receive \
    --hidden migrate-pin --hidden setup --hidden checkpoint --hidden close --hidden cancel-turn
```

The same script compares `mj-worker` (give it the worker binaries and the
hidden `worker` commands, one `--hidden "worker <name>"` each or a
`--hidden-file`) and the microVM engine (`mj-worker microvm`, through two
one-line wrapper scripts that put `microvm` before the arguments).

A command whose trailing argument takes hyphenated words (`mcp add`,
`daemon-wait-exit`, the removed commands, the engine's `run` and `exec`)
would swallow the guard option the generated command lines end with and
run; `SWALLOWS_GUARD` in the script lists them, and only their command
lines that cannot run are kept. Add a new such command there.

## Commands that need no model: `cli_run.py`

Runs one sequence of commands through each build on a fresh instance, one
build after the other, and compares every step and the files left in the
configuration and data directories (names, modes, and the contents of the
small text files).

- `--scenario fresh` (about 170 steps): no configuration file. Listing,
  workspaces, the API address and token, afk, quota, hosts, models, MCP
  servers, every session command on a session that does not exist, `new`
  with bad arguments, images, doctor, daemon status, restart, stop, fence
  and unfence.
- `--scenario config`: a configuration file that is malformed, has an
  unknown harness kind, a wrong type, a newer version, unknown keys, is
  empty or unreadable, then a valid one.
- `--scenario session` (about 70 steps): one session on the local machine
  with the OpenCode harness, never prompted: created, listed, read,
  written to, exported, restarted, suspended, resumed and destroyed, across
  a daemon restart. The daemon downloads the pinned OpenCode into the
  scratch cache; no prompt is sent, so no model runs.

`--mixed rust-cli-go-daemon` and `--mixed go-cli-rust-daemon` run the second
instance with one build's commands against the other build's daemon and
compare it with the all-Rust run. A client replaces a daemon of another
build, so for a mixed run the Go binaries must carry the Rust build's
identity. Build them into their own directory with the values the Rust
build reports (`target/debug/mj-worker worker build-id` prints the worker
inputs; the revision and commit time are those of the commit the Rust
binary was built at):

```sh
MJ_BUILD_REVISION=<full commit> MJ_BUILD_COMMIT_TIME=<its %ct> MJ_WORKER_INPUTS_ID=<worker inputs> \
MJ_BUILD_EXECUTABLE_TIME_FROM=target/debug/mj MJ_GO_OUTPUT=/tmp/go-as-rust go/scripts/build.sh
python3 go/scripts/blackbox/cli_run.py --rust target/debug/mj --go /tmp/go-as-rust/mj --out /tmp/bbx-mixed \
    --scenario session --mixed rust-cli-go-daemon
```

The summary line of each run names the build each daemon ran
(`'daemons': ['go', 'go']`), read from `/proc/<pid>/exe`. `mj doctor`
differs in a mixed run by design: it reports that the daemon is another
executable.

## HTTP API: `api_compare.py`

`routes.py` lists the daemon's routes from `mj-server/src`. `api_compare.py`
starts each build's daemon on a fresh instance and sends every route the
same requests: with the API token, without one, with a wrong one, with a
method the route does not serve, and for a route that takes a body an empty
object, no body, an unknown member, malformed JSON, an array and a
non-JSON content type; then a few real writes on the empty store and the
reads that show them. Path parameters name things that do not exist.

```sh
python3 go/scripts/blackbox/routes.py mj-server/src /tmp/bbx-routes.json
python3 go/scripts/blackbox/api_compare.py --rust target/debug/mj --go go/bin/mj \
    --routes /tmp/bbx-routes.json --out /tmp/bbx-api
```

## Reading a result

Each script writes `differences.txt` under `--out` and prints a count by
kind. What they normalise before comparing is listed in `normalise` in
`cli_run.py`: scratch paths, binary paths, ids, tokens, ports, process ids,
timestamps, build identity, load figures. Three things differ by timing and
not by behaviour, and the scripts wait for them where it matters: the web
viewer starts serving a few tens of milliseconds after the daemon answers
commands; the first host reading is sampled in the background; and
`mj destroy` returns before the session is gone. The Go `mj` starts in
about a tenth of the time of a debug Rust `mj`, so it sees those windows
where Rust's does not.

## Known differences (2026-12-09)

- A JSON body or `mj respond` answer that is JSON but does not fit its type
  is refused by both builds with the same status, but the Go text lacks
  serde_json's ` at line L column C`, the `member: ` path axum puts before
  an error inside a member, and serde's wording for a wrong type (it shows
  encoding/json's). A JSON array where a struct is expected is refused by
  Go and read as the struct's fields in order by Rust.
- A configuration value of the wrong type or an unknown variant is reported
  by Rust as `TOML parse error at line L, column C` with the line and a
  marker under the value; Go prints the message alone, and encoding/json's
  wording for a wrong type.
- The daemon's log lines differ in the target (`mj_store::database::schema`
  in Rust, `mj_store` in Go) and in which values are quoted. A failed
  daemon start quotes them to the user.
- A new session's transcript positions differ by one: the Go worker records
  the harness's `available_commands_update` before `session_opened`, the
  Rust worker after it. Both orders follow from when each worker reaches
  the open after `session/new` returns; neither holds the order.
