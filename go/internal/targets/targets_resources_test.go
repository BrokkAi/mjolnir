// Port of the tests in mj-targets/src/targets/resources.rs.

package targets

import (
	"fmt"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestDarwinCapacityUsesReportedPageSizeAndLastCPUSample(t *testing.T) {
	for _, pageSize := range []uint64{4096, 16384} {
		directory := t.TempDir()
		for _, fake := range []struct{ name, body string }{
			{"sysctl", "case $2 in hw.memsize) echo 17179869184;; hw.logicalcpu) echo 8;; *) exit 1;; esac"},
			{"vm_stat", fmt.Sprintf("printf '%%s\\n' 'Mach Virtual Memory Statistics: (page size of %d bytes)' 'Pages active: 100.' 'Pages inactive: 900.' 'Pages wired down: 200.' 'Pages occupied by compressor: 300.'", pageSize)},
			{"top", "printf '%s\\n' 'CPU usage: 10.00% user, 10.00% sys, 80.00% idle' 'CPU usage: 20.00% user, 10.00% sys, 70.00% idle'"},
		} {
			core.InstallFakeCommand(directory, fake.name, "#!/bin/sh\n"+fake.body+"\n")
		}
		script := "set -eu\n" + darwinHostResourceUsageScript
		command := core.NewCommandSpec("sh", []string{"-c", script})
		command.Env["PATH"] = filepath.ToSlash(directory) + ":/usr/bin:/bin"
		output, err := core.ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status != 0 {
			t.Fatalf("status %d: %s", output.Status, output.Stderr)
		}
		usage, err := ParseHostCapacity(output.Stdout)
		if err != nil {
			t.Fatal(err)
		}
		if usage.MemoryUsedBytes != 600*pageSize {
			t.Fatalf("memory used = %d, want %d", usage.MemoryUsedBytes, 600*pageSize)
		}
		if usage.MemoryTotalBytes != 17_179_869_184 {
			t.Fatalf("memory total = %d", usage.MemoryTotalBytes)
		}
		if usage.LogicalCores != 8 {
			t.Fatalf("logical cores = %d", usage.LogicalCores)
		}
		if usage.CPUPercent == nil || *usage.CPUPercent != 30 {
			t.Fatalf("cpu percent = %v", usage.CPUPercent)
		}

		core.InstallFakeCommand(directory, "vm_stat", "#!/bin/sh\nexit 7\n")
		output, err = core.ProcessExecutor{}.Execute(&command)
		if err != nil {
			t.Fatal(err)
		}
		if output.Status == 0 {
			t.Fatal("a failing vm_stat still produced a sample")
		}
	}
}

func TestHostCapacityAcceptsOptionalEc2InstanceType(t *testing.T) {
	sample := "memory.max=68719476736\nmemory.current=8589934592\ncpu.percent=20\nlogical.cores=16\n"
	legacy, err := ParseHostCapacity([]byte(sample))
	if err != nil {
		t.Fatal(err)
	}
	if legacy.EC2InstanceType != nil {
		t.Fatalf("instance type = %q", *legacy.EC2InstanceType)
	}
	output := sample + "ec2.instance_type= c8id.4xlarge \n"
	sampled, err := ParseHostCapacity([]byte(output))
	if err != nil {
		t.Fatal(err)
	}
	if sampled.EC2InstanceType == nil || *sampled.EC2InstanceType != "c8id.4xlarge" {
		t.Fatalf("instance type = %v", sampled.EC2InstanceType)
	}
	if sampled.HostMemory() != legacy.HostMemory() {
		t.Fatalf("host memory %+v != %+v", sampled.HostMemory(), legacy.HostMemory())
	}
}

func TestSSHCapacityMachineFingerprint(t *testing.T) {
	const sample = "memory.max=1024\nmemory.current=512\ncpu.percent=5\nlogical.cores=4\n"
	digest := strings.Repeat("b", 64)
	for _, platform := range []string{"Linux", "Darwin"} {
		// Check the exact hash input without requiring both platforms' utilities.
		fixture := `
uname() { echo "$test_platform"; }
cat() { [ "$available" = yes ] && echo 0123456789abcdef0123456789abcdef; }
ioreg() { [ "$available" = yes ] && echo '    "IOPlatformUUID" = "01234567-89AB-CDEF-0123-456789ABCDEF"'; }
sha256sum() {
    read -r input || :
    [ "$input" = "mjolnir:capacity:v1:$test_platform:0123456789abcdef0123456789abcdef" ] || exit 1
    echo "` + digest + `  -"
}
shasum() { [ "$*" = "-a 256" ] && sha256sum; }
`
		for _, want := range []string{digest, ""} {
			available, prefix := "no", ""
			if want != "" {
				available = "yes"
				prefix = "machine.fingerprint=" + digest + "\n"
			}
			script := "set -eu\n" + fixture + machineFingerprintScript + "printf '%s' '" + sample + "'"
			command := core.NewCommandSpec("sh", []string{"-c", script})
			command.Env["test_platform"] = platform
			command.Env["available"] = available
			output, err := core.ProcessExecutor{}.Execute(&command)
			if err != nil || output.Status != 0 || string(output.Stdout) != prefix+sample || len(output.Stderr) != 0 {
				t.Fatalf("%s probe output = %+v, error = %v", platform, output, err)
			}
			usage, err := ParseHostCapacity(output.Stdout)
			if err != nil || usage.MachineFingerprint != want {
				t.Fatalf("%s fingerprint = %q, want %q, error = %v", platform, usage.MachineFingerprint, want, err)
			}
		}
	}
	usage, err := ParseHostCapacity([]byte(sample + "machine.fingerprint=invalid\n"))
	if err != nil || usage.MachineFingerprint != "" {
		t.Fatalf("invalid fingerprint = %q, error = %v", usage.MachineFingerprint, err)
	}
}
