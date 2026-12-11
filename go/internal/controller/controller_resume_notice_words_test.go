package controller

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// A conversation line recorded through RecordNoticeOf keeps the English
// sentence it always had in Text and carries its words beside it, so a French
// reader is shown French while an older worker and the log read the English.
// The raw checkout notice is the richest case: each end of the move is on a
// branch or detached, and each combination is a sentence of its own.
func TestAResumeNoticeKeepsItsEnglishTextAndWordsItselfInFrench(t *testing.T) {
	directory := "/home/dev/project"
	from, to := strings.Repeat("a", 40), strings.Repeat("b", 40)
	cases := []struct {
		name            string
		recorded, live  *string
		english, french string
	}{
		{
			name: "branch to branch", recorded: ctlStr("main"), live: ctlStr("work"),
			english: "The working tree at /home/dev/project moved from aaaaaaaaaaaa (main) to bbbbbbbbbbbb (work) while this session was stopped.",
			french:  "L'arbre de travail dans /home/dev/project est passé de aaaaaaaaaaaa (main) à bbbbbbbbbbbb (work) pendant que cette session était arrêtée.",
		},
		{
			name: "branch to detached", recorded: ctlStr("main"),
			english: "The working tree at /home/dev/project moved from aaaaaaaaaaaa (main) to bbbbbbbbbbbb (detached) while this session was stopped.",
			french:  "L'arbre de travail dans /home/dev/project est passé de aaaaaaaaaaaa (main) à bbbbbbbbbbbb (HEAD détachée) pendant que cette session était arrêtée.",
		},
		{
			name: "detached to branch", live: ctlStr("work"),
			english: "The working tree at /home/dev/project moved from aaaaaaaaaaaa (detached) to bbbbbbbbbbbb (work) while this session was stopped.",
			french:  "L'arbre de travail dans /home/dev/project est passé de aaaaaaaaaaaa (HEAD détachée) à bbbbbbbbbbbb (work) pendant que cette session était arrêtée.",
		},
		{
			name:    "detached to detached",
			english: "The working tree at /home/dev/project moved from aaaaaaaaaaaa (detached) to bbbbbbbbbbbb (detached) while this session was stopped.",
			french:  "L'arbre de travail dans /home/dev/project est passé de aaaaaaaaaaaa (HEAD détachée) à bbbbbbbbbbbb (HEAD détachée) pendant que cette session était arrêtée.",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			live := checkoutPosition{headCommit: to, branch: c.live}
			notice, ok := rawCheckoutDivergenceNotice(directory, recordedRepository(from, c.recorded), &live)
			if !ok {
				t.Fatal("a moved checkout is reported")
			}
			command := core.RecordNoticeOf(notice)
			if command.Text != c.english {
				t.Fatalf("recorded text = %q, want %q", command.Text, c.english)
			}
			if command.Words == nil {
				t.Fatal("the recorded notice carries no words")
			}
			if got := command.Words.In(l10n.For("fr")); got != c.french {
				t.Fatalf("in French = %q, want %q", got, c.french)
			}
		})
	}
}
