package reviewhost

import (
	"encoding/json"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// A failure's notice words its reason for each reader. The cancelled review's
// notice cuts the error it quotes, by characters and before the sentences
// around it are worded, so no translation is cut and the notice still says the
// same after it is stored.
func TestAFailureNoticeWordsItsReasonAndCutsOnlyTheErrorItQuotes(t *testing.T) {
	long := strings.Repeat("é", 200) + "\r\nstack trace"
	verdict := core.ReviewFailureOf(l10n.Msg("%s: %s", l10n.Msg("Reviewer %d", 2), l10n.Msg("the reviewer failed to start: %s", long)))
	cut := strings.Repeat("é", 160) + "…"
	for _, test := range []struct {
		resolution      core.Resolution
		english, french string
	}{
		{core.ResolutionCompleted, "Review failed: Reviewer 2: the reviewer failed to start: " + long,
			"Échec de la relecture : Relecteur 2 : le relecteur n'a pas pu démarrer : " + long},
		{core.ResolutionCancelled, "Review failed: Reviewer 2: the reviewer failed to start: " + cut + ". The change stays unreviewed",
			"Échec de la relecture : Relecteur 2 : le relecteur n'a pas pu démarrer : " + cut + ". La modification reste non relue"},
	} {
		notice, ok := ResolutionNotice(core.TurnReviewPhaseResolved{Resolution: test.resolution}, verdict)
		stored, err := json.Marshal(notice)
		if err != nil || !ok {
			t.Fatal(ok, err)
		}
		var read l10n.Message
		if err := json.Unmarshal(stored, &read); err != nil {
			t.Fatal(err)
		}
		if got := read.English(); got != test.english {
			t.Errorf("%s in English: %q", test.resolution, got)
		}
		if got := read.In(l10n.For("fr")); got != test.french {
			t.Errorf("%s in French: %q", test.resolution, got)
		}
	}
	// A reason stored without its words reads as it was stored.
	notice, _ := ResolutionNotice(core.TurnReviewPhaseResolved{Resolution: core.ResolutionCancelled}, core.ReviewVerdictFailed{Reason: "gone\ntrace"})
	if got := notice.In(l10n.For("es")); got != "Revisión fallida: gone. El cambio queda sin revisar" {
		t.Errorf("without words, in Spanish: %q", got)
	}
}
