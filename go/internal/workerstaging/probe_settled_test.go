//go:build unix

package workerstaging

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A root whose binaries predate `worker probe` is probed without the lock.
// The holder command is the only step between that probe's two record
// reads, so a fake one places a worker's writes exactly there.
// Hard-won: #2306: a worker that recorded its refusal and exited during a probe was reported as dead without a reason
func TestProbingAWorkerThatExitsDuringTheProbeReadsItsLastRecords(t *testing.T) {
	const session = "0123456789abcdef0123456789abcdef"
	// A launch's records, written whole; "" writes nothing.
	startup := func(launch, step string) string {
		return fmt.Sprintf(`{"launch_id":%q,"step":%q}`, launch, step)
	}
	exit := func(launch string) string {
		return fmt.Sprintf(`{"launch_id":%q,"reason":"refused by %s","refusal":"refused"}`, launch, launch)
	}
	const lastStep = "checkout-quiescence"
	for name, test := range map[string]struct {
		startup, exit             string // found by the first read
		duringStartup, duringExit string // written before the holder answers
		launch, step, exitLaunch  string // reported; "" for no record
	}{
		"exits": {
			startup:       startup("a", "durable-relay"),
			duringStartup: startup("a", lastStep), duringExit: exit("a"),
			launch: "a", step: lastStep, exitLaunch: "a",
		},
		"exits over a stale exit record": {
			startup: startup("a", "durable-relay"), exit: exit("z"),
			duringStartup: startup("a", lastStep), duringExit: exit("a"),
			launch: "a", step: lastStep, exitLaunch: "a",
		},
		"starts after the startup read and exits before the exit read": {
			startup: startup("z", "serving"), exit: exit("a"),
			duringStartup: startup("a", lastStep),
			launch:        "a", step: lastStep, exitLaunch: "a",
		},
		// The script cannot tell whether a launch that is only in the second
		// read claimed the root before or after the holder answered. Reporting
		// it could call a worker dead that is starting or still holds the lock.
		"starts and exits after both reads": {
			duringStartup: startup("a", lastStep), duringExit: exit("a"),
		},
		"exits before its first startup step": {
			duringExit: exit("a"),
		},
		"another launch starts": {
			startup:       startup("a", "durable-relay"),
			duringStartup: startup("b", "start"),
			launch:        "a", step: "durable-relay",
		},
		"another launch starts over an exit record": {
			startup: startup("a", lastStep), exit: exit("a"),
			duringStartup: startup("b", "start"),
			launch:        "a", step: lastStep, exitLaunch: "a",
		},
		"the first launch starts": {
			duringStartup: startup("b", "start"),
		},
	} {
		t.Run(name, func(t *testing.T) {
			root := filepath.Join(t.TempDir(), session)
			writeFixture(t, filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{}`))
			script := "#!/bin/sh\n[ \"$2\" = probe ] && exit 2\n[ \"$2 $3\" = 'holder --root' ] || exit 0\n"
			for _, record := range []struct{ file, before, during string }{
				{core.FencedWorkerStartupFile, test.startup, test.duringStartup},
				{core.FencedWorkerExitFile, test.exit, test.duringExit},
			} {
				path := filepath.Join(root, record.file)
				if record.before != "" {
					writeFixture(t, path, []byte(record.before))
				}
				if record.during != "" {
					script += fmt.Sprintf("printf '%%s' %s > %s\n", core.PosixQuote(record.during), core.PosixQuote(path))
				}
			}
			writeStampedWorkerScript(t, filepath.Join(root, "hel"), script+"exit 0\n")
			locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}

			probe, err := ProbeWorker(core.ProcessExecutor{}, &locator, session, root)
			if err != nil {
				t.Fatal(err)
			}
			requireProbeRecords(t, probe, test.launch, test.step, test.exitLaunch)
			if probe.Alive() {
				t.Fatalf("%v", probe)
			}
		})
	}

	// Nothing runs between the second read's two records, so these cases are
	// the printed document itself.
	for name, test := range map[string]struct {
		startup, exit, holder    string
		finalExit, finalStartup  string
		launch, step, exitLaunch string
	}{
		"another launch starts between the last two reads": {
			startup: startup("a", lastStep), exit: "null",
			finalExit: exit("a"), finalStartup: startup("b", "start"),
			launch: "a", step: lastStep, exitLaunch: "a",
		},
		"another launch has removed only the exit record": {
			startup: startup("a", "durable-relay"), exit: exit("a"),
			finalExit: "null", finalStartup: startup("a", lastStep),
			launch: "a", step: lastStep, exitLaunch: "a",
		},
		// b claimed the root after the holder answered. It has recorded its
		// exit but holds the lock until it has shut down.
		"another launch is still shutting down": {
			startup: startup("a", lastStep), exit: exit("a"),
			finalExit: exit("b"), finalStartup: startup("b", lastStep),
			launch: "a", step: lastStep, exitLaunch: "a",
		},
		"launches without an ID": {
			startup: startup("", "durable-relay"), exit: "null",
			finalExit: exit(""), finalStartup: startup("", lastStep),
			step: "durable-relay",
		},
		"a record is torn": {
			startup: startup("a", lastStep), exit: exit("a"),
			finalExit: `{"reason":`, finalStartup: startup("a", lastStep),
			launch: "a", step: lastStep, exitLaunch: "a",
		},
		// An unanswered holder question does not say that the lock is free, so
		// nothing makes the second read final.
		"the holder question failed": {
			startup: startup("a", "durable-relay"), exit: "null", holder: `,"holder_error":"denied"`,
			finalExit: exit("a"), finalStartup: startup("a", lastStep),
			launch: "a", step: "durable-relay",
		},
		"the holder is unknown": {
			startup: startup("a", "durable-relay"), exit: "null", holder: `,"holder":"unknown","holder_error":"denied"`,
			finalExit: exit("a"), finalStartup: startup("a", lastStep),
			launch: "a", step: "durable-relay",
		},
	} {
		t.Run(name, func(t *testing.T) {
			probe, err := parseWorkerProbe(&core.CommandOutput{Stdout: fmt.Appendf(nil, `{"startup":%s,"exit":%s,"pids":[]%s}
{"exit":%s,"startup":%s}`, test.startup, test.exit, test.holder, test.finalExit, test.finalStartup)})
			if err != nil {
				t.Fatal(err)
			}
			requireProbeRecords(t, probe, test.launch, test.step, test.exitLaunch)
		})
	}
}

// A launch that claims the root removes the records of the one before it and
// writes its own. A fake cat does that between the unlocked script's check
// and its read, in a root whose binaries predate `worker probe`. The probe
// must still succeed, which needs the script to exit 0, and report what it
// read before.
func TestProbingAWorkerWhoseRecordsAreRemovedDuringTheProbe(t *testing.T) {
	const session = "0123456789abcdef0123456789abcdef"
	realCat, err := exec.LookPath("cat")
	if err != nil {
		t.Fatal(err)
	}
	for name, test := range map[string]struct {
		cat string // runs for each read after the holder answered
	}{
		"removed":    {cat: "rm \"$1\"\n"},
		"recreated":  {cat: "echo '{\"launch_id\":\"b\",\"step\":\"start\"}' > \"$1\"; exit 1\n"},
		"unreadable": {cat: "exit 1\n"},
	} {
		t.Run(name, func(t *testing.T) {
			directory := t.TempDir()
			root := filepath.Join(directory, session)
			answered := core.PosixQuote(filepath.Join(directory, "answered"))
			writeFixture(t, filepath.Join(root, core.WorkerLaunchStateFile), []byte(`{}`))
			writeFixture(t, filepath.Join(root, core.FencedWorkerStartupFile), []byte(`{"launch_id":"a","step":"serving"}`))
			writeFixture(t, filepath.Join(root, core.FencedWorkerExitFile), []byte(`{"launch_id":"a","reason":"stopped"}`))
			writeStampedWorkerScript(t, filepath.Join(root, "hel"),
				"#!/bin/sh\n[ \"$2\" = probe ] && exit 2\n[ \"$2 $3\" = 'holder --root' ] && : > "+answered+"\nexit 0\n")
			bin := filepath.Join(directory, "bin")
			writeStampedWorkerScript(t, filepath.Join(bin, "cat"),
				"#!/bin/sh\nif [ -e "+answered+" ]; then\n"+test.cat+"fi\nexec "+core.PosixQuote(realCat)+" \"$@\"\n")
			t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
			locator := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare, WorkerRoot: root}

			probe, err := ProbeWorker(core.ProcessExecutor{}, &locator, session, root)
			if _, statErr := os.Stat(filepath.Join(directory, "answered")); statErr != nil {
				t.Fatal(statErr)
			}
			if err != nil {
				t.Fatal(err)
			}
			requireProbeRecords(t, probe, "a", "serving", "a")
		})
	}
}

func requireProbeRecords(t *testing.T, probe *WorkerProbe, launch, step, exitLaunch string) {
	t.Helper()
	var gotLaunch, gotStep, gotExit string
	if probe.Startup != nil {
		gotLaunch, gotStep = probe.Startup.LaunchID, probe.Startup.Step
	}
	if probe.Exit != nil {
		gotExit = probe.Exit.LaunchID
	}
	if gotLaunch != launch || gotStep != step || gotExit != exitLaunch {
		t.Fatalf("startup %q at %q, exit %q; want startup %q at %q, exit %q", gotLaunch, gotStep, gotExit, launch, step, exitLaunch)
	}
}
