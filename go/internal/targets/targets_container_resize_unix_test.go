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
	for _, tc := range []struct {
		name       string
		membership string
		files      map[string]string
		want       string
		wantFail   bool
	}{
		{
			name:       "v2 root fallback",
			membership: "0::/slice/container",
			files:      map[string]string{"memory.current": "100"},
			want:       "100",
		},
		{
			name:       "v2 nested charge",
			membership: "0::/slice/container",
			files:      map[string]string{"memory.current": "100", "slice/container/memory.current": "50"},
			want:       "50",
		},
		{
			name:       "v1 memory,cpu",
			membership: "2:memory,cpu:/slice/container",
			want:       "0",
		},
		{
			name:       "v1 cpu,memory",
			membership: "2:cpu,memory:/slice/container",
			want:       "0",
		},
		{
			name:       "hybrid v2 and v1 memory",
			membership: "0::/slice/container\n2:cpu:/slice/container\n3:memory:/slice/container",
			files:      map[string]string{"slice/container/memory.current": "123"},
			want:       "0",
		},
		{
			name:       "unreadable v1 sample",
			membership: "2:memory:/slice/container",
			want:       "0",
		},
		{
			name:       "unclassifiable membership",
			membership: "2:cpu,memoryx:/slice/container",
			wantFail:   true,
		},
		{
			name:     "unreadable membership",
			wantFail: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if tc.membership != "" {
				if err := os.WriteFile(filepath.Join(dir, "membership"), []byte(tc.membership+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			for path, value := range tc.files {
				path = filepath.Join(dir, path)
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, []byte(value+"\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			script := strings.NewReplacer("/proc/self/cgroup", "membership", "/sys/fs/cgroup", ".").Replace(containerMemorySample)
			cmd := exec.Command("sh", "-c", script)
			cmd.Dir = dir
			out, err := core.RunCapturingStdout(cmd)
			if tc.wantFail {
				if err == nil && out.Status.Success() {
					t.Fatalf("expected sampling to fail, got %q", out.Stdout)
				}
				return
			}
			if err != nil || !out.Status.Success() || strings.TrimSpace(string(out.Stdout)) != tc.want {
				t.Fatalf("want %q, got %q (%s, %v)", tc.want, out.Stdout, out.Stderr, err)
			}
		})
	}
}
