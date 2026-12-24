#!/bin/sh
# Stand in for Podman through the detached worker start. The relay itself
# is the controller fixture. The host worker is real fixture data.
set -eu
cd "$MJ_TEST_REMOTE"
printf '%s\n' "$*" | tr '\n' ' ' | cut -c1-135 >>log
case "$*" in
    "container inspect "*)
        current=source-container
        running=true
        if [ -f killed ]; then running=false; fi
        if [ -f replaced ]; then current=new; running=true; fi
        echo '[{"Name":"test","Image":"sha256:source","ImageName":"source","HostConfig":{},"Mounts":[],"Id":"'"$current"'","Config":{"Image":"source","Labels":{"dev.mj.managed":"true","dev.mj.session":"'"$MJ_TEST_ID"'","dev.mj.container-upgrade":"'"$(cat replaced 2>/dev/null)"'"}},"State":{"Running":'"$running"'}}]' ;;
    "image inspect "*)
        if [ "$MJ_TEST_MODE" = release-image ] || [ "$MJ_TEST_MODE" = development-image ]; then
            echo '[{"Config":{"Labels":{"org.brokk.mjolnir.worker-build":"'"$MJ_TEST_BUILD"'"}}}]'
        else
            echo '[{}]'
        fi ;;
    "kill "*) touch killed ;;
    "run --rm "*) ;;
    "run --detach "*)
        echo x >>replace
        echo upgrade-test >replaced
        rm -f hel ;;
    "exec --detach "*)
        echo x >>start
        echo '{"state":"revoked"}' >launch
        # End at the launch boundary. The random fixture is not executable.
        exit 1 ;;
    *liveness*) if [ -f replaced ]; then echo dead; else echo alive; fi ;;
    *" stop "*) touch stopped ;;
    *"restore.lock"*) echo x >>restore ;;
    *" inspect "*|inspect*) echo true ;;
    *worker-launch-state*) exit 1 ;;
    *"/opt/mjolnir/mj-worker worker build-id"*)
        case "$MJ_TEST_MODE" in
            release-image|development-image|restored-link) echo "$MJ_TEST_BUILD" ;;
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
    *'df '*) echo 999999999 ;;
    "cp "*)
        echo x >>upload
        while [ ! -f release ]; do sleep .02; done
        [ "$MJ_TEST_MODE" != fail ] || exit 1
        cp "$2" pin ;;
    *'ln -sfn'*'/opt/mjolnir/mj-worker'*) ln -s source pin ;;
    *mj-worker-promote*)
        echo x >>promote
        while [ ! -f continue ]; do sleep .02; done
        mv -f pin hel ;;
esac
