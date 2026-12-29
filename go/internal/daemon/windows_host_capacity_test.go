package daemon

import (
	"cmp"
	"context"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/targets"
	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

// A Windows host's CPU and memory come from the daemon's pinned helper
// (`worker --hel-run windows-host-capacity`) run on the route the probe
// already uses. The platform probe and the helper both go through the
// injected runner and nothing is published to the host. A helper the host
// lacks means no reading, not a failed probe. A status or framing that does
// not prove the helper finished fails the sample. The free-space reading of
// the same host is independent of every outcome.
func TestWindowsHostCapacityRunsPinnedHelperOnTheProbeRouteAndKeepsDiskIndependent(t *testing.T) {
	if !isolatedTestStore(t, daemonTestsModule) {
		return
	}
	pin := strings.Repeat("a", 64)
	workerstaging.PinnedWorkerBinarySources.Set(&workerstaging.WorkerBinarySourceSnapshot{Entries: map[workerstaging.WorkerBinarySourceKey]workerstaging.WorkerBinarySourceResult{
		{Arch: "x86_64", Requirement: workerstaging.WorkerBinaryRequirementWindows}: {Availability: workerstaging.WorkerBinaryAvailabilityRemote{SHA256: pin}},
	}})
	ssh := core.SshTarget{Destination: "dev@" + sshStorageHost, SSHArgs: []string{}, Os: core.SshHostOsWindows}
	target := sshStorageTarget(false)
	target.TargetIDs = []string{"build"}
	target.Probes = []core.CommandSpec{targets.SSHHostCapacityCommand(&ssh)}
	target.StorageProbes = []core.CommandSpec{targets.SSHHostStorageCommand(&ssh, []string{`C:\Users\dev\work`})}

	const reading = "cpu.percent=37\nlogical.cores=8\nmemory.max=17179869184\nmemory.current=4294967296\n"
	missing := core.CommandOutput{Status: 1, Stdout: []byte("hel-run-missing\r\n")}
	for _, tc := range []struct {
		name      string
		arch      string
		helper    core.CommandOutput
		wantFound bool
		wantError bool
		// noPin: the startup pin has no helper for this host, so none runs.
		noPin bool
	}{
		{name: "helper missing from a cold host", helper: missing},
		{name: "complete reading", helper: core.CommandOutput{Stdout: []byte(reading), Stderr: []byte("hel-run-start\n\nhel-run-exit: 0\n")}, wantFound: true},
		{name: "nonzero status with parseable output", helper: core.CommandOutput{Status: 3, Stdout: []byte(reading), Stderr: []byte("hel-run-start\n\nhel-run-exit: 3\n")}, wantError: true},
		{name: "output without framing", helper: core.CommandOutput{Stdout: []byte(reading)}, wantError: true},
		{name: "no startup pin for the host architecture", arch: "ARM64", wantError: true, noPin: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var helperRuns atomic.Int32
			run := func(_ context.Context, command *core.CommandSpec) (core.CommandOutput, error) {
				line := command.Args[len(command.Args)-1]
				// The capacity probe itself or the helper store's own platform probe.
				isPlatform := line == "echo %PROCESSOR_ARCHITECTURE%"
				switch {
				case isPlatform:
				case strings.Contains(line, "windows-host-capacity"):
					if !strings.Contains(line, pin) {
						t.Errorf("the helper is not the startup pin: %s", line)
					}
					helperRuns.Add(1)
				case command.Purpose == target.StorageProbes[0].Purpose:
					// Free space is two commands: the stat batch carries its
					// operands on stdin, the login query does not.
					input, sensitive := command.SensitiveStdin()
					if !sensitive {
						return core.CommandOutput{Stdout: windowsStorageLoginOutput()}, nil
					}
					var rows strings.Builder
					for operand := range strings.SplitSeq(strings.TrimSuffix(string(input), "\x00"), "\x00") {
						rows.WriteString(operand + "\t2ccca6e200000000\t4096\t100\t60\t50\x00")
					}
					return core.CommandOutput{Stdout: []byte(rows.String())}, nil
				default:
					// Anything else (a digest check, an upload) would publish to the host.
					t.Errorf("unexpected command: %s %v", command.Program, command.Args)
					return core.CommandOutput{}, nil
				}
				if command.SSHSession == nil || command.SSHSession.Target.Destination != ssh.Destination ||
					command.SSHSession.Target.Os != core.SshHostOsWindows || command.SSHSession.Class != core.SshTrafficClassControl {
					t.Errorf("%s left the probe's route: %+v", command.Purpose, command.SSHSession)
				}
				if isPlatform {
					return core.CommandOutput{Stdout: []byte(cmp.Or(tc.arch, "AMD64") + "\r\n")}, nil
				}
				return tc.helper, nil
			}
			usage, found, err := newCapacityProbeState().sampleTargetWith(context.Background(), target, run)
			wantRuns := int32(1)
			if tc.noPin {
				wantRuns = 0
			}
			if (err != nil) != tc.wantError || found != tc.wantFound || helperRuns.Load() != wantRuns {
				t.Fatalf("found=%v err=%v helper runs=%d", found, err, helperRuns.Load())
			}
			if _, refused := workerstaging.WindowsWorkerPinRefusal(err); refused != tc.noPin {
				t.Fatalf("pin refusal=%v, want %v: %v", refused, tc.noPin, err)
			}
			if tc.wantFound && (usage.CPUPercent == nil || *usage.CPUPercent != 37 || usage.LogicalCores != 8 ||
				usage.MemoryTotalBytes != 17179869184 || usage.MemoryUsedBytes != 4294967296) {
				t.Fatalf("usage %+v", usage)
			}
			if len(usage.Storage) != 1 || len(usage.Storage[0].Filesystems) == 0 {
				t.Fatalf("the free-space reading depended on the helper: %+v", usage.Storage)
			}
		})
	}
}

func TestWindowsFirstCapacityProbeFailureKeepsFullDiskReading(t *testing.T) {
	target := core.DeploymentCapacityTarget{Host: sshStorageHost, Kind: core.DeploymentCapacityKindHost, StableIdentity: &core.HostCapacityIdentity{}}
	var views []core.TargetStorageView
	for i, login := range []string{"dev", "build"} {
		ssh := core.SshTarget{Destination: login + "@" + sshStorageHost, Os: core.SshHostOsWindows}
		connection := core.StorageConnectionOf(&ssh)
		target.Probes = append(target.Probes, targets.SSHHostCapacityCommand(&ssh))
		target.StorageProbes = append(target.StorageProbes, targets.SSHHostStorageCommand(&ssh, []string{`C:\work`}))
		target.StableIdentity.StorageConnections = append(target.StableIdentity.StorageConnections, connection)
		at := uint64(110 - i*10)
		views = append(views, core.TargetStorageView{
			Host: target.Host, Connection: connection, SampledAtEpochSeconds: &at,
			Filesystems: []core.FilesystemView{{
				FilesystemSpace: core.FilesystemSpace{Mount: `C:\`, TotalBytes: 100 << 30},
				Condition:       core.StorageConditionFull,
			}},
		})
	}
	var state core.TargetCapacityState
	if row := core.NewHostCapacityRow(&target, &state, views); len(row.Filesystems) != 0 {
		t.Fatalf("unanswered route inherited storage: %+v", row)
	}
	probeErr := "Windows capacity helper failed"
	state.Apply(nil, &probeErr, 120, 1)
	row := core.NewHostCapacityRow(&target, &state, views)
	if row.HasReading || row.ProbeError == nil || state.SampledAtEpochSeconds != nil ||
		len(row.Filesystems) != 1 || row.Filesystems[0].Mount != `C:\` || row.Filesystems[0].Condition != core.StorageConditionFull ||
		row.SampledAtEpochSeconds == nil || *row.SampledAtEpochSeconds != 100 {
		t.Fatalf("want failed first probe with full disk and oldest storage timestamp 100, got %+v", row)
	}
	client := row
	client.StorageViews = nil
	for _, reading := range []core.HostCapacityRow{row, client} {
		for _, now := range []uint64{120, 190} {
			if reason, stale := reading.Staleness(now); stale {
				t.Fatalf("fresh storage marked stale at %d: %s", now, reason)
			}
		}
		if reason, stale := reading.Staleness(191); !stale || strings.Contains(reason, probeErr) {
			t.Fatalf("expected stale storage by age at 191, got %q", reason)
		}
	}
	state.Apply(&core.DeploymentCapacityUsage{CPUPercent: new(uint8(37))}, nil, 121, 2)
	state.Apply(nil, &probeErr, 122, 3)
	retained := core.NewHostCapacityRow(&target, &state, views)
	if reason, stale := retained.Staleness(122); !retained.HasReading || !stale || !strings.Contains(reason, probeErr) {
		t.Fatalf("expected retained CPU reading stale on probe failure, got %q", reason)
	}
}
