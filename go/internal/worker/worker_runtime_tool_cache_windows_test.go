package worker

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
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
	root, err := core.Canonicalize(t.TempDir())
	toolCacheMust(t, err)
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

	env := map[string]string{"AppData": extended(roaming), "LocalAppData": extended(local)}
	check := func(candidate, destination, parent string) {
		t.Helper()
		toolCacheMust(t, os.WriteFile(extended(config), fmt.Appendf(nil, "[target]\nroot = %q\n", candidate), 0o600))
		want := []string{extended(cache), extended(destination)}
		if got := hostMbxWritableDirectories(env, nil, false); !slices.Equal(got, want) {
			t.Fatalf("trusted %q granted %q, want %q", candidate, got, want)
		}
		if got := hostMbxWritableDirectories(env, []string{parent}, false); !slices.Equal(got, want[:1]) {
			t.Fatalf("%q through writable %q granted %q, want %q", candidate, parent, got, want[:1])
		}
	}
	check(extended(outer), target, writable)
	// A relative root joins the verbatim cache directory, which resolves its
	// dot steps to the sibling junction rather than leaving them as raw names.
	check("../../alias", target, writable)
	suffix := filepath.Join(strings.Repeat("a", 140), strings.Repeat("b", 140))
	deepTarget := filepath.Join(target, suffix)
	toolCacheMust(t, os.MkdirAll(extended(deepTarget), 0o755))
	check(extended(filepath.Join(outer, suffix)), deepTarget, writable)
	check("../../alias/"+filepath.ToSlash(suffix), deepTarget, writable)

	// Create the junction at a short name for mklink, then move its parent
	// beyond MAX_PATH. Either spelling of the parent must exclude the escape.
	stage := filepath.Join(root, "stage")
	deepWritable := filepath.Join(root, suffix, "checkout")
	toolCacheMust(t, os.Mkdir(stage, 0o755))
	toolCacheMust(t, os.MkdirAll(extended(filepath.Dir(deepWritable)), 0o755))
	redirect := filepath.Join(stage, "redirect")
	toolCacheMust(t, core.InstallDirectoryLink(target, redirect))
	t.Cleanup(func() { toolCacheMust(t, os.Remove(extended(redirect))) })
	toolCacheMust(t, os.Rename(stage, extended(deepWritable)))
	redirect = filepath.Join(deepWritable, "redirect")
	candidate := filepath.Join(redirect, suffix)
	check(extended(candidate), deepTarget, deepWritable)
	check(candidate, deepTarget, extended(deepWritable))
}

func TestMbxPathInfoCapturesIdentityBeforeRename(t *testing.T) {
	root := t.TempDir()
	old := filepath.Join(root, "old")
	moved := filepath.Join(root, "moved")
	toolCacheMust(t, os.Mkdir(old, 0o755))
	before, err := mbxPathInfo(old)
	toolCacheMust(t, err)
	toolCacheMust(t, os.Rename(old, moved))
	after, err := mbxPathInfo(moved)
	toolCacheMust(t, err)
	if !os.SameFile(before, after) {
		t.Fatal("mbxPathInfo lost directory identity after rename")
	}
}
