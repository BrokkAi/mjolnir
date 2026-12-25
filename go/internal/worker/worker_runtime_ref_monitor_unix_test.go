//go:build unix

package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The monitor closes while its probe's Git is stalled. In the second case a
// process that left Git's process group still holds Git's output open.
func TestClosingTheRefMonitorEndsAStalledGit(t *testing.T) {
	for _, outputHeld := range []bool{false, true} {
		t.Run(fmt.Sprintf("output held %t", outputHeld), func(t *testing.T) {
			temp, err := filepath.EvalSymlinks(t.TempDir())
			if err != nil {
				t.Fatal(err)
			}
			repo, bin := filepath.Join(temp, "repo"), filepath.Join(temp, "bin")
			for _, directory := range []string{repo, bin} {
				if err := os.Mkdir(directory, 0o777); err != nil {
					t.Fatal(err)
				}
			}
			started, held := filepath.Join(temp, "started"), filepath.Join(temp, "held")
			holder := ""
			if outputHeld {
				holder = fmt.Sprintf(`python3 -c 'import os, sys, time; os.setsid(); open(sys.argv[1], "w"); time.sleep(300)' '%[1]s' &
set -- "$@" $!
while [ ! -e '%[1]s' ]; do sleep 0.01; done
`, held)
			}
			core.InstallScriptOnlyFake(bin, "git", fmt.Sprintf(`cd -P .
{ pwd; printf '%%s\n' "$*"; } > '%[1]s.new'
set -- $$
sleep 300 &
set -- "$@" $!
%[2]secho "$*" >> '%[1]s.new'
mv '%[1]s.new' '%[1]s'
wait
`, started, holder))
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			durable, err := openRelay(t, filepath.Join(temp, "relay"), "018f9dd2-a3b4-7c8d-9000-123456789abc", "1")
			if err != nil {
				t.Fatal(err)
			}
			relay := NewRelayCell(durable)
			monitor := startRefMonitor(repo, relay)
			defer monitor.close()
			monitor.toolFinished()

			var record []byte
			for deadline := time.Now().Add(10 * time.Second); ; time.Sleep(5 * time.Millisecond) {
				if record, err = os.ReadFile(started); err == nil {
					break
				}
				if time.Now().After(deadline) {
					t.Fatal("the probe did not start Git")
				}
			}
			lines := strings.Split(strings.TrimSpace(string(record)), "\n")
			if len(lines) != 3 {
				t.Fatalf("record: %q", record)
			}
			var pids []int
			for field := range strings.FieldsSeq(lines[2]) {
				pid, err := strconv.Atoi(field)
				if err != nil {
					t.Fatal(err)
				}
				pids = append(pids, pid)
				t.Cleanup(func() { _ = testKillProcess(pid) })
			}
			// A child that changes to a stalled checkout before it starts Git
			// stops this whole process at the next garbage collection.
			if lines[0] == repo || !slices.Equal(strings.Fields(lines[1])[:2], []string{"-C", repo}) {
				t.Errorf("Git was started in %s with %s", lines[0], lines[1])
			}

			begun := time.Now()
			monitor.close()
			if waited := time.Since(begun); waited >= workerStopKillWait {
				t.Errorf("close waited %s for a Git it could kill", waited)
			}
			select {
			case <-monitor.done:
			default:
				t.Error("the monitor's loop outlived close")
			}
			// close has reaped Git. Its child was killed with it and is reaped by
			// whoever adopted it.
			for _, pid := range pids[:2] {
				for deadline := time.Now().Add(10 * time.Second); client.ProcessIsAlive(uint32(pid)); time.Sleep(5 * time.Millisecond) {
					if time.Now().After(deadline) {
						t.Fatalf("process %d outlived close", pid)
					}
				}
			}
			if outputHeld && !client.ProcessIsAlive(uint32(pids[2])) {
				t.Error("nothing held Git's output open")
			}
			if changes := relay.gitRefChanges.Borrow(); changes != 0 {
				t.Errorf("a cancelled probe reported %d ref changes", changes)
			}
		})
	}
}
