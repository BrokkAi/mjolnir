#!/bin/sh
# Stand in for an account's shell in the login_environment tests.
#
# Model account startup independently of the machine's /etc/profile: verify the
# probe starts an interactive login shell, then source the fixture login and
# interactive startup files. Exiting 80 makes a dropped flag fail every test
# that uses this fixture instead of quietly changing what they exercise.
#
# loginEnvironmentFixture in go/internal/harnessinstall/login_environment_test.go
# installs this file as the behaviour of a fake command
# (core.InstallFakeCommand), so it is only ever read by sh, never executed.
[ "$1" = -l ] && [ "$2" = -i ] && [ "$3" = -c ] || exit 80
. "$HOME/.profile"
[ -f "$HOME/.shellrc" ] && . "$HOME/.shellrc"
exec /bin/sh -c "$4"
