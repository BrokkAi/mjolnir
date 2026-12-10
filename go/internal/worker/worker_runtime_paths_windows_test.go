//go:build windows

package worker

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestWorkerRuntimeWindowsPaths(t *testing.T) {
	for _, tc := range []struct {
		path string
		want []string
	}{
		{`C:\`, []string{`C:`, `\`}},
		{`C:relative`, []string{`C:`, `relative`}},
		{`\\server\share\x`, []string{`\\server\share`, `\`, `x`}},
		{`C:/Mixed\./Child`, []string{`C:`, `\`, `Mixed`, `Child`}},
	} {
		if got := workerRuntimePathComponents(tc.path); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%q: %q want %q", tc.path, got, tc.want)
		}
	}

	for _, tc := range []struct {
		path, base, relative string
		inside               bool
	}{
		{`C:\Repo\.git\hooks`, `c:/repo`, `.git\hooks`, true},
		{`C:\Repository\.git`, `C:\repo`, "", false},
		{`D:\repo\.git`, `C:\repo`, "", false},
		{`\\server\share\Repo\.git`, `\\SERVER\SHARE\repo`, `.git`, true},
	} {
		got, ok := workerRuntimeStripPrefix(tc.path, tc.base)
		if got != tc.relative || ok != tc.inside {
			t.Errorf("strip %q from %q = %q, %v", tc.base, tc.path, got, ok)
		}
	}
	if got, ok := workerRuntimePathParent(`C:\Repo\.git\hooks`); !ok || got != `C:\Repo\.git` {
		t.Fatalf("parent = %q, %v", got, ok)
	}
	if !workerRuntimePathEqual(`C:\REPO\.git`, `c:/repo/.git`) {
		t.Fatal("case and separators should match")
	}
	if got := workerRuntimePathComponents(`C:\Users\Mixed`); len(got) != 4 || got[2] != "Users" || got[3] != "Mixed" {
		t.Fatalf("components = %q", got)
	}
	if !gitSandboxStartsWith(`C:\Repo\.git\hooks`, `c:/repo/.GIT`) {
		t.Fatal("sandbox missed git ancestor")
	}
	home := t.TempDir()
	if err := ghRulesConfigureCodex(home, `rules\managed.rules`); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(home, "rules", "managed.rules")); err != nil {
		t.Fatal(err)
	}

}
