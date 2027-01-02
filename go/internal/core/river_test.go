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
	if _, refused := TemplateLaunchRefusal(kind, TargetTemplateLocalPodman{}); refused {
		t.Fatal("expected container support")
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

func TestRiverContainerPlacement(t *testing.T) {
	p := NewHarnessProfile(HarnessKindRiver, t.TempDir())
	if p.CheckRiverPlacement("worker", true) == nil {
		t.Fatal("attached local profile to container")
	}
	bind := func(target, volume string) {
		p.Environment = EnvironmentFromMap(map[string]string{"MJ_RIVER_TARGET": target, "MJ_RIVER_VOLUME": volume})
	}
	for _, name := range []string{"", "unrelated", "mj-river-", "mj-river-/tmp", "mj-river-a:rw", "mj-river-a,b", "mj-river-a\nb"} {
		bind("worker", name)
		if p.ValidateRiverProfile() == nil {
			t.Errorf("unsafe volume %q", name)
		}
	}
	bind("", "mj-river-a")
	if p.ValidateRiverProfile() == nil {
		t.Fatal("missing target")
	}
	bind("worker", "mj-river-a")
	if err := p.ValidateRiverProfile(); err != nil {
		t.Fatal(err)
	}
	if p.CheckRiverPlacement("worker", false) == nil || p.CheckRiverPlacement("other", true) == nil {
		t.Fatal("wrong placement")
	}
	for _, template := range []TargetTemplate{TargetTemplateLocalDocker{}, TargetTemplateLocalPodman{}, TargetTemplateSshDocker{}, TargetTemplateSshPodman{}} {
		site := TemplateSite(template)
		site.TargetID = "worker"
		if err := p.EnsureReadyAt("river", site); err != nil {
			t.Fatal(err)
		}
		if _, refused := site.HarnessRefusal(HarnessKindRiver); refused {
			t.Fatal("container refused")
		}
	}
	for _, template := range []TargetTemplate{TargetTemplateSshNitro{}, TargetTemplateAppleContainer{}, TargetTemplateSshAppleContainer{}, TargetTemplateAwsEc2{}, TargetTemplateSshBare{}} {
		if _, refused := TemplateLaunchRefusal(HarnessKindRiver, template); !refused {
			t.Errorf("unsupported %T", template)
		}
	}
	cfg := DefaultConfig()
	cfg.Profiles["a"] = p
	if err := cfg.Validate(); err != nil {
		t.Fatal(err)
	}
	cfg.Profiles["b"] = p
	if cfg.Validate() == nil {
		t.Fatal("two profiles share the same RP database")
	}
	for key, value := range map[string]EnvironmentValue{
		"RIVER_ACP_TARGET": EnvironmentValueFromEnv{Value: "HOME"},
		"RIVER_PILOT_HOME": EnvironmentValueLiteral{Value: "/controller"},
		"MJ_RIVER_ACP":     EnvironmentValueLiteral{Value: "/host/file,readonly"},
		"RIVER_ACP_BINARY": EnvironmentValueLiteral{Value: "relative"},
	} {
		p.Environment = EnvironmentFromSources(map[string]EnvironmentValue{"MJ_RIVER_TARGET": EnvironmentValueLiteral{Value: "worker"}, "MJ_RIVER_VOLUME": EnvironmentValueLiteral{Value: "mj-river-a"}, key: value})
		if p.ValidateRiverProfile() == nil {
			t.Fatalf("unsafe %s", key)
		}
	}
}
