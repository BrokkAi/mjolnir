package tui

import (
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/chat"
)

func TestSetupKeepS3ChoiceSummary(t *testing.T) {
	path := []string{"targets", "remote"}
	for _, tc := range []struct {
		value any
		label string
	}{{nil, "Automatic (on for Spot)"}, {true, "On"}, {false, "Off"}} {
		if got, want := valueSummary(path, "keep_s3", tc.value, nil, nil), chat.ComboBoxDisplayValue(tc.label); got != want {
			t.Errorf("value %v: got %q want %q", tc.value, got, want)
		}
	}
	if got, want := valueSummary(path, "enabled", true, nil, nil), chat.CheckboxMarker(true); got != want {
		t.Errorf("checkbox: got %q want %q", got, want)
	}
}
