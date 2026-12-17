package store

import (
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestActivityReviewCheckinKindSurvivesAnswer(t *testing.T) {
	path := filepath.Join(t.TempDir(), "store.sqlite3")
	c := schemaTestWriter(t, path)
	defer c.Close()
	lead := session("lead", "project")
	lead.State = core.SessionStateRunning
	schemaTestMust(t, SaveSessionTo(path, &lead))
	card, err := makeReviewCheckinCard(c, "lead", "review", "/repo", 3, "finding")
	schemaTestMust(t, err)
	_, err = respondReviewCheckinDecisionWith(c, RespondDecisionInput{SessionID: "lead", DecisionID: card.DecisionID, Kind: core.DecisionResponseKindOption, OptionID: "continue"}, nil)
	schemaTestMust(t, err)
	through, err := decisionChangeSeq(c)
	schemaTestMust(t, err)
	entries, err := decisionActivity(c, 0, through)
	schemaTestMust(t, err)
	if len(entries) != 2 || !entries[0].ReviewCheckin || !entries[1].ReviewCheckin || entries[1].Response.Choice != "Continue" {
		t.Fatalf("review entries: %+v", entries)
	}
}
