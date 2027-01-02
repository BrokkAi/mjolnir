package controller

import (
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"slices"
	"testing"
)

type riverInspector struct {
	core.CommandExecutor
	output string
}

func (r riverInspector) Execute(cmd *core.CommandSpec) (core.CommandOutput, error) {
	if cmd.Program == "sh" && slices.Equal(cmd.Args[2:], []string{"mj-river-files", "/tools/adapter", "/tools/pilot"}) && cmd.SensitiveOutput {
		return core.CommandOutput{}, nil
	}
	if cmd.Program != "podman" || !slices.Equal(cmd.Args, []string{"volume", "inspect", "mj-river-one"}) || !cmd.SensitiveOutput {
		return core.CommandOutput{Status: 1}, nil
	}
	return core.CommandOutput{Stdout: []byte(r.output)}, nil
}

func TestRiverContainerProvisioning(t *testing.T) {
	c := Controller{Config: core.DefaultConfig()}
	p := core.NewHarnessProfile(core.HarnessKindRiver, t.TempDir())
	p.Environment = core.EnvironmentFromMap(map[string]string{"MJ_RIVER_TARGET": "pod", "MJ_RIVER_VOLUME": "mj-river-one", "MJ_RIVER_ACP": "/tools/adapter", "RIVER_ACP_BINARY": "/tools/pilot"})
	c.Config.Profiles["test"] = p
	session := core.SessionRecord{LastProfile: "test", TargetTemplateID: "pod"}
	target := core.TargetsTargetTemplate{Kind: core.TargetsTargetTemplateLocalPodman, Container: &core.TargetsContainerTemplate{}}
	for _, response := range []string{"", "[]", `[{"Name":"mj-river-one","Driver":"local"}]`,
		`[{"Name":"mj-river-one","Driver":"local","Labels":{"dev.mj.river":"other"}}]`,
		`[{"Name":"mj-river-one","Driver":"local","Labels":{"dev.mj.river":"pod","dev.mj.managed":"true"}}]`,
		`[{"Name":"mj-river-one","Driver":"local","Labels":{"dev.mj.river":"pod"},"Options":{"type":"nfs"}}]`} {
		if c.addRiverRuntime(&session, &target, riverInspector{output: response}) == nil || len(target.Container.ExtraRunArgs) != 0 {
			t.Fatal("accepted invalid storage", response)
		}
	}
	inspector := riverInspector{output: `[{"Name":"mj-river-one","Driver":"local","Labels":{"dev.mj.river":"pod"}}]`}
	if err := c.addRiverRuntime(&session, &target, inspector); err != nil {
		t.Fatal(err)
	}
	want := []string{"--volume", "mj-river-one:/mnt/mj-river-one:rw", "--mount", "type=bind,source=/tools/adapter,target=/mnt/mj-river-one-acp,readonly", "--mount", "type=bind,source=/tools/pilot,target=/mnt/mj-river-one-daemon,readonly"}
	if !slices.Equal(target.Container.ExtraRunArgs, want) {
		t.Fatal(target.Container.ExtraRunArgs)
	}
	target.Container.ExtraRunArgs = nil
	session.LastProfile = "other"
	if err := c.addRiverRuntime(&session, &target, nil); err != nil || len(target.Container.ExtraRunArgs) > 0 {
		t.Fatal("leaked volume into unrelated session")
	}
}
