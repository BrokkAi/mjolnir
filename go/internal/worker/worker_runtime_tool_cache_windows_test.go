package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// #1982: A verbatim target can depend on a writable intermediate junction
// even when both the configured name and the final directory are outside it.
func TestHostMbxExtendedLengthPaths(t *testing.T) {
	extended := func(path string) string {
		t.Helper()
		name, err := core.ExtendedLengthPath(path)
		toolCacheMust(t, err)
		return name
	}
	root := t.TempDir()
	roaming := filepath.Join(root, "Roaming")
	local := filepath.Join(root, "Local")
	cache := filepath.Join(local, "mbx")
	writable := filepath.Join(root, "checkout")
	target := filepath.Join(root, "targets")
	config := filepath.Join(roaming, "mbx", "config.toml")
	for _, dir := range []string{filepath.Dir(config), cache, writable, target} {
		toolCacheMust(t, os.MkdirAll(dir, 0o755))
	}

	inner := filepath.Join(writable, "redirect")
	outer := filepath.Join(root, "alias")
	toolCacheMust(t, core.InstallDirectoryLink(target, inner))
	t.Cleanup(func() { toolCacheMust(t, os.Remove(inner)) })
	toolCacheMust(t, core.InstallDirectoryLink(inner, outer))
	t.Cleanup(func() { toolCacheMust(t, os.Remove(outer)) })
	toolCacheMust(t, os.WriteFile(config, fmt.Appendf(nil, "[target]\nroot = %q\n", extended(outer)), 0o600))

	env := map[string]string{"AppData": extended(roaming), "LocalAppData": extended(local)}
	want := []string{gitSandboxCanonical(extended(cache)), gitSandboxCanonical(target)}
	if got := hostMbxWritableDirectories(env, nil, false); !slices.Equal(got, want) {
		t.Fatalf("trusted junctions granted %q, want %q", got, want)
	}
	if got := hostMbxWritableDirectories(env, []string{writable}, false); !slices.Equal(got, want[:1]) {
		t.Fatalf("writable intermediate junction granted %q, want %q", got, want[:1])
	}
}
