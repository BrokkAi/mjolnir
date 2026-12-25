//go:build unix

package core

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// standInEngine runs `exec [flags] <container> argv...` the way a container
// engine does: argv starts in the container's own environment, PATH from
// $CONTAINER_PATH and what $IMAGE_ENV names (one NAME=value) from the image's
// ENV, never the caller's, and a missing argv[0] is reported by the engine.
// $IMAGE_LACKS is a path the image does not have.
const standInEngine = `[ "$1" = exec ] || exit 99
shift
while [ "${1#-}" != "$1" ]; do shift; done
shift
if [ "$1" = "$IMAGE_LACKS" ] || ! PATH=$CONTAINER_PATH command -v "$1" >/dev/null 2>&1; then
	printf 'Error: crun: executable file ` + "`%s`" + ` not found: No such file or directory: OCI runtime attempted to invoke a command that was not found\n' "$1" >&2
	exit 127
fi
exec env -i PATH="$CONTAINER_PATH" $IMAGE_ENV "$@"
`

// A script the daemon runs in a container whose sh is bash runs as written
// when the image's ENV sets bash's options, also in an image whose env is on
// its PATH but not at /usr/bin/env, while a missing program is still
// reported as "not found", which launchfence takes for a missing worker.
func TestContainerScriptsIgnoreBashOptionsFromTheImage(t *testing.T) {
	image := t.TempDir()
	for name, program := range map[string]string{"sh": "bash", "env": "env"} {
		path, err := exec.LookPath(program)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Symlink(path, filepath.Join(image, name)); err != nil {
			t.Fatal(err)
		}
	}
	engine := t.TempDir()
	InstallFakeCommand(engine, "podman", standInEngine)
	t.Setenv("PATH", engine+string(os.PathListSeparator)+os.Getenv("PATH"))
	t.Setenv("CONTAINER_PATH", image)
	t.Setenv("IMAGE_LACKS", "/usr/bin/env")
	files := t.TempDir()
	for _, name := range []string{"a", "b"} {
		if err := os.WriteFile(filepath.Join(files, name), nil, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	locator := &TargetsTargetLocator{Kind: TargetsTargetLocatorLocalPodman, ContainerID: "ctr"}
	script := []string{"sh", "-c", `for f in "$1"/*; do printf '%s\n' "${f##*/}"; done; for f in "$1"/hel-control*; do :; done; echo done`, "sh", files}
	for _, image := range []string{"BASHOPTS=failglob:nullglob:dotglob:nocaseglob", "SHELLOPTS=noglob:nounset:errexit:pipefail:noclobber"} {
		t.Setenv("IMAGE_ENV", image)
		for _, args := range [][]string{script, InEnglish(script)} {
			command := LocatorCommand(SshTrafficClassControl, locator, args)
			output, err := ProcessExecutor{}.Execute(&command)
			if err != nil {
				t.Fatal(err)
			}
			if output.Status != 0 || string(output.Stdout) != "a\nb\ndone\n" {
				t.Errorf("%s, %s: status %d, stdout %q, stderr %q", image, args[0], output.Status, output.Stdout, output.Stderr)
			}
		}
		command := LocatorCommand(SshTrafficClassControl, locator, []string{filepath.Join(files, "missing", "hel"), "worker", "read-launch"})
		output, err := ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status != 127 || !strings.Contains(string(output.Stderr), "not found") {
			t.Errorf("%s, missing program: status %d, stderr %q", image, output.Status, output.Stderr)
		}
	}
}
