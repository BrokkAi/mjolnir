// Port of the tests in mj-client/src/settings/page.rs, save.rs, schema.rs
// and view.rs.

package client

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestSubagentsPageExposesFourCategoryLists(t *testing.T) {
	value := settingsJSON(t, `{"subagents": {}}`)
	path := []string{}
	Expand(&value, &path)
	subagents := settingsGet(value, "subagents")
	paths := VisiblePaths([]string{"subagents"}, subagents)
	want := [][]string{
		{"subagents", "max_concurrent"},
		{"subagents", "primary"},
		{"subagents", "straightforward"},
		{"subagents", "subtle"},
		{"subagents", "oracle"},
		{"subagents", "oracle_mode"},
	}
	if !reflect.DeepEqual(paths, want) {
		t.Fatalf("paths %v", paths)
	}
}

func TestRuntimeRAMBudgetRoundTripsOverridesAndPrunesDefaults(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	var config core.Config
	if err := json.Unmarshal([]byte(fmt.Sprintf(`{
		"version": %d,
		"machines": {"remote": {"kind": "ssh", "host": "example.test"}},
		"targets": {
			"docker": {"kind": "docker", "machine": "remote"},
			"podman": {"kind": "podman"},
			"apple": {"kind": "apple-container"},
			"nitro": {"kind": "nitro", "machine": "remote", "memory_hard_limit": true},
			"bare": {"kind": "bare"}
		}
	}`, core.ConfigVersion)), &config); err != nil {
		t.Fatal(err)
	}
	if err := config.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	runtimes := []struct {
		id       string
		standard bool
	}{{"docker", false}, {"podman", false}, {"apple", true}}
	rows := func(page SettingsPage) []SettingsRow {
		var rows []SettingsRow
		for _, group := range page.Groups {
			rows = append(rows, group.Rows...)
		}
		return rows
	}
	for _, useOverrides := range []bool{true, false} {
		loaded, err := core.ConfigLoadFrom(path)
		if err != nil {
			t.Fatal(err)
		}
		original, draft := DraftOpen(&loaded)
		for _, runtime := range runtimes {
			row := []string{"targets", runtime.id, "memory_hard_limit"}
			page, err := RenderPage(draft, row[:2])
			if err != nil {
				t.Fatal(err)
			}
			index := slices.IndexFunc(rows(page), func(item SettingsRow) bool { return slices.Equal(item.Path, row) })
			if index < 0 {
				t.Fatalf("%s has no memory_hard_limit row", runtime.id)
			}
			checked := runtime.standard
			if !useOverrides {
				checked = !runtime.standard
			}
			if control := rows(page)[index].Control; control != (SettingsControlCheckbox{Checked: checked}) {
				t.Fatalf("%s control = %#v, want checked %v", runtime.id, control, checked)
			}
			if _, err := Toggle(&draft, row); err != nil {
				t.Fatal(err)
			}
		}
		for _, id := range []string{"nitro", "bare"} {
			page, err := RenderPage(draft, []string{"targets", id})
			if err != nil {
				t.Fatal(err)
			}
			if slices.ContainsFunc(rows(page), func(row SettingsRow) bool {
				return len(row.Path) > 0 && row.Path[len(row.Path)-1] == "memory_hard_limit"
			}) {
				t.Fatalf("%s offers memory_hard_limit", id)
			}
		}
		updated, err := ConfigFromDraft(draft)
		if err != nil {
			t.Fatal(err)
		}
		updatedBytes, err := json.Marshal(updated)
		if err != nil {
			t.Fatal(err)
		}
		state := core.NewStateState()
		if _, err := SaveAt(path, settingsDisplay(original), string(updatedBytes), &state); err != nil {
			t.Fatal(err)
		}

		reloaded, err := core.ConfigLoadFrom(path)
		if err != nil {
			t.Fatal(err)
		}
		for _, runtime := range runtimes {
			target := reloaded.Targets[runtime.id]
			container := target.Container()
			if container == nil {
				t.Fatalf("%s has no container", runtime.id)
			}
			limit := container.MemoryHardLimit
			if useOverrides {
				if limit == nil || *limit != !runtime.standard {
					t.Fatalf("%s memory_hard_limit = %v, want %v", runtime.id, limit, !runtime.standard)
				}
			} else if limit != nil {
				t.Fatalf("%s memory_hard_limit = %v, want none", runtime.id, *limit)
			}
			if hard := core.ContainerMemoryIsHardLimit(target); hard != (runtime.standard != useOverrides) {
				t.Fatalf("%s hard limit = %v", runtime.id, hard)
			}
		}
		body, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		want := 1
		if useOverrides {
			want = 4
		}
		if count := strings.Count(string(body), "memory_hard_limit"); count != want {
			t.Fatalf("memory_hard_limit appears %d times, want %d:\n%s", count, want, body)
		}
	}
}

// A client older than the daemon sends neither side of a settings edit with
// the fields it does not know. Those must neither conflict with nor replace
// what the file holds.
// Hard-won: #1557: once older clients could attach, their saves conflicted on fields newer than them
func TestASaveFromAClientThatPredatesAFieldKeepsTheFilesValue(t *testing.T) {
	path := filepath.Join(t.TempDir(), "config.toml")
	current := core.DefaultConfig()
	var reviewer core.SubagentChoice
	if err := json.Unmarshal([]byte(`{"model": "reviewer-model"}`), &reviewer); err != nil {
		t.Fatal(err)
	}
	current.Review.Reviewers = []core.SubagentChoice{reviewer}
	if err := current.SaveTo(path); err != nil {
		t.Fatal(err)
	}
	// `review.reviewers` is always written, so a client that predates it is
	// the only way it can be missing.
	original, err := wiretypes.SettingsToValue(current)
	if err != nil {
		t.Fatal(err)
	}
	review := settingsGet(original, "review").(jsonvalue.Object)
	review.SwapDelete("reviewers")
	settingsSet(&original, review, "review")
	updated := settingsClone(original)
	settingsSet(&updated, "right", "sessions_side")
	state := core.NewStateState()
	saved, err := SaveAt(path, settingsDisplay(original), settingsDisplay(updated), &state)
	if err != nil {
		t.Fatal(err)
	}
	if saved.SessionsSide != core.SessionsSideRight {
		t.Fatalf("sessions side %v", saved.SessionsSide)
	}
	loaded, err := core.ConfigLoadFrom(path)
	if err != nil {
		t.Fatal(err)
	}
	if len(loaded.Review.Reviewers) != 1 || loaded.Review.Reviewers[0].Model != "reviewer-model" {
		t.Fatalf("reviewers %+v", loaded.Review.Reviewers)
	}
}

// Reviewer entries are SubagentChoice tables, which reject unknown keys, so
// expanding a draft must leave them exactly as stored.
func TestExpandingADraftLeavesReviewerEntriesUnchanged(t *testing.T) {
	reviewer := settingsJSON(t, `{"model": "gpt-6-terra", "effort": "xhigh"}`)
	draft := settingsJSON(t, `{"review": {"reviewers": [{"model": "gpt-6-terra", "effort": "xhigh"}]}}`)
	path := []string{}
	Expand(&draft, &path)
	if !wiretypes.SettingsEqual(settingsPath(draft, "review", "reviewers"), []any{reviewer}) {
		t.Fatalf("reviewers %s", settingsDisplay(settingsPath(draft, "review", "reviewers")))
	}
}

func TestLegacyReviewDefaultsDoNotInsertReviewers(t *testing.T) {
	if got := Defaults([]string{"review"}, jsonvalue.Object{}); !wiretypes.SettingsEqual(got, jsonvalue.Object{}) {
		t.Fatalf("defaults %s", settingsDisplay(got))
	}
}

func TestReviewSummaryIsOffWithoutReviewersAndCountsThemOtherwise(t *testing.T) {
	theme := func(_, _ any) string { return "" }
	summary := func(review string) string {
		draft := settingsJSON(t, `{"review": `+review+`}`)
		text, ok := SectionSummary("review", draft, theme)
		if !ok {
			return "<none>"
		}
		return text
	}
	reviewer := `{"model": "gpt-6-terra", "effort": "xhigh"}`
	for _, check := range []struct{ review, want string }{
		{`{"reviewers": []}`, "Off"},
		{`{}`, "Off"},
		{`{"reviewers": [` + reviewer + `]}`, "Before push · 1 reviewer"},
		{`{"reviewers": [` + reviewer + `, ` + reviewer + `]}`, "Before push · 2 reviewers"},
		{`{"trigger": "push"}`, "Before push · automatic reviewers"},
	} {
		if got := summary(check.review); got != check.want {
			t.Errorf("summary(%s) = %q, want %q", check.review, got, check.want)
		}
	}
}

func TestReviewersCanBeEditedAndNoTriggerIsOffered(t *testing.T) {
	draft := settingsJSON(t, `{"review": {"trigger": "push", "reviewers": [{"model": "gpt-6-terra"}]}, "_reviewer_options": {"0": {"models": [{"value": "gpt-6-terra", "label": "Terra"}], "efforts": []}}}`)
	if readOnly([]string{"review", "reviewers"}, draft) {
		t.Error("the reviewer list is read only")
	}
	if readOnly([]string{"review", "reviewers", "0", "model"}, draft) {
		t.Error("a discovered reviewer's model is read only")
	}
	page, err := RenderPage(draft, []string{"review"})
	if err != nil {
		t.Fatal(err)
	}
	if page.Actions[0].ID != "review.autoconfigure" {
		t.Errorf("action %q", page.Actions[0].ID)
	}
	// The stored trigger is not a setting, so no row offers it.
	for _, group := range page.Groups {
		for _, row := range group.Rows {
			if len(row.Path) > 0 && row.Path[len(row.Path)-1] == "trigger" {
				t.Errorf("a row offers the trigger: %v", row.Path)
			}
		}
	}
}

func TestGuardianGpuClearSurvivesWireAndSave(t *testing.T) {
	config := core.DefaultConfig()
	_, draft := DraftOpen(&config)
	page := []string{"guardian"}
	path := []string{"guardian", "gpu_device"}
	render := func() SettingsControl {
		rendered, err := RenderPage(draft, page)
		if err != nil {
			t.Fatal(err)
		}
		for _, group := range rendered.Groups {
			for _, row := range group.Rows {
				if slices.Equal(row.Path, path) {
					return row.Control
				}
			}
		}
		t.Fatal("no GPU device row")
		return nil
	}
	settingsSet(&draft, uint64(7), "guardian", "gpu_device")
	choice, ok := render().(SettingsControlChoice)
	if !ok {
		t.Fatalf("expected choices, got %#v", render())
	}
	if len(choice.Choices) != 2 {
		t.Fatalf("choices = %+v", choice.Choices)
	}
	clear, err := UnmarshalSettingsEditJSON([]byte(`{"kind":"set","path":["guardian","gpu_device"],"choice":null}`))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := Apply(&draft, page, clear); err != nil {
		t.Fatal(err)
	}
	if got := settingsPath(draft, "guardian", "gpu_device"); got != nil {
		t.Fatalf("gpu_device = %#v", got)
	}
	guardian := any("guardian")
	if _, err := Apply(&draft, page, SettingsEditSet{Path: []string{"guardian", "container_permissions"}, Choice: &guardian}); err != nil {
		t.Fatal(err)
	}
	saved, err := ConfigFromDraft(draft)
	if err != nil {
		t.Fatal(err)
	}
	if saved.Guardian.ContainerPermissions != core.PermissionModeGuardian {
		t.Fatalf("container_permissions = %q", saved.Guardian.ContainerPermissions)
	}
	if saved.Guardian.GpuDevice != nil {
		t.Fatalf("gpu_device = %d", *saved.Guardian.GpuDevice)
	}
}

func TestSettingsEc2KeepDefaultsAndOverrides(t *testing.T) {
	root := t.TempDir()
	t.Setenv("MJ_CONFIG_DIR", root)
	// The key and its resources.json do not exist: visibility is path-only.
	identity := filepath.Join(root, "ec2", "0123456789abcdef0123456789abcdef", "id_ed25519")
	input := fmt.Sprintf(`{"version":%d,"machines":{"ec2":{"kind":"ssh","host":"example.test","identity_file":%q}},"targets":{"remote":{"kind":"podman","machine":"ec2"},"local":{"kind":"podman"}}}`, core.ConfigVersion, identity)
	var config core.Config
	if err := json.Unmarshal([]byte(input), &config); err != nil {
		t.Fatal(err)
	}
	_, draft := DraftOpen(&config)
	path := []string{"targets", "remote", "keep_s3"}
	if got := settingsPath(draft, path...); got != nil {
		t.Fatalf("default=%v", got)
	}
	remote := settingsPath(draft, "targets", "remote")
	local := settingsPath(draft, "targets", "local")
	if HiddenKey([]string{"targets", "remote"}, remote, "keep_s3") || !HiddenKey([]string{"targets", "local"}, local, "keep_s3") {
		t.Fatal("EC2 visibility wrong")
	}
	wantLabels := []string{"Automatic (on for Spot)", "On", "Off"}
	for i, choice := range []any{nil, true, false, nil} {
		if err := Stage(&draft, path, choice); err != nil {
			t.Fatal(err)
		}
		got := settingsPath(draft, path...)
		if _, ok := RowKindOf(draft, path[:2], path).(RowKindChoices); !ok {
			t.Fatal("keep_s3 is not a choice")
		}
		if !reflect.DeepEqual(got, choice) {
			t.Fatalf("got %v want %v", got, choice)
		}
		saved, err := ConfigFromDraft(draft)
		if err != nil {
			t.Fatal(err)
		}
		held := saved.Targets["remote"].Container().KeepS3
		if choice == nil {
			if held != nil {
				t.Fatal("default became explicit")
			}
		} else if held == nil || *held != choice.(bool) {
			t.Fatalf("bad saved choice %v", held)
		}
		if i < 3 && ChoiceLabel(path, choice, draft) != wantLabels[i] {
			t.Fatalf("bad label %q", ChoiceLabel(path, choice, draft))
		}
	}
	if err := Stage(&draft, path, true); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyValue(&draft, path, SettingInputText{Value: ""}); err != nil {
		t.Fatal(err)
	}
	if got := settingsPath(draft, path...); got != nil {
		t.Fatalf("keep_s3 not cleared: %v", got)
	}
	bucketPath := []string{"targets", "remote", "keep_bucket"}
	if err := Stage(&draft, bucketPath, "s3://bad..bucket"); err == nil {
		t.Fatal("invalid bucket accepted")
	}
	if err := Stage(&draft, bucketPath, "s3://my-bucket/prefix"); err != nil {
		t.Fatal(err)
	}
	if _, err := ApplyValue(&draft, bucketPath, SettingInputText{Value: ""}); err != nil {
		t.Fatal(err)
	}
	if err := Stage(&draft, bucketPath, "s3://my-bucket"); err != nil {
		t.Fatal(err)
	}
	if err := Stage(&draft, bucketPath, nil); err != nil {
		t.Fatal(err)
	}
	if got := settingsPath(draft, bucketPath...); got != nil {
		t.Fatalf("bucket not cleared: %v", got)
	}
	if err := Stage(&draft, []string{"targets", "remote", "machine"}, core.LocalMachineID); err != nil {
		t.Fatal(err)
	}
	remote = settingsPath(draft, "targets", "remote")
	if !HiddenKey([]string{"targets", "remote"}, remote, "keep_s3") {
		t.Fatal("fields visible on local machine")
	}
	if err := Stage(&draft, []string{"targets", "remote", "machine"}, "ec2"); err != nil {
		t.Fatal(err)
	}
	remote = settingsPath(draft, "targets", "remote")
	if HiddenKey([]string{"targets", "remote"}, remote, "keep_s3") {
		t.Fatal("fields hidden after selecting EC2")
	}
	if err := Stage(&draft, []string{"machines", "ec2", "identity_file"}, "/tmp/unmanaged-key"); err != nil {
		t.Fatal(err)
	}
	remote = settingsPath(draft, "targets", "remote")
	if !HiddenKey([]string{"targets", "remote"}, remote, "keep_s3") {
		t.Fatal("identity edit did not hide fields")
	}
	if err := Stage(&draft, []string{"machines", "ec2", "identity_file"}, identity); err != nil {
		t.Fatal(err)
	}
	remote = settingsPath(draft, "targets", "remote")
	if HiddenKey([]string{"targets", "remote"}, remote, "keep_s3") {
		t.Fatal("identity edit did not show fields")
	}
	if err := Stage(&draft, []string{"targets", "remote", "kind"}, "docker"); err != nil {
		t.Fatal(err)
	}
	remote = settingsPath(draft, "targets", "remote")
	if !HiddenKey([]string{"targets", "remote"}, remote, "keep_s3") {
		t.Fatal("fields visible for Docker")
	}

	probeCfg := core.DefaultConfig()
	probeMachine := core.MachineSsh{
		SSH:             core.SshConnection{Host: "example", ExtraArgs: []string{"-i", identity}},
		WorkspacePrefix: "work",
	}
	probeCfg.Machines["ec2"] = probeMachine
	_, probeDraft := DraftOpen(&probeCfg)
	probe := &wiretypes.MachineRuntimeProbe{
		MachineID: "ec2",
		Machine:   probeMachine,
		Finding: wiretypes.MachineFindingAnswered{
			Runtimes: []wiretypes.DaemonPair[string, core.TargetTemplate]{
				{
					First: "ec2-podman",
					Second: core.TargetTemplateSshPodman{
						SSH:               probeMachine.SSH,
						ContainerTemplate: core.ContainerTemplate{Image: "img", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}},
					},
				},
				{
					First: "ec2-nitro",
					Second: core.TargetTemplateSshNitro{
						SSH:               probeMachine.SSH,
						ContainerTemplate: core.ContainerTemplate{Image: "img", PullPolicy: core.ImagePullPolicyAuto, WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{}},
					},
				},
			},
		},
	}
	_, added, err := AddProbedRuntimes(&probeDraft, &probeCfg, *probe)
	if err != nil || len(added) != 2 {
		t.Fatalf("AddProbedRuntimes: added=%v err=%v", added, err)
	}
	for _, id := range added {
		entry := settingsPath(probeDraft, "targets", id)
		if HiddenKey([]string{"targets", id}, entry, "keep_s3") || HiddenKey([]string{"targets", id}, entry, "keep_bucket") {
			t.Fatalf("probed EC2 runtime %s hid keep S3 fields", id)
		}
		if err := Stage(&probeDraft, []string{"targets", id, "keep_s3"}, true); err != nil {
			t.Fatalf("could not stage keep_s3 on probed runtime %s: %v", id, err)
		}
	}
	if _, err := RemoveEntry(&probeDraft, []string{"machines", "ec2", "extra_args", "1"}); err != nil {
		t.Fatal(err)
	}
	for _, id := range added {
		entry := settingsPath(probeDraft, "targets", id)
		if !HiddenKey([]string{"targets", id}, entry, "keep_s3") {
			t.Fatalf("removing EC2 key from extra_args did not hide keep_s3 on %s", id)
		}
	}
}

func TestAddProbedRuntimesAfterWorkspaceEdit(t *testing.T) {
	for _, tc := range []struct {
		before, after string
		want          []string
	}{
		{"./", "~/work", []string{"builder", "builder-docker"}},
		{"~/work", "./", []string{"builder-docker"}},
	} {
		t.Run(tc.before+" to "+tc.after, func(t *testing.T) {
			ssh := core.SshConnection{Host: "builder.example.test"}
			machine := core.MachineSsh{SSH: ssh, WorkspacePrefix: tc.before}
			cfg := core.DefaultConfig()
			cfg.Machines["builder"] = machine
			_, draft := DraftOpen(&cfg)
			// The cached answer describes what the host runs. Its bare
			// template still carries the prefix from before the edit.
			probe := wiretypes.MachineRuntimeProbe{
				MachineID: "builder",
				Machine:   machine,
				Finding: wiretypes.MachineFindingAnswered{
					Runtimes: []wiretypes.DaemonPair[string, core.TargetTemplate]{
						{First: "builder", Second: core.TargetTemplateSshBare{SSH: ssh, WorkspacePrefix: tc.before, Permissions: core.PermissionModeGuardian}},
						{First: "builder-docker", Second: core.TargetTemplateSshDocker{
							SSH: ssh,
							ContainerTemplate: core.ContainerTemplate{
								Image:            DefaultImage,
								PullPolicy:       core.ImagePullPolicyAuto,
								WorkspaceStorage: core.PodmanWorkspaceStoragePodmanVolume{},
							},
						}},
					},
				},
			}
			edit := func(prefix string) core.Config {
				t.Helper()
				if err := Stage(&draft, []string{"machines", "builder", "workspace_prefix"}, prefix); err != nil {
					t.Fatal(err)
				}
				cfg, err := ConfigFromDraft(draft)
				if err != nil {
					t.Fatal(err)
				}
				return cfg
			}
			current := edit(tc.after)
			machines := len(current.Machines)
			_, added, err := AddProbedRuntimes(&draft, &current, probe)
			if err != nil {
				t.Fatal(err)
			}
			slices.Sort(added)
			if got := MachineRuntimeIDs(draft, "builder"); !slices.Equal(added, tc.want) || !slices.Equal(got, tc.want) {
				t.Fatalf("added %v, draft on builder %v, want %v", added, got, tc.want)
			}
			saved, err := ConfigFromDraft(draft)
			if err != nil {
				t.Fatal(err)
			}
			for name, config := range map[string]core.Config{"current": current, "draft": saved} {
				if len(config.Machines) != machines || len(config.Targets) != len(tc.want) {
					t.Errorf("%s machines %v, targets %v", name, config.Machines, config.Targets)
				}
				bare, ok := config.Targets["builder"].(core.TargetTemplateSshBare)
				if slices.Contains(tc.want, "builder") && (!ok || bare.WorkspacePrefix != tc.after) {
					t.Errorf("%s builder = %+v, want bare with prefix %q", name, config.Targets["builder"], tc.after)
				}
			}

			if tc.after != "./" {
				// A later edit must not leave the cached answer advertising
				// a configured Bare runtime that can no longer be used.
				edit("./")
				if got := MachineRuntimeIDs(draft, "builder"); !slices.Equal(got, []string{"builder-docker"}) {
					t.Fatalf("after changing the directory again, reported %v", got)
				}
				return
			}
			// Detect again with just the cached Bare candidate. It must
			// count as found only once the directory has been repaired.
			host := probe.Finding.(wiretypes.MachineFindingAnswered)
			host.Runtimes = host.Runtimes[:1]
			host.Rejected = []wiretypes.RejectedRuntime{{Kind: "podman", Label: "Podman", Detail: "not installed"}}
			probe.Finding = host
			detection := SetupDetection{Scope: DetectScopeRuntimes, Config: core.DefaultConfig(), Machines: []wiretypes.MachineRuntimeProbe{probe}}
			merge, err := MergeDetection(&draft, saved, detection, nil)
			if err != nil || merge.FoundAny || len(merge.Added) != 0 || len(merge.Rejected) != 2 ||
				merge.Rejected[0].Kind != "podman" || merge.Rejected[1].Kind != "bare" || !strings.Contains(merge.Rejected[1].Detail, "workspace_prefix") {
				t.Fatalf("invalid directory: merge=%+v err=%v", merge, err)
			}
			blocked := wiretypes.MachineFindingAnswered{Rejected: merge.Rejected[1:]}
			answer := DescribeMachineAnswer("builder", blocked, nil, false)
			if !strings.Contains(answer.Headline, "No usable runtime is configured") || !strings.Contains(strings.Join(answer.Details, " "), saved.Machines["builder"].(core.MachineSsh).WorkspacePrefixError("builder").Error()) {
				t.Fatalf("missing workspace diagnostic: %+v", answer)
			}
			if answer := DescribeMachineAnswer("builder", blocked, MachineRuntimeIDs(draft, "builder"), false); len(answer.Details) != 0 {
				t.Fatalf("unexpected workspace diagnostic alongside Docker: %+v", answer)
			}
			repaired := edit("~/repaired")
			merge, err = MergeDetection(&draft, repaired, detection, nil)
			if err != nil || !merge.FoundAny || !slices.Equal(merge.Added, []string{"builder"}) || len(merge.Rejected) != 1 || merge.Rejected[0].Kind != "podman" {
				t.Fatalf("repaired directory: merge=%+v err=%v", merge, err)
			}
			if bare, ok := host.Runtimes[0].Second.(core.TargetTemplateSshBare); !ok || bare.WorkspacePrefix != tc.before {
				t.Errorf("cached Bare candidate changed to %+v", host.Runtimes[0])
			}
		})
	}
}

func TestWindowsMachineDraftDiscovery(t *testing.T) {
	for _, mode := range []string{"direct", "merge", "direct-existing", "merge-existing", "stale", "refused", "container"} {
		t.Run(mode, func(t *testing.T) {
			cfg := core.DefaultConfig()
			m := core.MachineSsh{SSH: core.SshConnection{Host: "win.test"}, WorkspacePrefix: core.DefaultWorkspacePrefix}
			win := m.SSH
			win.Os = core.SshHostOsWindows
			probe := wiretypes.MachineRuntimeProbe{MachineID: "win", Machine: m, Finding: wiretypes.MachineFindingAnswered{Runtimes: []wiretypes.DaemonPair[string, core.TargetTemplate]{{First: "win", Second: core.TargetTemplateSshBare{SSH: win, WorkspacePrefix: m.WorkspacePrefix, Permissions: core.PermissionModeGuardian}}}}}
			before := probe
			host := probe.Finding.(wiretypes.MachineFindingAnswered)
			host.Runtimes = slices.Clone(host.Runtimes)
			before.Finding = host
			var projected wiretypes.MachineRuntimeProbe
			if mode == "stale" {
				m.SSH.Host = "other.test"
			}
			if mode == "refused" {
				m.WorkspacePrefix = "/srv/work"
			}
			cfg.Machines["win"] = m
			if mode == "container" {
				cfg.Targets["win-podman"] = core.TargetTemplateSshPodman{SSH: m.SSH, ContainerTemplate: core.ContainerTemplate{Image: "example.test/image"}}
			}
			existing := strings.HasSuffix(mode, "-existing")
			if existing {
				cfg.Targets["win"] = core.TargetTemplateSshBare{SSH: m.SSH, WorkspacePrefix: m.WorkspacePrefix, Permissions: core.PermissionModeGuardian}
			}
			_, draft := DraftOpen(&cfg)
			var added []string
			var err error
			var notice string
			if strings.HasPrefix(mode, "merge") {
				merge, e := MergeDetection(&draft, cfg, SetupDetection{Scope: DetectScopeRuntimes, Config: core.DefaultConfig(), Machines: []wiretypes.MachineRuntimeProbe{probe}}, func(p wiretypes.MachineRuntimeProbe, _ []string) { projected = p })
				added, err = merge.Added, e
				notice = DetectionNotice(DetectScopeRuntimes, merge, nil, "")
			} else {
				projected, added, err = AddProbedRuntimes(&draft, &cfg, probe)
				notice = DescribeMachineAnswer("win", projected.Finding, MachineRuntimeIDs(draft, "win"), len(added) > 0).Text()
			}
			if err != nil {
				t.Fatal(err)
			}
			saved, err := ConfigFromDraft(draft)
			if err != nil {
				t.Fatal(err)
			}
			want := existing || mode == "direct" || mode == "merge"
			if strings.Contains(notice, "Detected Windows on win and recorded it in the draft. Save to apply the change.") != want || strings.Contains(notice, "already listed") {
				t.Fatal(notice)
			}
			wantAdded := 0
			if want && !existing {
				wantAdded = 1
			}
			if len(added) != wantAdded || saved.Machines["win"].(core.MachineSsh).SSH.Os.IsWindows() != want || (saved.Targets["win"] != nil) != want {
				t.Fatal(added, saved.Machines, saved.Targets)
			}
			if !reflect.DeepEqual(before, probe) {
				t.Fatalf("host probe changed: %+v", probe)
			}
			finding := projected.Finding.(wiretypes.MachineFindingAnswered)
			if finding.WindowsRecorded != want || (want && !projected.Machine.(core.MachineSsh).SSH.Os.IsWindows()) {
				t.Fatalf("projection: %+v", projected)
			}
			if mode == "refused" || mode == "container" {
				if len(finding.Runtimes) != 0 || len(finding.Rejected) != 1 || !finding.Rejected[0].Blocks {
					t.Fatalf("refusal: %+v", finding)
				}
			}
			// The machine's page says which runtime stops it from being
			// recorded as Windows, even though that runtime is configured.
			if mode == "container" {
				answer := DescribeMachineAnswer("win", projected.Finding, MachineRuntimeIDs(draft, "win"), len(added) > 0)
				if text := answer.Text(); !answer.Warning || !strings.Contains(text, "win-podman") || !strings.Contains(text, "Settings › Runtimes") {
					t.Fatalf("%+v", answer)
				}
				delete(saved.Targets, "win-podman")
				_, draft = DraftOpen(&saved)
				retry, ids, err := AddProbedRuntimes(&draft, &saved, probe)
				if err != nil || !slices.Equal(ids, []string{"win"}) || !retry.Finding.(wiretypes.MachineFindingAnswered).WindowsRecorded || settingsPath(draft, "machines", "win", "os") != "windows" {
					t.Fatalf("after removing blocker: %+v, %v, %v", retry, ids, err)
				}
			}
		})
	}
}

func TestAgentProfilesSplitsDisabledIntoSeparateGroupBelowPrimary(t *testing.T) {
	rowLabels := func(group SettingsGroup) []string {
		labels := make([]string, len(group.Rows))
		for i, row := range group.Rows {
			labels[i] = row.Label
		}
		return labels
	}

	// All enabled: one unnamed primary group, no Disabled section.
	allEnabled := settingsJSON(t, `{"profiles": {
		"claude": {"kind": "claude", "home": "/p/claude", "enabled": true},
		"codex": {"kind": "codex", "home": "/p/codex", "enabled": true}
	}}`)
	page, err := RenderPage(allEnabled, []string{"profiles"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Groups) != 1 || page.Groups[0].Heading != nil || !slices.Equal(rowLabels(page.Groups[0]), []string{"claude", "codex"}) {
		t.Fatalf("all-enabled groups = %+v", page.Groups)
	}

	// Mixed enabled and disabled: enabled first in primary group, disabled below under Disabled.
	mixed := settingsJSON(t, `{"profiles": {
		"claude": {"kind": "claude", "home": "/p/claude", "enabled": true},
		"codex-a": {"kind": "codex", "home": "/p/codex-a", "enabled": false},
		"codex-b": {"kind": "codex", "home": "/p/codex-b", "enabled": true},
		"glm": {"kind": "codex", "home": "/p/glm", "enabled": false},
		"kimi": {"kind": "kimi", "home": "/p/kimi"}
	}}`)
	profiles := settingsGet(mixed, "profiles")
	if keys := VisibleKeys([]string{"profiles"}, profiles); !slices.Equal(keys, []string{"claude", "codex-b", "kimi", "codex-a", "glm"}) {
		t.Fatalf("VisibleKeys = %v", keys)
	}
	plan := PagePlan([]string{"profiles"}, profiles, VisiblePaths([]string{"profiles"}, profiles))
	wantPlan := []PageRow{
		PageRowSetting{Value: 0},
		PageRowSetting{Value: 1},
		PageRowSetting{Value: 2},
		PageRowGap{},
		PageRowHeading{Value: "Disabled"},
		PageRowSetting{Value: 3},
		PageRowSetting{Value: 4},
	}
	if !reflect.DeepEqual(plan, wantPlan) {
		t.Fatalf("PagePlan = %#v, want %#v", plan, wantPlan)
	}
	page, err = RenderPage(mixed, []string{"profiles"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Groups) != 2 ||
		page.Groups[0].Heading != nil || !slices.Equal(rowLabels(page.Groups[0]), []string{"claude", "codex-b", "kimi"}) ||
		page.Groups[1].Heading == nil || *page.Groups[1].Heading != "Disabled" || !slices.Equal(rowLabels(page.Groups[1]), []string{"codex-a", "glm"}) {
		t.Fatalf("mixed groups = %+v", page.Groups)
	}

	// Toggling enabled moves the profile between the two groups on re-render.
	if _, err := Toggle(&mixed, []string{"profiles", "codex-b", "enabled"}); err != nil {
		t.Fatal(err)
	}
	if _, err := Toggle(&mixed, []string{"profiles", "codex-a", "enabled"}); err != nil {
		t.Fatal(err)
	}
	page, err = RenderPage(mixed, []string{"profiles"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Groups) != 2 ||
		!slices.Equal(rowLabels(page.Groups[0]), []string{"claude", "codex-a", "kimi"}) ||
		!slices.Equal(rowLabels(page.Groups[1]), []string{"codex-b", "glm"}) {
		t.Fatalf("after toggles groups = %+v", page.Groups)
	}

	// All disabled: single Disabled group with no leading gap.
	allDisabled := settingsJSON(t, `{"profiles": {
		"codex-a": {"kind": "codex", "home": "/p/codex-a", "enabled": false},
		"glm": {"kind": "codex", "home": "/p/glm", "enabled": false}
	}}`)
	allDisabledProfiles := settingsGet(allDisabled, "profiles")
	allDisabledPlan := PagePlan([]string{"profiles"}, allDisabledProfiles, VisiblePaths([]string{"profiles"}, allDisabledProfiles))
	wantAllDisabledPlan := []PageRow{
		PageRowHeading{Value: "Disabled"},
		PageRowSetting{Value: 0},
		PageRowSetting{Value: 1},
	}
	if !reflect.DeepEqual(allDisabledPlan, wantAllDisabledPlan) {
		t.Fatalf("all-disabled PagePlan = %#v, want %#v", allDisabledPlan, wantAllDisabledPlan)
	}
	page, err = RenderPage(allDisabled, []string{"profiles"})
	if err != nil {
		t.Fatal(err)
	}
	if len(page.Groups) != 1 || page.Groups[0].Heading == nil || *page.Groups[0].Heading != "Disabled" ||
		!slices.Equal(rowLabels(page.Groups[0]), []string{"codex-a", "glm"}) {
		t.Fatalf("all-disabled groups = %+v", page.Groups)
	}
}
