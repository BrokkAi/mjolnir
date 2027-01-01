package core

import (
	"os"
	"path/filepath"
	"runtime"
	"testing"
)

func TestRiverProfileBoundary(t *testing.T) {
	kind := HarnessKindRiver
	p := NewHarnessProfile(kind, t.TempDir())
	if p.AuthScheme().SyncsLogin() || p.AuthScheme().UsesNativeLoginFile() {
		t.Fatal("River owns authentication")
	}
	if _, refused := TemplateLaunchRefusal(kind, TargetTemplateSshBare{}); !refused {
		t.Fatal("would forward the host's River home")
	}
	if _, refused := TemplateLaunchRefusal(kind, TargetTemplateLocalPodman{}); !refused {
		t.Fatal("unexpected container support")
	}
	if _, refused := WorkspaceLaunchRefusal(kind, nil, true); !refused {
		t.Fatal("unexpected additional directories")
	}
	if runtime.GOOS != "linux" {
		return
	}
	alias := filepath.Join(t.TempDir(), "alias")
	if err := os.Symlink(p.Home, alias); err != nil {
		t.Fatal(err)
	}
	for _, root := range []string{"", "relative", filepath.Join(alias, "new"), p.Home, filepath.Join(p.Home, "data"), CurrentDataLayout().Root()} {
		p.Environment = EnvironmentFromMap(map[string]string{"RIVER_PILOT_HOME": root})
		if err := p.ValidateRiverProfile(); err == nil {
			t.Errorf("unsafe River root %q accepted", root)
		}
	}
	p.Environment = EnvironmentFromMap(map[string]string{"RIVER_PILOT_HOME": t.TempDir()})
	if err := p.ValidateRiverProfile(); err != nil {
		t.Fatal(err)
	}
	cfg := DefaultConfig()
	cfg.Profiles["river"] = p
	if same, err := cfg.NativeContinuity(kind, "other", "river"); err != nil || same {
		t.Fatal("cannot import sessions from another daemon")
	}
}
