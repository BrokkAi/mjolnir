#!/bin/sh
# Stand in for Podman through the detached worker start. The relay itself
# is the controller fixture. The host worker is real fixture data.
set -eu
cd "$MJ_TEST_REMOTE"
# Wait for the test, or end with it when it failed and removed its directory, or
# was killed and could not.
hold() { while [ ! -f "$1" ]; do [ -d "$MJ_TEST_REMOTE" ] && kill -0 $PPID 2>/dev/null || exit 1; sleep .02; done; }
printf '%s\n' "$*" | tr '\n' ' ' | cut -c1-135 >>log
case "$*" in
    "update "*) echo x >>updated ;;
    exec*) if [ -f killed ] && [ ! -f replaced ]; then exit 1; fi ;;
esac
# The first probe belongs to preparation. Suspend then finds the stale
# runtime and reconciles it before the checkpoint-only worker restart.
case "$MJ_TEST_MODE" in
    checkpoint-*)
        case "$*" in
            "exec "*" sh -c :")
                echo x >>probes
                if [ "$MJ_TEST_MODE" = checkpoint-transient ] && [ ! -f failed ]; then
                    touch failed
                    echo "temporary probe failure" >&2; exit 125
                fi
                if [ -f started ]; then exit 0; fi
                echo "Error: OCI runtime error: crun: container not running" >&2
                exit 126 ;;
            "stop "*)
                echo stop >>changes
                touch killed; exit ;;
            "kill "*|"start "*) echo "$1" >>changes ;;
            "cp "*)
                echo upload >>changes
                cp "$2" pin; exit ;;
            *'source=$1; temporary=$2; destination=$3'*)
                [ -f pin ] || exit 75
                while [ "$1" != mj-worker-store ]; do shift; done
                case "$5" in */hel) echo install >>changes; mv pin hel ;; esac
                exit ;;
            "exec "*) if [ "$MJ_TEST_MODE" = checkpoint-move-failed ]; then echo "container not running" >&2; exit 126; fi ;;
        esac ;;
esac
# Run the script of an image check as an image with only these commands would.
image_check() {
    path=$MJ_TEST_REMOTE/image
    for script; do case "$script" in PATH=*) path=${script#PATH=} ;; esac; done
    PATH="$path" /bin/sh -c "$(printf '%s' "$script" | sed "s|/opt/mjolnir|$MJ_TEST_REMOTE/image|g")"
}
# Recovery verifies the listed ID and ownership again after start.
runtime_id=$(printf '%064d' 1)
case "$*" in
    "container ls "*"--format json"|"container inspect $runtime_id")
        status=running
        if [ -f killed ] && [ ! -f replaced ]; then status=exited; fi
        labels='{"dev.mj.managed":"true","dev.mj.session":"'"$MJ_TEST_ID"'"}'
        if [ "$1 $2" = "container ls" ]; then
            if [ -f removed ]; then echo '[]'; exit; fi
            printf '[{"ID":"%s","Names":["%s"],"State":"%s","Labels":%s}]\n' "$runtime_id" "$MJ_TEST_NAME" "$status" "$labels"
        else
            if [ -f removed ]; then exit 125; fi
            printf '[{"Id":"%s","Name":"%s","Config":{"Labels":%s},"State":{"Status":"%s"}}]\n' "$runtime_id" "$MJ_TEST_NAME" "$labels" "$status"
        fi
        exit ;;
esac
# A parked session's container has no worker until a start launches one. Unlike
# the other modes, a launch here succeeds and the test's relay then answers.
case "$MJ_TEST_MODE $*" in
    parked-resize-*" info --format {{json .Host}}")
        echo '{"cgroupVersion":"v2","cgroupControllers":["cpu","memory"]}'
        exit ;;
    parked-resize-*sample*" exec source-container sh -c "*memory.current*)
        if [ "${MJ_TEST_MODE%-gone}" = parked-resize-sample-late ] && [ ! -f preflight ]; then
            touch preflight
            echo 1048576
            exit
        fi
        if [ "$MJ_TEST_MODE" != parked-resize-recover-sample-gone ]; then
            touch sampling; hold unstall
        fi
        case "$MJ_TEST_MODE" in
            *-gone) touch retired other; echo "exec failed" >&2; exit 125 ;;
        esac
        echo 9663676416
        exit ;;
    parked-resize-recover-usage" exec source-container sh -c "*memory.current*)
        echo 9663676416
        exit ;;
    parked-resize-*" exec source-container sh -c "*memory.current*)
        echo 1048576
        exit ;;
    parked-resize-grow" update --cpus 3 --memory 17179869184 source-container")
        touch entered; hold unstall; exit ;;
    parked-resize-*" update --cpus 3 --memory 8589934592 source-container")
        case "$MJ_TEST_MODE" in
            parked-resize-move-*-drain|parked-resize-move-web-committed|parked-resize-overlap|parked-resize-unsaved|parked-resize-drain|parked-resize-disconnect*|parked-resize-shutdown|parked-resize-shrink|parked-resize-unknown)
                touch entered; hold unstall ;;
        esac
        case "$MJ_TEST_MODE" in
            parked-resize-error|parked-resize-disconnect-error|parked-resize-recover-error) echo "lost update reply" >&2; exit 125 ;;
            parked-resize-move-*-removed-on-update|parked-resize-removed-on-update) touch retired; echo "update failed" >&2; exit 125 ;;
            parked-resize-lost) echo "lost update reply" >&2; exit 1 ;;
        esac
        exit ;;
    parked*" container inspect --format {{json .Mounts}} "*)
        echo '[{"Type":"volume","Name":"workspace","Source":"/volume","Destination":"/workspace","RW":true}]'
        exit ;;
    parked*" container inspect "*)
        if [ -f stall ]; then echo $$ >stalling; mv stalling stalled; hold unstall; fi
        if [ -f removed ]; then echo "Error: no such container" >&2; exit 125; fi
        limits='{}'
        case "$MJ_TEST_MODE" in
            parked-running) limits='{"NanoCpus":3000000000,"Memory":6442450944}' ;;
            parked-resize-*)
                cpu=4000000000 memory=4294967296
                case "$MJ_TEST_MODE" in
                    parked-resize-grow) cpu=3000000000 memory=8589934592 ;;
                    parked-resize-cpu|parked-resize-disconnect-error|parked-resize-move-config-*) memory=8589934592 ;;
                    parked-resize-overcommitted|parked-resize-shrink|parked-resize-recover-usage|parked-resize-*sample*) cpu=3000000000 memory=17179869184 ;;
                esac
                if [ -f entered ] || [ -f updated ]; then
                    touch readback
                    # A lost reply can leave the old limits visible until after the inspection.
                    if [ "$MJ_TEST_MODE" != parked-resize-lost ]; then cpu=3000000000 memory=8589934592; fi
                fi
                limits='{"NanoCpus":'"$cpu"',"Memory":'"$memory"'}' ;;
        esac
        current=source-container label= running=true status=running
        if [ -f other ]; then current=other-container; fi
        if [ -f killed ]; then running=false status=exited; fi
        # After its rename, the source is found by its backup name or its ID.
        case "$*" in
            *-upgrade-*|*" source-container")
                if [ -f retired ]; then echo "Error: no such container" >&2; exit 125; fi ;;
            *) if [ -f replaced ]; then current=new label=$(cat replaced) running=true status=running; fi ;;
        esac
        echo '[{"Name":"'"$MJ_TEST_NAME"'","Image":"sha256:source","ImageName":"source","HostConfig":'"$limits"',"Mounts":[{"Type":"volume","Name":"workspace","Source":"/volume","Destination":"/workspace","RW":true}],"Id":"'"$current"'","Config":{"Image":"source","Cmd":["sleep","infinity"],"Labels":{"dev.mj.managed":"true","dev.mj.session":"'"$MJ_TEST_ID"'","dev.mj.container-upgrade":"'"$label"'"}},"State":{"Running":'"$running"',"Status":"'"$status"'"}}]'
        exit ;;
    parked-uncached*" image inspect "*) echo "Error: no such image" >&2; exit 125 ;;
    parked*" image inspect "*) echo sha256:target; exit ;;
    parked*" run --rm "*"uname -sm"*) echo Linux x86_64; echo absent; exit ;;
    parked*"tar --help"*)
        # The upgrade's plan after the wake checks tar; the test can hold it there.
        if [ -f stall-plan ]; then echo $$ >stalling; mv stalling stalled; hold unstall; fi
        echo --one-file-system --unlink-first --strip-components --no-recursion --occurrence; exit ;;
    parked*liveness*) if [ -f awake ]; then echo alive; else echo dead; fi; exit ;;
    parked*" worker proxy "*) [ -f awake ] || exit 1; exec sh -c "$MJ_TEST_RELAY" ;;
    parked-broken*"worker publish-launch"*) echo "no space left on device" >&2; exit 1 ;;
    parked*" exec --detach "*)
        echo x >>start
        if [ ! -f replaced ]; then hold continue; fi
        touch awake
        exit ;;
    parked*" rm source-container") touch retired; exit ;;
    parked*mj-worker-promote*) ln -sf source hel; exit ;;
    # A wake stages its files after preparing its worker and before launching it.
    parked-launching*" mkdir -p "*) touch waking; hold resume ;;
    parked*" cp "*) if [ "${2##*/}" != source ]; then exit; fi ;;
    parked*" kill "*|parked*" stop "*) rm -f awake ;;
    parked*" run --detach "*)
        rm -f awake hel
        for argument; do
            case "$argument" in dev.mj.container-upgrade=*) echo "${argument#*=}" >replaced ;; esac
        done
        exit ;;
esac
# Only the private candidate survives collection of the shared worker.
retained=${MJ_TEST_RETAINED_ROOT:-}
# A cold source's own worker lacks one control command. Only a private pin may serve it.
case "$MJ_TEST_MODE" in cold-source-*) private=1 ;; *) private= ;; esac
forbidden() { echo "$*" >>forbidden; exit 1; }
record_pin() {
    case "$1" in */hel.prepared-*) ;; *) forbidden "non-private worker $1" ;; esac
    echo "$1" >candidate
    printf 'pin ' >>probes
}
# No worker in the root serves the control command $1, whose script exits 78.
# The retry runs the private pin directly.
unserved() {
    subcommand=$1; shift
    case "$*" in *'hel_root='*) printf '78 ' >>probes; exit 78 ;; esac
    while [ "$#" -gt 5 ]; do shift; done
    [ -f pin ] && [ "$1" = "$(cat candidate)" ] &&
        [ "$2 $3 $4 $5" = "worker $subcommand --root ${1%/*}" ] || forbidden "wrong $subcommand control $*"
    printf 'direct ' >>probes
}
case "$*" in
    "container ls "*) echo "source-container $MJ_TEST_NAME|running" ;;
    "container inspect "*)
        current=source-container
        # A container of the same name replaces the source after the upgrade
        # first confirms it.
        if [ "$MJ_TEST_MODE" = source-replaced ]; then
            if [ -f confirmed ]; then current=other-container; fi
            touch confirmed
        fi
        running=true status=running
        if [ -f killed ]; then running=false status=exited; fi
        if [ -f replaced ]; then current=new running=true status=running; fi
        echo '[{"Name":"test","Image":"sha256:source","ImageName":"source","HostConfig":{},"Mounts":[],"Id":"'"$current"'","Config":{"Image":"source","Labels":{"dev.mj.managed":"true","dev.mj.session":"'"$MJ_TEST_ID"'","dev.mj.container-upgrade":"'"$(cat replaced 2>/dev/null)"'"}},"State":{"Running":'"$running"',"Status":"'"$status"'"}}]' ;;
    "kill "*) touch killed ;;
    "start "*) rm killed; touch started ;;
    "run --rm "*"uname -sm"*)
        case "$*" in *" --pull=never "*" sha256:target "*) ;; *) exit 1 ;; esac
        case "$MJ_TEST_MODE" in no-uname|committed-image-without-uname) image_check "$@"; exit ;; esac
        case "$MJ_TEST_MODE" in architecture) echo Linux aarch64 ;; *) echo Linux x86_64 ;; esac
        case "$MJ_TEST_MODE" in
            release-image|development-image|no-host-worker|missing-worker|cold-source-*) echo "$MJ_TEST_BUILD" ;;
            *) echo absent ;;
        esac ;;
    "run --rm "*)
        case "$MJ_TEST_MODE" in
            no-tools|old-path|empty-path|committed-image-without-tar) image_check "$@" ;;
            no-sh) echo 'Error: crun: executable file `sh` not found in $PATH' >&2; exit 127 ;;
        esac ;;
    "run --detach "*)
        if [ "$MJ_TEST_MODE" = committed-missing-bind ]; then
            echo "Error: statfs /missing/bind: no such file or directory" >&2; exit 125
        fi
        echo x >>replace
        echo upgrade-test >replaced
        rm -f hel
        if [ -n "$private" ]; then rm -f pin candidate; fi # The source's root is not the replacement's.
        if [ -n "$retained" ]; then echo old >hel; fi ;;
    "exec --detach "*)
        echo x >>start
        echo '{"state":"revoked"}' >launch
        # End at the launch boundary. The random fixture is not executable.
        exit 1 ;;
    *liveness*)
        if { [ -n "$retained" ] && [ -f replaced ] && [ ! -f promote ]; } ||
            { [ "$MJ_TEST_MODE" = cold-source-probe ] && [ ! -f replaced ]; }; then
            unserved liveness "$@"
        fi
        if [ -f replaced ] || [ -f started ]; then echo dead; else echo alive; fi ;;
    *" stop "*)
        if [ "$MJ_TEST_MODE" = cold-source-stop ] && [ ! -f replaced ]; then unserved stop "$@"; fi
        echo x >>stops
        touch stopped ;;
    *"restore.lock"*) echo x >>restore ;;
    *" inspect "*|inspect*) echo true ;;
    *worker-launch-state*) echo absent; exit 1 ;;
    *"/opt/mjolnir/mj-worker worker build-id"*)
        case "$MJ_TEST_MODE" in
            release-image|development-image|no-host-worker|restored-link) echo "$MJ_TEST_BUILD" ;;
            cold-source-*) if [ -f replaced ]; then echo "$MJ_TEST_BUILD"; else echo absent; fi ;;
            *) echo absent ;;
        esac ;;
    *"worker build-id") echo "$MJ_TEST_BUILD" ;;
    *"worker read-launch "*)
        if [ -f launch ]; then cat launch; else echo '{}'; fi ;;
    *"worker publish-launch "*)
        cat >/dev/null
        while [ "$1" != --operation-id ]; do shift; done
        echo '{"operation_id":"'"$2"'","state":"pending","build_id":"'"$MJ_TEST_BUILD"'","revision":1,"boot_inputs":"boot"}' >launch
        echo published ;;
    *"worker finish-cutover "*) echo published ;;
    *mj-worker-digest*)
        case "$*" in *worker-binaries*) exit 1 ;; esac
        sha256sum hel ;;
    *"uname -sm")
        if [ "$MJ_TEST_MODE" = architecture ] && [ -f replaced ]; then echo Linux aarch64; else echo Linux x86_64; fi ;;
    *'source=$1; temporary=$2; destination=$3'*)
        [ -f pin ] && [ ! -f candidate ] || exit 75
        if [ -n "$retained$private" ]; then
            while [ "$1" != mj-worker-store ]; do shift; done
            record_pin "$5"
        fi ;;
    *'df -'[BP]*) echo 999999999 ;;
    "cp "*)
        if [ -n "$retained" ] && [ -f replaced ] && { [ "$MJ_TEST_MODE" != recover-cold ] || [ -f candidate ]; }; then
            forbidden "cold worker transfer after replacement"
        fi
        echo x >>upload
        hold release
        case "$MJ_TEST_MODE" in fail|committed-upload-error) exit 1 ;; esac
        cp "$2" pin ;;
    *'ln -sfn'*'/opt/mjolnir/mj-worker'*)
        if [ -n "$retained" ] || { [ -n "$private" ] && [ ! -f replaced ]; }; then
            while [ "$1" != mj-worker-store ]; do shift; done
            record_pin "$3"
        fi
        ln -s source pin ;;
    *mj-control-promote*) if [ -n "$retained$private" ]; then forbidden "published control worker"; fi ;;
    *mj-worker-promote*)
        if [ -n "$retained" ]; then
            while [ "$1" != mj-worker-promote ]; do shift; done
            [ "$2" = "$(cat candidate)" ] || forbidden "promoted a different worker $2"
        fi
        echo x >>promote
        hold continue
        mv -f pin hel ;;
esac
