//go:build !windows

package targets

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestResizeMemorySample(t *testing.T) {
	for _, tc := range []struct{ entry, root, nested string }{
		{"0::/slice/container", "memory.current", "slice/container/memory.current"},
		{"2:cpu:/other\n3:memory:/slice/container", "memory/memory.usage_in_bytes", "memory/slice/container/memory.usage_in_bytes"},
	} {
		dir := t.TempDir()
		write := func(path, value string) {
			path = filepath.Join(dir, path)
			if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
				t.Fatal(err)
			}
		}
		write("membership", tc.entry)
		write(tc.root, "100")
		script := strings.NewReplacer("/proc/self/cgroup", "membership", "/sys/fs/cgroup", ".").Replace(containerMemorySample)
		for _, want := range []string{"100", "50"} {
			if want == "50" {
				write(tc.nested, want)
			}
			cmd := exec.Command("sh", "-c", script)
			cmd.Dir = dir
			out, err := core.RunCapturingStdout(cmd)
			if err != nil || !out.Status.Success() || strings.TrimSpace(string(out.Stdout)) != want {
				t.Fatalf("%s: want %s, got %s (%s, %v)", tc.entry, want, out.Stdout, out.Stderr, err)
			}
		}
	}
}
