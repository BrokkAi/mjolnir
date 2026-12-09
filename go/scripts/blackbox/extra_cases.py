#!/usr/bin/env python3
"""Write the handwritten command lines of the CLI surface comparison.

Every command line here fails in clap's parser or validator in the Rust
build (a conflict, a missing required argument, a refused value), so nothing
runs. Usage: extra_cases.py OUT.json
"""
import json
import sys

lines = """
go --path /x zzz-folder
go zzz-folder --path /x
simple --path /x zzz-folder
go ""
go --path ""
migrate dest --skip-history --include-history
migrate dest --include-history --skip-history
migrate --include-history --skip-history
migrate
migrate --ssh-arg -oFoo=bar --ssh-arg --weird --source-ssh-arg -- --zzz-guard
migrate --ssh-arg
upgrade-container --session s --acknowledge-writable-layer-loss --cancel
upgrade-container --cancel --acknowledge-writable-layer-loss
upgrade-container
upgrade-container --cancel
move --session s --cancel --target t
move --session s --cancel --profile p
move --session s --cancel --cpus 1 --memory-gib 2
move --session s --target t --cancel
move --session s --profile p --target t --cancel
move --session s --cpus 1 --memory-gib 2 --clear-resources
move --session s --clear-resources --memory-gib 2 --cpus 1
move --session s --cpus 1
move --session s --memory-gib 2
move --session s --subagent-oracle-effort high
move --session s --subagent-oracle-effort high --cpus 1
move
move --cancel
move --session s --oracle zzz
move --session s --oracle enable
move --session s --oracle disable
move --session s --oracle ""
move --session s --cpus 0
move --session s --cpus x
move --session s --cpus -1
move --session s --cpus 99999999999999999999999
move --session s --cpus +3 --memory-gib 0
move --session s --cpus ""
move --session s --queue zzz
move --session s --skip ""
move --session s --json=1
move --session s --json --jso
move --session s --target t --targe
move --sesion s
login --setup-token --method x
login --setup-token --cli
login --cli --method x
login --method x --cli
login --setup-token --cli --method x
login --cli --setup-token --method x
ui show s --right --below
ui show --right --below
ui show --below --right s
ui show
ui show a b
ui pane
ui pane sessions
ui pane zzz 10
ui pane sessions zzz
ui pane sessio 10
ui pane -- sessions
ui settings
ui
ui zzz
ui shwo
acp --at abc
acp --on-exit zzz
acp --on-exit kee
acp --on-exit ""
acp --bundle b --at
ec2 create
ec2 create --cpus 1 --memory-gib 1
ec2 create t3 --type t3 --cpus 1 --memory-gib 1 --zone z
ec2 create t3 --cpus 1 --memory-gib 1
ec2 create t3 --cpus 1 --memory-gib 1 --region r --spot-max-price 1
ec2 create t3 --cpus 0 --memory-gib 1 --region r
ec2 create t3 --cpus 1 --memory-gib 0 --region r
ec2 create t3 --cpus 4294967296 --memory-gib 1 --region r
ec2 create --runtime zzz
ec2 create --runtime nitr
ec2 create t3,t4 --cpus 1 --memory-gib 1 --disk-gib x --region r
ec2 create t3 --cpus 1 --memory-gib 1 --region r --disk-gib -1
ec2 create t3 --type t4
ec2 create --type t4 --type t5 t3 --region a,b --zone c
ec2
ec2 destroy
ec2 tune
ec2 lis
new --no-later-history
new --model m --profile p
new --profile p --model m
new --subagent-oracle-effort high
new --oracle zzz
new --cpus 0
new --memory-gib x
new --project-directory ""
new --prompt-file ""
usage
usage --session s --parent p
usage --parent p --session s
usage --parent p --after-seq 1
usage --parent p --limit 1
usage --parent p --limit 1 --after-seq 2
usage --session s --after-seq x
usage --session s --after-seq -1
usage --session s --limit x
usage --session s --limit 99999999999999999999999999
usage --json
fetch --session s --path p --stdout --json
fetch --session s --path p --json --stdout
fetch --session s
fetch --path p
fetch
sessions --session s --target t
sessions --target t --session s
sessions --session s --host h
sessions --host h --target t --session s
stop-task --session s
stop-task --session s t --all
stop-task --session s --all t
stop-task t
stop-task
suspend --history-only --without-checkpoint
suspend --history-only --fix-blockers
suspend --fix-blockers --dry-run
suspend --fix-blockers --without-checkpoint
suspend --fix-blockers --history-only --without-checkpoint --dry-run
daemon stop --discard-untracked
daemon stop --discard-untracked --force
daemon stop --zzz
daemon
daemon zzz
daemon sto
daemon endpoint
daemon afk
daemon afk zzz
daemon fence
daemon fence --to
daemon -- stop
resume
resume --session s --history h
resume --history h --session s
resume --queue zzz --session s
github-token
github-token --owner o --repo a/b
github-token --repo a/b --owner o
export
export --session s --kind branch
export --session s --kind zzz
export --kind branch
export --session s --kind bundl
import
import zzz
import claude
import claude --session a --latest
import claude --latest --session a
import agy
transcript
transcript --session s --role zzz
transcript --session s --limit x
transcript --session s --after x
wait
wait --session s --timeout x
prompt
prompt --session
respond
respond --session s
put-file
put-file --session s --path p
put-file --session s --path p ""
diff
destroy
notices --limit x
set-config
events --after-seq x
events --workspace-id
models --profile
quota --profile
hosts --host
review
review start
review show
review status
mcp
mcp add
mcp add ctx
mcp add --
mcp add ctx --env
mcp add ctx --env --env npx
mcp add ctx --env -- npx
mcp add ctx -i
mcp add ctx --instance --no-splash npx
mcp add --bogus ctx npx
mcp add -x
mcp add ctx --no-splash=1 npx
mcp add ctx -h npx
mcp add ctx --help npx
mcp add ctx --env K=V -h
mcp remove
mcp remove a b
mcp list --json --json
mcp list zzz
image
image base
image base --base b
image base --platform p
image build --path ""
workspaces zzz
workspaces create
workspaces create a b
workspaces list zzz
workspaces --zzz
doctor zzz
doctor instructions --platform zzz
doctor instructions --platform
setup --platform zzz
recover
recover zzz
recover adopt
recover destroy
daemon-run --zzz
daemon-wait-exit
daemon-wait-exit --exit-dir
daemon-wait-exit --exit-dir ""
daemon-wait-exit --exit-dir d
daemon-wait-exit --exit-dir d --launch-id
daemon-wait-exit --exit-dir d --clean-environment --clean-environment
daemon-wait-exit --exit-dir d --launch-id a --launch-id b
daemon-wait-exit --exit-dir d --exit-dir e
daemon-wait-exit --keep-env
daemon-wait-exit prog --exit-dir d
migrate-pin
migrate-pin --db
migrate-pin --db ""
migrate-receive --data-dir
migrate-receive --zzz
--instance
-i
--instance=
--workspace
--workspace w --workspace x
--workspace w sessions --workspace
--no-splash --no-splash
--no-splash sessions --no-splash --no-splash
--instance a sessions --instance b --instance c
-i a -i b
-ia -ib
-i=a --instance
--no-splash=true
--no-splash=
--help=x
--version=x
-V=x
-hV
-Vh
-h=x
--instance a --help
--instance a -V sessions
sessions -V
sessions --version
sessions --workspace
sessions --workspace w --workspace x
sessions --json --json
sessions extra
sessions -- extra
sessions -- --json
sessions -j
sessions -hj
sessions --json=
sessions --all=true
sessions --al
sessions --jso
sessions --wrkspace
sessions --session
--json sessions
--session s sessions
--limit 3 transcript --session s
--platform x doctor instructions
--zzz sessions
--to x daemon fence
--exit-dir d
sessions sessions
SESSIONS
session
sesions
sessionss
transcrip
api
api-inf
config
logs
completions
completion
help zzz
help sessions zzz
help daemon zzz
help daemon stop zzz
help help
help help help
help help zzz
help -h
help --help
help daemon help
help daemon help help
help daemon help zzz
help import agy
help checkpoint
help daemon-run
daemon help
daemon help stop
daemon help help
daemon help help help
daemon help zzz
daemon help afk on
daemon help afk help
daemon afk help
daemon afk help on
daemon stop help
ui help
ui help show
ui help pane zzz
import help
import help agy
import help claude zzz
-
-- --
-- sessions
-- help
--- sessions
---
--=x
-=
-
- sessions
"" sessions
sessions ""
""
"  "
-é
--é
sessions --é
sessions -é
"help sessions"
"""

env_cases = [
    # An environment value is read once the command line has parsed, so an
    # invalid one is refused before anything runs.
    ("env-no-splash-1", ["sessions"], {"MJ_NO_SPLASH": "1"}),
    ("env-no-splash-yes", ["sessions"], {"MJ_NO_SPLASH": "yes"}),
    ("env-no-splash-empty", ["sessions"], {"MJ_NO_SPLASH": ""}),
    ("env-no-splash-TRUE", ["sessions"], {"MJ_NO_SPLASH": "TRUE"}),
    ("env-no-splash-tru", ["daemon", "status"], {"MJ_NO_SPLASH": "tru"}),
    ("env-no-splash-bad-root", [], {"MJ_NO_SPLASH": "garbage"}),
    ("env-no-splash-bad-with-flag", ["--no-splash", "sessions"], {"MJ_NO_SPLASH": "garbage"}),
    ("env-no-splash-bad-flag-at-sub", ["sessions", "--no-splash"], {"MJ_NO_SPLASH": "garbage"}),
    ("env-no-splash-bad-help", ["sessions", "--help"], {"MJ_NO_SPLASH": "garbage"}),
    ("env-no-splash-bad-unknown", ["sessions", "--zzz"], {"MJ_NO_SPLASH": "garbage"}),
    ("env-no-splash-bad-missing-subcommand", ["daemon"], {"MJ_NO_SPLASH": "garbage"}),
    # A valid one counts as an argument given: a command that needs a
    # subcommand reports it missing instead of printing its help.
    ("env-no-splash-true-missing-subcommand", ["daemon"], {"MJ_NO_SPLASH": "true"}),
    ("env-no-splash-false-missing-subcommand", ["daemon"], {"MJ_NO_SPLASH": "false"}),
    ("env-instance-missing-subcommand", ["daemon"], {"MJ_INSTANCE": "bbx-env"}),
    ("env-instance-empty-missing-subcommand", ["daemon"], {"MJ_INSTANCE": ""}),
    ("env-instance-missing-required", ["resume"], {"MJ_INSTANCE": "bbx-env"}),
    ("env-instance-and-flag-missing-required", ["resume", "--instance", "bbx-flag"], {"MJ_INSTANCE": "bbx-env"}),
    ("env-instance-conflict", ["usage", "--session", "s", "--parent", "p"], {"MJ_INSTANCE": "bbx-env", "MJ_NO_SPLASH": "true"}),
    ("env-instance-help", ["--help"], {"MJ_INSTANCE": "bbx-env", "MJ_NO_SPLASH": "true"}),
    ("env-instance-help-sub", ["sessions", "-h"], {"MJ_INSTANCE": "bbx env", "MJ_NO_SPLASH": ""}),
    ("env-instance-unknown", ["sessions", "--jsno"], {"MJ_INSTANCE": "bbx-env"}),
    ("env-instance-attached", ["sessions", "--json=1"], {"MJ_INSTANCE": "bbx-env"}),
    ("env-both-ui", ["ui", "show"], {"MJ_INSTANCE": "bbx-env", "MJ_NO_SPLASH": "false"}),
]


def split(line):
    import shlex
    return shlex.split(line)


cases = []
seen = set()
for number, line in enumerate(l for l in lines.split("\n") if l != ""):
    if line in seen:
        continue
    seen.add(line)
    cases.append({"label": f"extra-{number:03d}", "args": split(line)})
for label, args, env in env_cases:
    cases.append({"label": label, "args": args, "env": env})
json.dump(cases, open(sys.argv[1], "w"), indent=1)
print(len(cases), "extra cases")
