//go:build windows

package worker

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWorkerRuntimeWindowsPaths(t *testing.T) {
	for _, tc := range []struct {
		path string
		want []string
	}{
		{`C:`, []string{`C:`}},
		{`C:\`, []string{`C:`, `\`}},
		{`\\server\share`, []string{`\\server\share`, `\`}},
		{`\\server\share\`, []string{`\\server\share`, `\`}},
		{`\\?\C:`, []string{`\\?\C:`, `\`}},
		{`\\?\UNC\server\share`, []string{`\\?\UNC\server\share`, `\`}},
		{`\\.\C:`, []string{`\\.\C:`, `\`}},
		{`C:relative`, []string{`C:`, `relative`}},
		{`\\server\share\x`, []string{`\\server\share`, `\`, `x`}},
		{`C:/Mixed\./Child`, []string{`C:`, `\`, `Mixed`, `Child`}},
	} {
		if got := workerRuntimePathComponents(tc.path); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: %q want %q", tc.path, got, tc.want)
		}
	}

	for _, tc := range []struct{ a, b string }{
		{`\\server\share`, `\\server\share\`},
		{`\\?\C:`, `\\?\C:\`},
		{`\\?\UNC\server\share`, `\\?\UNC\server\share\`},
		{`\\.\C:`, `\\.\C:\`},
		{`//server/share/Dir`, `\\SERVER\share\Dir`},
		{`\\σ\share\Dir`, `\\ς\SHARE\Dir`},
		{`//?/C:/Dir`, `\\?\c:\Dir`},
		{`//?/UNC/Server/Share/Dir`, `\\?\UNC\server\share\Dir`},
		{`//./C:/Dir`, `\\.\c:\Dir`},
	} {
		if got := gitSandboxPathCompare(tc.a, tc.b); got != 0 {
			t.Errorf("sandbox ordering differs: %q and %q: %d", tc.a, tc.b, got)
		}
		if !workerRuntimePathEqual(tc.a, tc.b) {
			t.Errorf("paths differ: %q and %q", tc.a, tc.b)
		}
		if _, ok := workerRuntimeStripPrefix(tc.a, tc.b); !ok {
			t.Errorf("prefix differs: %q and %q", tc.a, tc.b)
		}
	}
	if got := workerRuntimePathComponents(`//server/share/Dir`); len(got) == 0 || got[0] != `//server/share` {
		t.Fatalf("volume spelling = %q", got)
	}

	for _, tc := range []struct {
		path, base, relative string
		inside               bool
	}{
		{`C:\Repo\.git\hooks`, `c:/Repo`, `.git\hooks`, true},
		{`C:\Repository\.git`, `C:\repo`, "", false},
		{`D:\repo\.git`, `C:\repo`, "", false},
		{`\\server\share\Repo\.git`, `\\SERVER\SHARE\Repo`, `.git`, true},
	} {
		got, ok := workerRuntimeStripPrefix(tc.path, tc.base)
		if got != tc.relative || ok != tc.inside {
			t.Errorf("strip %q from %q = %q, %v", tc.base, tc.path, got, ok)
		}
	}
	if got, ok := workerRuntimePathParent(`C:\Repo\.git\hooks`); !ok || got != `C:\Repo\.git` {
		t.Fatalf("parent = %q, %v", got, ok)
	}
	if !workerRuntimePathEqual(`C:\Repo\.git`, `c:/Repo/.git`) || workerRuntimePathEqual(`C:\REPO\.git`, `c:/repo/.git`) {
		t.Fatal("volume case should fold; ordinary components should not")
	}
	if got := workerRuntimePathComponents(`C:\Users\Mixed`); len(got) != 4 || got[2] != "Users" || got[3] != "Mixed" {
		t.Fatalf("components = %q", got)
	}
	if !gitSandboxStartsWith(`C:\Repo\.git\hooks`, `c:/Repo/.git`) {
		t.Fatal("sandbox missed git ancestor")
	}
	config := core.WorkerLaunchConfig{Cwd: `\\server\share`, WritableDirectories: []string{`\\server\share\`}}
	if got := acpAdditionalDirectories(&config, &directorySet{}); len(got) != 0 {
		t.Fatalf("duplicate working directory: %q", got)
	}
	home := t.TempDir()
	if err := ghRulesConfigureCodex(home, `rules\managed.rules`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "rules", "managed.rules")); err != nil {
		t.Fatal(err)
	}

}

func TestWindowsIntegrationRegistrationsAreAvailable(t *testing.T) {
	if got := launchUtilMcpSocket(`C:\worker`, true, false); got == nil {
		t.Fatalf("utility socket = %#v", got)
	}
	role := core.SubagentMcpRoleChild
	if got := launchSubagentMcpSocket(`C:\worker`, &core.WorkerLaunchConfig{}, &role, false); got == nil {
		t.Fatalf("subagent socket = %#v", got)
	}
	if got := projectHistoryMCP(&LaunchSpec{ProjectMemory: &core.ProjectMemoryLaunchConfig{}}); len(got) == 0 {
		t.Fatalf("history MCP = %#v", got)
	}
}

func TestWindowsDistinctDirectorySpellings(t *testing.T) {
	for _, tc := range []struct{ ordinary, verbatim string }{
		{`C:\repo.`, `\\?\C:\repo.`},
		{`\\server\share\repo.`, `\\?\UNC\server\share\repo.`},
	} {
		if workerRuntimePathEqual(tc.ordinary, tc.verbatim) || gitSandboxPathCompare(tc.ordinary, tc.verbatim) == 0 ||
			gitSandboxStartsWith(tc.verbatim+`\child`, tc.ordinary) {
			t.Errorf("conflated %q and %q", tc.ordinary, tc.verbatim)
		}
		config := core.WorkerLaunchConfig{Cwd: tc.ordinary, WritableDirectories: []string{tc.verbatim}}
		if got := acpAdditionalDirectories(&config, &directorySet{}); !reflect.DeepEqual(got, config.WritableDirectories) {
			t.Errorf("cwd %q dropped distinct writable directory %q: got %q", tc.ordinary, tc.verbatim, got)
		}
	}
}

func TestWindowsMbxRootVolumes(t *testing.T) {
	for _, tc := range []struct {
		parent, child string
		want          bool
	}{
		{`C:\cache`, `c:/cache/targets`, true},
		{`C:\cache`, `D:\cache\targets`, false},
		{`C:\cache`, `\\?\c:\cache\targets`, true},
		{`C:\cache.`, `\\?\c:\cache.\targets`, false},
		{`C:\cache.`, `\\?\c:\cache\targets`, true},
		{`\\?\C:\cache`, `c:\cache\targets`, true},
		{`\\?\C:\cache`, `C:\Cache\targets`, false},
		{`\\host\share\cache`, `\\?\UNC\host\share\cache\targets`, true},
		{`\\?\UNC\host\share\cache`, `\\host\share\cache\targets`, true},
		{`\\host\share\cache`, `\\?\UNC\host\other\cache\targets`, false},
		{`\\host\share\cache`, `//host/share/cache/targets`, true},
		{`\\host\share\cache`, `\\host\other\cache\targets`, false},
	} {
		if got := rawLexicallyEnters(tc.parent, tc.child); got != tc.want {
			t.Errorf("rawLexicallyEnters(%q, %q) = %t, want %t", tc.parent, tc.child, got, tc.want)
		}
	}
}
