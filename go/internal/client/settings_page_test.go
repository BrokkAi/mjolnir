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
	original, err := settingsToValue(current)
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

func TestGpuAndShmSettingsMatchContainerKind(t *testing.T) {
	for _, kind := range []string{"podman", "docker"} {
		defaults := targetDefaults(kind)
		for _, key := range []string{"gpus", "shm_size"} {
			value, found := settingsObjectGet(defaults, key)
			if !found || value != nil {
				t.Fatalf("%s %s = %v, found %t", kind, key, value, found)
			}
		}
	}
	for _, kind := range []string{"bare", "apple-container", "nitro"} {
		defaults := targetDefaults(kind)
		for _, key := range []string{"gpus", "shm_size"} {
			if _, found := settingsObjectGet(defaults, key); found {
				t.Fatalf("%s has %s", kind, key)
			}
		}
	}
}

// Reviewer entries are SubagentChoice tables, which reject unknown keys, so
// expanding a draft must leave them exactly as stored.
func TestExpandingADraftLeavesReviewerEntriesUnchanged(t *testing.T) {
	reviewer := settingsJSON(t, `{"model": "gpt-6-terra", "effort": "xhigh"}`)
	draft := settingsJSON(t, `{"review": {"reviewers": [{"model": "gpt-6-terra", "effort": "xhigh"}]}}`)
	path := []string{}
	Expand(&draft, &path)
	if !settingsEqual(settingsPath(draft, "review", "reviewers"), []any{reviewer}) {
		t.Fatalf("reviewers %s", settingsDisplay(settingsPath(draft, "review", "reviewers")))
	}
}

func TestLegacyReviewDefaultsDoNotInsertReviewers(t *testing.T) {
	if got := Defaults([]string{"review"}, jsonvalue.Object{}); !settingsEqual(got, jsonvalue.Object{}) {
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

func TestGuardianGpuEditsAndDiscoverySurviveWireAndSave(t *testing.T) {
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
	if text, ok := render().(SettingsControlText); !ok || !text.Number {
		t.Fatalf("control = %#v", render())
	}
	set := func(text string) SettingsEdit { return SettingsEditSet{Path: path, Text: &text} }
	for _, bad := range []string{"-1", "1.2", "2147483648"} {
		if _, err := Apply(&draft, page, set(bad)); err == nil {
			t.Fatalf("%q applied", bad)
		}
	}
	if _, err := Apply(&draft, page, set("7")); err != nil {
		t.Fatal(err)
	}
	SetGuardianGpus(&draft, []core.GuardianGpuDevice{{Index: 0, Name: "Test"}})
	choice, ok := render().(SettingsControlChoice)
	if !ok {
		t.Fatalf("expected choices, got %#v", render())
	}
	has := func(label string) bool {
		return slices.ContainsFunc(choice.Choices, func(c SettingsChoice) bool { return c.Label == label })
	}
	if !has("GPU 0: Test") || !has("GPU 7 (not currently detected)") {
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
