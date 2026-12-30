package worker

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"unicode/utf16"

	"golang.org/x/sys/windows"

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
	entry := filepath.Join(root, "entry")
	toolCacheMust(t, os.Mkdir(entry, 0o755))
	outer := filepath.Join(entry, "alias")
	toolCacheMust(t, core.InstallDirectoryLink(target, inner))
	t.Cleanup(func() { toolCacheMust(t, os.Remove(inner)) })
	toolCacheMust(t, core.InstallDirectoryLink(inner, outer))
	t.Cleanup(func() { toolCacheMust(t, os.Remove(outer)) })

	checkTrace := func(path, want string, parents ...string) {
		t.Helper()
		got := resolveMbxPathWithLookups(path, true)
		if !got.ok || got.canonical != want {
			t.Fatalf("resolve %q = %q (ok=%v), want %q", path, got.canonical, got.ok, want)
		}
		for _, parent := range []string{entry, writable} {
			info, err := mbxPathInfo(parent)
			toolCacheMust(t, err)
			if sameFileIn(got.consulted, info) != slices.Contains(parents, parent) || sameFileIn(got.resolvedInfos, info) {
				t.Errorf("wrong intermediate junction parent trace for %q via %q", path, parent)
			}
		}
	}
	checkTrace(target, target)
	checkTrace(extended(inner), extended(target), writable)
	checkTrace(extended(outer), extended(target), entry, writable)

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
	// dot steps to the junction rather than leaving them as raw names.
	check("../../entry/alias", target, writable)
	suffix := filepath.Join(strings.Repeat("a", 140), strings.Repeat("b", 140))
	deepTarget := filepath.Join(target, suffix)
	toolCacheMust(t, os.MkdirAll(extended(deepTarget), 0o755))
	checkTrace(deepTarget, extended(deepTarget))
	checkTrace(extended(filepath.Join(outer, suffix)), extended(deepTarget), entry, writable)
	check(extended(filepath.Join(outer, suffix)), deepTarget, writable)
	check("../../entry/alias/"+filepath.ToSlash(suffix), deepTarget, writable)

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

// installExactJunction makes link a junction to the verbatim path target.
// core.InstallDirectoryLink cannot: mklink normalizes its target, which drops
// a trailing dot.
func installExactJunction(target, link string) error {
	if err := os.Mkdir(link, 0o700); err != nil {
		return err
	}
	name, err := windows.UTF16PtrFromString(link)
	if err != nil {
		return err
	}
	handle, err := windows.CreateFile(name, windows.GENERIC_WRITE, 0, nil, windows.OPEN_EXISTING,
		windows.FILE_FLAG_BACKUP_SEMANTICS|windows.FILE_FLAG_OPEN_REPARSE_POINT, 0)
	if err != nil {
		return err
	}
	defer windows.CloseHandle(handle) //nolint:errcheck // the control call below reports the write
	plain := strings.TrimPrefix(target, `\\?\`)
	substitute := utf16.Encode([]rune(`\??\` + plain))
	display := utf16.Encode([]rune(plain))
	// REPARSE_DATA_BUFFER for a mount point: the tag, the length of what
	// follows its reserved field, then the offset and length in bytes of each
	// name, then both names, each ended by a NUL.
	names := append(append(append(substitute, 0), display...), 0)
	fields := []uint16{0, uint16(2 * len(substitute)), uint16(2 * (len(substitute) + 1)), uint16(2 * len(display))}
	data := binary.LittleEndian.AppendUint32(nil, windows.IO_REPARSE_TAG_MOUNT_POINT)
	data = binary.LittleEndian.AppendUint16(data, uint16(2*(len(fields)+len(names))))
	data = binary.LittleEndian.AppendUint16(data, 0)
	for _, value := range append(fields, names...) {
		data = binary.LittleEndian.AppendUint16(data, value)
	}
	var returned uint32
	return windows.DeviceIoControl(handle, windows.FSCTL_SET_REPARSE_POINT, &data[0], uint32(len(data)), nil, 0, &returned, nil)
}

func TestMbxGrantPreservesVerbatimJunctionDestination(t *testing.T) {
	root, err := core.Canonicalize(t.TempDir())
	toolCacheMust(t, err)
	extended, err := core.ExtendedLengthPath(root)
	toolCacheMust(t, err)
	ordinary := filepath.Join(root, "cache")
	dotted := filepath.Join(extended, "cache.")
	toolCacheMust(t, os.Mkdir(ordinary, 0o700))
	toolCacheMust(t, os.Mkdir(dotted, 0o700))
	t.Cleanup(func() { toolCacheMust(t, os.Remove(dotted)) })

	alias := filepath.Join(root, "alias")
	toolCacheMust(t, installExactJunction(dotted, alias))
	t.Cleanup(func() { toolCacheMust(t, os.Remove(alias)) })
	env := map[string]string{"MBX_CACHE_DIR": alias}
	config := core.WorkerLaunchConfig{
		Harness:               core.HarnessKindCodex,
		AdditionalDirectories: []string{ordinary + "."},
	}
	got := resolveSessionDirectories(&config, env)
	if !slices.Equal(got.toolCache, []string{dotted}) || !slices.Equal(got.additional, []string{ordinary + ".", dotted}) {
		t.Fatalf("junction grant = %+v, want both spellings with only %q added by mbx", got, dotted)
	}
	if duplicate := hostMbxWritableDirectories(env, []string{dotted}, false); len(duplicate) != 0 {
		t.Fatalf("already writable junction target granted again: %q", duplicate)
	}
}

func TestMbxCanDropVerbatimPrefix(t *testing.T) {
	for _, root := range []string{`C:\`, `\\server\share\`} {
		if !canDropVerbatimPrefix(root + `cache\targets`) {
			t.Errorf("rejected ordinary directory under %q", root)
		}
		for _, suffix := range []string{
			"cache.", "cache ", `cache.\targets`, `cache \targets`,
			`CON`, `NUL\targets`, `folder\LPT1`, strings.Repeat("\U00010000", windows.MAX_PATH/2),
		} {
			if canDropVerbatimPrefix(root + suffix) {
				t.Errorf("dropped prefix from %q", root+suffix)
			}
		}
	}
}

func TestMbxPathCapturesIdentitiesBeforeReplacement(t *testing.T) {
	root, err := core.Canonicalize(t.TempDir())
	toolCacheMust(t, err)
	old := filepath.Join(root, "Cache")
	moved := filepath.Join(root, "moved")
	create := func() {
		t.Helper()
		toolCacheMust(t, os.Mkdir(old, 0o755))
		toolCacheMust(t, os.WriteFile(filepath.Join(old, "Config.toml"), nil, 0o600))
	}
	create()
	writableRoot, err := mbxPathInfo(old)
	toolCacheMust(t, err)
	path := filepath.Join(root, "cache", "config.toml")
	got := resolveMbxPathWithLookups(path, false)
	if !got.ok || got.canonical != filepath.Join(old, "Config.toml") {
		t.Fatalf("resolve %q = %q (ok=%v), want stored spelling", path, got.canonical, got.ok)
	}
	// Leave the first identity comparisons until both names have been reused.
	toolCacheMust(t, os.Rename(old, moved))
	create()
	for _, dir := range []string{moved, old} {
		parent, err := mbxPathInfo(dir)
		toolCacheMust(t, err)
		leaf, err := mbxPathInfo(filepath.Join(dir, "Config.toml"))
		toolCacheMust(t, err)
		match := dir == moved
		if os.SameFile(writableRoot, parent) != match || sameFileIn(got.consulted, parent) != match ||
			sameFileIn(got.resolvedInfos, parent) != match ||
			sameFileIn(got.resolvedInfos, leaf) != match || os.SameFile(got.info, leaf) != match {
			t.Errorf("captured identities should match %q: %v", dir, match)
		}
	}
}

func TestMbxPathRejectsWildcardsAndFilesAsDirectories(t *testing.T) {
	root := t.TempDir()
	file := filepath.Join(root, "config.toml")
	toolCacheMust(t, os.WriteFile(file, nil, 0o600))
	if resolveMbxPathWithLookups(file, true).ok {
		t.Error("accepted file as directory")
	}
	for _, path := range []string{filepath.Join(file, "child"), filepath.Join(root, "config.*"), filepath.Join(root, "confi?.toml")} {
		extended, err := core.ExtendedLengthPath(path)
		toolCacheMust(t, err)
		for _, name := range []string{path, extended} {
			if resolveMbxPathWithLookups(name, false).ok {
				t.Errorf("accepted %q", name)
			}
		}
	}
}

func TestMbxPathRefusesDeviceAndInvalidVerbatimNames(t *testing.T) {
	for _, path := range []string{
		`\\?\PIPE\mbx`, `\\?\GLOBALROOT\Device`, `\\?\Volume{abc}\cache`,
		`\\?\C:`, `\\?\C:\cache\..\outside`, `\\?\UNC\server\share\cache/child`,
	} {
		if resolveMbxPathWithLookups(path, true).ok {
			t.Errorf("accepted %q", path)
		}
	}
}

func TestMbxPathRejectsIncompleteVolumeJunctionTrace(t *testing.T) {
	root, err := core.Canonicalize(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	root = core.WindowsPathWithoutVerbatimPrefix(root)
	drive := filepath.VolumeName(root)
	mount, err := windows.UTF16PtrFromString(drive + `\`)
	if err != nil {
		t.Fatal(err)
	}
	var volume [windows.MAX_PATH]uint16
	if err := windows.GetVolumeNameForVolumeMountPoint(mount, &volume[0], uint32(len(volume))); err != nil {
		t.Fatal(err)
	}
	cache := filepath.Join(root, "cache")
	if err := os.Mkdir(cache, 0o700); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(windows.UTF16ToString(volume[:]), cache[len(drive):])
	link := filepath.Join(root, "alias")
	if err := core.InstallDirectoryLink(target, link); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := os.Remove(link); err != nil {
			t.Error(err)
		}
	})

	if got, err := core.Canonicalize(link); err != nil || got != link {
		t.Fatalf("ordinary resolution = %q, %v, want %q", got, err, link)
	}
	if resolveMbxPathWithLookups(link, true).ok {
		t.Fatalf("accepted %q through volume junction to %q", link, target)
	}
}

func TestWindowsToolCacheUsesTheAccountEnvironment(t *testing.T) {
	root := core.ShortTempDir(t)
	t.Chdir(root)
	checkout := filepath.Join(root, "checkout")
	home := filepath.Join(root, "profile")
	local := filepath.Join(root, "redirected local")
	roaming := filepath.Join(root, "redirected roaming")
	tools := filepath.Join(root, "tools")
	for _, dir := range []string{checkout, home, local, roaming, tools} {
		toolCacheMust(t, os.MkdirAll(dir, 0o755))
	}
	for _, file := range []string{"go.mod", "nx.json", "turbo.json", "Makefile"} {
		toolCacheMust(t, os.WriteFile(filepath.Join(checkout, file), nil, 0o644))
	}
	cache := filepath.Join(root, "explicit Go cache")
	env := launcherEnvironment{
		"UserProfile": home, "LocalAppData": local, "AppData": roaming,
		"Path": tools, "PathExt": ".EXE", "GoCache": cache, "GoFlags": "-trimpath=false",
		"Mj_Tool_Cache_Dir":     filepath.Join(home, ".cache", "mjolnir", "build"),
		"Mj_Tool_Cache_Project": "example", "Mj_Tool_Cache_Home": "private",
		"Mj_Nx_Home_Dir": filepath.Join(home, ".nx"),
	}
	for _, name := range []string{"mbx", "make"} {
		installTestBuildTool(t, env, tools, name, "")
	}
	if notices := restoreToolCacheRoots(env); len(notices) != 0 {
		t.Fatal(notices)
	}
	toolCacheMust(t, toolCachePrepare(checkout, env))
	for name, want := range map[string]string{
		"LOCALAPPDATA": local, "APPDATA": roaming, "GOCACHE": cache, "GOFLAGS": "-trimpath=false",
		"MJ_TOOL_CACHE_HOME": filepath.Join(root, "private"),
		"PATH":               env["MJ_BUILD_TOOL_BIN"] + ";" + tools,
	} {
		count := 0
		for key, got := range env {
			if strings.EqualFold(name, key) {
				count++
				if got != want {
					t.Errorf("%s = %q, want %q", key, got, want)
				}
			}
		}
		if count != 1 {
			t.Errorf("%s appears %d times", name, count)
		}
	}
	if !strings.HasPrefix(env["TURBO_CACHE_DIR"], filepath.Join(env["Mj_Tool_Cache_Dir"], "projects")+"\\") {
		t.Fatalf("TURBO_CACHE_DIR = %q", env["TURBO_CACHE_DIR"])
	}
	args := []string{"target & %literal%", "two words"}
	output, err := toolCacheTestRun(checkout, env, "make", args...)
	toolCacheMust(t, err)
	if want := []string{"<exec>", "<" + launcherPath(tools, "make") + ">", "<target & %literal%>", "<two words>"}; !slices.Equal(toolCacheLines(output), want) {
		t.Fatalf("mbx exec arguments %q, want %q", output, want)
	}
	env["Mj_Mbx_Exec_Active"] = "1"
	output, err = toolCacheTestRun(checkout, env, "make", args...)
	toolCacheMust(t, err)
	if output != "<target & %literal%>\n<two words>\n" {
		t.Fatalf("nested make went through mbx again: %q", output)
	}
}

func TestWindowsToolCacheKeepsExistingMbxConfiguration(t *testing.T) {
	root := core.ShortTempDir(t)
	user := filepath.Join(root, "mbx")
	toolCacheMust(t, os.Mkdir(user, 0o755))
	toolCacheMust(t, os.WriteFile(filepath.Join(user, "config.toml"), []byte("account"), 0o644))
	for _, name := range []string{"first", "second"} {
		shared := filepath.Join(root, name)
		toolCacheMust(t, os.Mkdir(shared, 0o755))
		toolCacheMust(t, os.WriteFile(filepath.Join(shared, "config.toml"), []byte(name), 0o644))
		env := map[string]string{"AppData": root, "Mj_Mbx_Config_Dir": shared}
		toolCacheMust(t, linkBuildCacheConfiguration(context.Background(), env))
		data, err := os.ReadFile(filepath.Join(user, "config.toml"))
		toolCacheMust(t, err)
		if string(data) != "account" {
			t.Fatal("account configuration overwritten")
		}
	}
}

func TestWindowsToolCacheNxGrantWithoutGeneralCache(t *testing.T) {
	root := core.ShortTempDir(t)
	nx := filepath.Join(root, "login", ".nx")
	blocked := filepath.Join(root, "nx.json")
	toolCacheMust(t, os.WriteFile(blocked, []byte("{}"), 0o600))
	env := launcherEnvironment{
		"MJ_TOOL_CACHE_DIR": blocked,
		"MJ_NX_HOME_DIR":    nx,
		"USERPROFILE":       filepath.Join(root, "session"),
	}
	notices := restoreToolCacheRoots(env)
	if len(notices) != 1 || env["MJ_TOOL_CACHE_DIR"] != "" || env["MJ_NX_HOME_DIR"] != nx {
		t.Fatalf("expected only the general cache to fail: %v, notices = %v", env, notices)
	}
	toolCacheMust(t, toolCachePrepare(root, env))
	grants := resolveSessionDirectories(&core.WorkerLaunchConfig{}, env)
	if _, ok := env.get("MJ_NX_HOME_DIR"); ok || slices.Contains(grants.toolCache, nx) || slices.Contains(grants.additional, nx) {
		t.Fatalf("login Nx cache still configured: %v, grants = %+v", env, grants)
	}
}

func TestWindowsToolCacheGradleUnreadableInitEntry(t *testing.T) {
	testGradleStagingFailure(t, func(t *testing.T, dir string) {
		path := filepath.Join(dir, "README.txt")
		toolCacheMust(t, os.WriteFile(path, []byte("notes"), 0o600))
		// Keep the entry visible to directory scans but deny reads of its contents.
		lock, err := core.AcquireFileLockBlocking(path)
		toolCacheMust(t, err)
		t.Cleanup(func() { toolCacheMust(t, lock.Release()) })
		if _, err := os.ReadFile(path); !errors.Is(err, windows.ERROR_LOCK_VIOLATION) {
			t.Fatalf("reading locked Gradle fixture: got %v, want ERROR_LOCK_VIOLATION", err)
		}
	})
}

func TestToolCacheReadsGoSettingsFromAppData(t *testing.T) {
	runGoSettingsCases(t, []goSettingsCase{
		{
			name: "appdata_names_the_default_file", goProject: true,
			file:  "roaming/go/env",
			saved: "GOCACHE=/saved\nGOFLAGS=-mod=vendor\n",
			env:   map[string]string{"APPDATA": "$ROOT/roaming"}, unset: []string{"GOENV"},
			wantCache: "/saved", wantFlags: "-mod=vendor -trimpath",
		},
		{
			name: "relative_appdata_leaves_both_untouched", goProject: true,
			file:  "roaming/go/env",
			saved: "GOCACHE=/saved\nGOFLAGS=-mod=vendor\n",
			env:   map[string]string{"APPDATA": "roaming"}, unset: []string{"GOENV"},
			wantCache: goSettingsAbsent, wantFlags: goSettingsAbsent,
		},
	})
}
