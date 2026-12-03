// Port of the tests in mj-cli/src/daemon/choice.rs.

package cli

import "testing"

func TestPlacementPreferenceChangesOnlyTheEmptyAnswer(t *testing.T) {
	for _, c := range []struct {
		preferSSH bool
		fallback  placementOption
	}{
		{false, placementOptionLocal},
		{true, placementOptionSsh},
	} {
		for _, answer := range []struct {
			text string
			want placementOption
		}{
			{"", c.fallback},
			{"1", placementOptionLocal},
			{"2", placementOptionSsh},
		} {
			if got, ok := parsePlacementAnswer(answer.text, c.preferSSH); !ok || got != answer.want {
				t.Fatalf("parsePlacementAnswer(%q, %t) = %v, %t; want %v", answer.text, c.preferSSH, got, ok, answer.want)
			}
		}
		if got, ok := parsePlacementAnswer("3", c.preferSSH); ok {
			t.Fatalf("parsePlacementAnswer(\"3\", %t) = %v", c.preferSSH, got)
		}
	}
}
