#!/bin/sh
# Stand in for Podman through the detached worker start. The relay itself
# is the controller fixture. The host worker is real fixture data.
set -eu
cd "$MJ_TEST_REMOTE"
# Wait for the test, or end with it when it failed and removed its directory.
hold() { while [ ! -f "$1" ]; do [ -d "$MJ_TEST_REMOTE" ] || exit 1; sleep .02; done; }
printf '%s\n' "$*" | tr '\n' ' ' | cut -c1-135 >>log
case "$*" in
    exec*) if [ -f killed ] && [ ! -f replaced ]; then exit 1; fi ;;
esac
# Run the script of an image check as an image with only these commands would.
image_check() {
    path=$MJ_TEST_REMOTE/image
    for script; do case "$script" in PATH=*) path=${script#PATH=} ;; esac; done
    PATH="$path" /bin/sh -c "$(printf '%s' "$script" | sed "s|/opt/mjolnir|$MJ_TEST_REMOTE/image|g")"
}
case "$*" in
    "container ls "*) echo "source-container $MJ_TEST_NAME" ;;
    "container inspect "*)
        current=source-container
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
            release-image|development-image|no-host-worker|missing-worker) echo "$MJ_TEST_BUILD" ;;
            *) echo absent ;;
        esac ;;
    "run --rm "*)
        case "$MJ_TEST_MODE" in
            no-tools|old-path|empty-path|committed-image-without-tar) image_check "$@" ;;
            no-sh) echo 'Error: crun: executable file `sh` not found in $PATH' >&2; exit 127 ;;
        esac ;;
    "run --detach "*)
        echo x >>replace
        echo upgrade-test >replaced
        rm -f hel ;;
    "exec --detach "*)
        echo x >>start
        echo '{"state":"revoked"}' >launch
        # End at the launch boundary. The random fixture is not executable.
        exit 1 ;;
    *liveness*) if [ -f replaced ] || [ -f started ]; then echo dead; else echo alive; fi ;;
    *" stop "*) touch stopped ;;
    *"restore.lock"*) echo x >>restore ;;
    *" inspect "*|inspect*) echo true ;;
    *worker-launch-state*) exit 1 ;;
    *"/opt/mjolnir/mj-worker worker build-id"*)
        case "$MJ_TEST_MODE" in
            release-image|development-image|no-host-worker|restored-link) echo "$MJ_TEST_BUILD" ;;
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
    *"uname -sm") echo Linux x86_64 ;;
    *'source=$1; temporary=$2; destination=$3'*) [ -f pin ] || exit 75 ;;
    *'df -'[BP]*) echo 999999999 ;;
    "cp "*)
        echo x >>upload
        hold release
        case "$MJ_TEST_MODE" in fail|committed-upload-error) exit 1 ;; esac
        cp "$2" pin ;;
    *'ln -sfn'*'/opt/mjolnir/mj-worker'*) ln -s source pin ;;
    *mj-worker-promote*)
        echo x >>promote
        hold continue
        mv -f pin hel ;;
esac
