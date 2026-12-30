//go:build unix

package controller

import (
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A container engine that cannot run the probe, such as `docker exec` on a
// stopped container, exits 1 as `test -d` does for a missing directory
// (#2998). Only the probe's own answer is one.
func TestDirectoryAvailableTellsAnEngineFailureFromAbsence(t *testing.T) {
	bin := t.TempDir()
	core.InstallScriptOnlyFake(bin, "docker", `[ "$1 $2" = "exec -i" ] || exit 2
if [ "$3" != running ]; then
	echo "Error response from daemon: container $3 is not running" >&2
	exit 1
fi
shift 3
exec "$@"
`)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	missing := filepath.Join(t.TempDir(), "missing")
	running := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "running"}
	if present, err := workerstaging.DirectoryAvailable(running, missing, core.ProcessExecutor{}); err != nil || present {
		t.Fatalf("running container: present=%v err=%v, want absent", present, err)
	}
	stopped := &core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalDocker, ContainerID: "stopped"}
	present, err := workerstaging.DirectoryAvailable(stopped, missing, core.ProcessExecutor{})
	if err == nil || !strings.Contains(err.Error(), "container stopped is not running") {
		t.Fatalf("stopped container: present=%v err=%v, want the engine's error", present, err)
	}
}
