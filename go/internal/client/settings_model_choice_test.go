package client

import (
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
)

func TestModelSelectionPreservesEffortOnReselection(t *testing.T) {
	draft, err := jsonvalue.Parse([]byte(`{"subagents":{"subtle":[{"harness":"claude","model":"opus","effort":"high"}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	row := []string{"subagents", "subtle", "0"}
	selected := jsonvalue.Object{{Key: "model", Value: "opus"}, {Key: "harness", Value: "claude"}}
	changed, err := WriteModelSelection(&draft, row, selected)
	if err != nil || changed {
		t.Fatalf("reselection changed=%v err=%v", changed, err)
	}
	if got, _ := settingsPointer(draft, "/subagents/subtle/0/effort"); got != "high" {
		t.Fatalf("effort: %v", got)
	}
	selected = jsonvalue.Object{{Key: "harness", Value: "antigravity"}, {Key: "model", Value: "opus"}}
	changed, err = WriteModelSelection(&draft, row, selected)
	if err != nil || !changed {
		t.Fatalf("change=%v err=%v", changed, err)
	}
	if got, _ := settingsPointer(draft, "/subagents/subtle/0/effort"); got != nil {
		t.Fatal("effort survived model change")
	}
	if !wiretypes.SettingsEqual(ReadModelSelection(draft, row), selected) {
		t.Fatal("selection not projected")
	}
	if _, ok := TryRowKindOf(draft, row, append(row, "model")); !ok {
		t.Fatal("offline row disappeared")
	} else if _, ok := RowKindOf(draft, row, append(row, "model")).(RowKindChoices); !ok {
		t.Fatal("offline selection is not a choice")
	}
}
func TestBriefWriterMergeIsAtomic(t *testing.T) {
	original, _ := jsonvalue.Parse([]byte(`{"review":{"brief_writer":{"harness":"claude","model":"old"}}}`))
	updated, _ := jsonvalue.Parse([]byte(`{"review":{"brief_writer":{"harness":"antigravity","model":"old"}}}`))
	current, _ := jsonvalue.Parse([]byte(`{"review":{"brief_writer":{"harness":"claude","model":"new"}}}`))
	if _, err := MergeEdit(&original, &updated, &current, nil); err == nil {
		t.Fatal("merged concurrent changes to brief writer")
	}
}

func TestStageModelChoiceUsesHarnessAndClearsEffort(t *testing.T) {
	draft, err := jsonvalue.Parse([]byte(`{"review":{"brief_writer":{"model":"old","effort":"high"}},"_reviewer_options":{"brief_writer":{"models":[{"harness":"claude","value":"new"},{"harness":"antigravity","value":"new"}]}}}`))
	if err != nil {
		t.Fatal(err)
	}
	row := []string{"review", "brief_writer"}
	if _, err := ParseStagedModelSelection(draft, row, "new"); err == nil {
		t.Fatal("ambiguous model accepted")
	}
	choice := jsonvalue.Object{{Key: "model", Value: "new"}, {Key: "harness", Value: "claude"}}
	if err := Stage(&draft, []string{"review", "brief_writer", "model"}, choice); err != nil {
		t.Fatal(err)
	}
	value := ReadModelSelection(draft, row)
	if !wiretypes.SettingsEqual(value, jsonvalue.Object{{Key: "harness", Value: "claude"}, {Key: "model", Value: "new"}}) {
		t.Fatalf("selection = %v", value)
	}
	if effort := settingsPath(draft, "review", "brief_writer", "effort"); effort != nil {
		t.Fatalf("effort = %v", effort)
	}
}

func TestStageAllInvalidatesOldEffortsAfterModelChange(t *testing.T) {
	config := core.DefaultConfig()
	config.Subagents.Straightforward = []core.SubagentChoice{{Model: "old"}}
	config.Subagents.Subtle = []core.SubagentChoice{{Model: "old"}}
	_, draft := DraftOpen(&config)
	options, _ := jsonvalue.Parse([]byte(`{"subtle":{"0":{"models":[{"harness":"dsh","value":"deepseek-flash"}],"efforts":[{"value":"low"}]}}}`))
	settingsSet(&draft, options, "_subagent_options")
	edits := []wiretypes.SettingEdit{
		{Path: []string{"subagents", "subtle", "0", "model"}, Value: []byte(`{"model":"deepseek-flash","harness":"dsh"}`)},
		{Path: []string{"subagents", "subtle", "0", "effort"}, Value: []byte(`"max"`)},
	}
	if _, err := StageAll(&draft, edits); err != nil {
		t.Fatal(err)
	}
	effort, _ := settingsPointer(draft, "/subagents/subtle/0/effort")
	if effort != "max" {
		t.Fatalf("effort = %v", effort)
	}
}

func TestParseStagedModelBeforeAndAfterDiscovery(t *testing.T) {
	draft, err := jsonvalue.Parse([]byte(`{"subagents":{"subtle":[{"model":"","effort":null}]}}`))
	if err != nil {
		t.Fatal(err)
	}
	row := []string{"subagents", "subtle", "0"}
	value, err := ParseStagedModelSelection(draft, row, "model-a")
	if err != nil || value != "model-a" {
		t.Fatalf("before discovery: %v, %v", value, err)
	}
	opts, _ := jsonvalue.Parse([]byte(`{"subtle":{"0":{"models":[{"harness":"dsh","value":"model-a"}]}}}`))
	settingsSet(&draft, opts, "_subagent_options")
	value, err = ParseStagedModelSelection(draft, row, "model-a")
	if err != nil || !wiretypes.SettingsEqual(value, jsonvalue.Object{{Key: "harness", Value: "dsh"}, {Key: "model", Value: "model-a"}}) {
		t.Fatalf("discovered: %v, %v", value, err)
	}
	if _, err := ParseStagedModelSelection(draft, row, jsonvalue.Object{{Key: "harness", Value: "bogus"}, {Key: "model", Value: "model-a"}}); err == nil {
		t.Fatal("accepted invalid harness")
	}
}
