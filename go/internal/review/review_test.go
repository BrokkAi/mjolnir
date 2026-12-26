// Port of the tests in mj-review/src/lib.rs.

package review

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

func TestBoundingASectionKeepsBothEndsAndMarksTheGap(t *testing.T) {
	text := strings.Repeat("a", 400) + strings.Repeat("z", 400)
	bounded := BoundReviewSection(text, 200, "workspace diff")
	if len(bounded) > 200 {
		t.Fatalf("bounded to %d bytes", len(bounded))
	}
	if !strings.HasPrefix(bounded, "aaa") {
		t.Fatalf("%q", bounded)
	}
	if !strings.HasSuffix(bounded, "zzz") {
		t.Fatalf("%q", bounded)
	}
	if !strings.Contains(bounded, "…[workspace diff omitted]…") {
		t.Fatalf("%q", bounded)
	}
}

func TestBoundingProseKeepsTheHeadWhereConclusionsAre(t *testing.T) {
	text := strings.Repeat("head", 100) + strings.Repeat("tail", 100)
	bounded := BoundTail(text, 120, "synthesis")
	if !strings.HasPrefix(bounded, "headhead") {
		t.Fatalf("%q", bounded)
	}
	if !strings.HasSuffix(bounded, "…[synthesis truncated]…") {
		t.Fatalf("%q", bounded)
	}
	if strings.Contains(bounded, "tail") {
		t.Fatalf("%q", bounded)
	}
}

// At every size the list of overrides can be cut to, its English is what the
// notice said when it was cut as one text, up to where that cut fell inside a
// label, and stays within the size and on a character boundary; a French
// reader is told it was cut in French.
func TestDeclinedNoticeIsCutAsTheTextWasAtEverySize(t *testing.T) {
	overrides := []core.ReviewOverride{
		{Finding: "[P2] é\nüß", Reason: "支持 it"},
		{Finding: "second 🔥", Reason: "why\nnot"},
	}
	var entries []string
	for _, entry := range overrides {
		entries = append(entries, fmt.Sprintf("- Finding: %s\n  Reason: %s",
			strings.ReplaceAll(entry.Finding, "\n", "\n    "), strings.ReplaceAll(entry.Reason, "\n", "\n    ")))
	}
	whole := strings.Join(entries, "\n")
	const marker = "\n…[overrides truncated]…"
	for limit := len(marker); limit <= len(whole); limit++ {
		words := DeclinedNotice(overrides, limit)
		got := words.English()
		if limit == len(whole) {
			if got != whole {
				t.Fatalf("the whole list fits in %d bytes, got %q", limit, got)
			}
			break
		}
		if len(got) > limit || !utf8.ValidString(got) {
			t.Fatalf("limit %d: %d bytes, valid UTF-8 %v: %q", limit, len(got), utf8.ValidString(got), got)
		}
		head, cut := strings.CutSuffix(got, marker)
		if !cut {
			head, cut = "", got == strings.TrimPrefix(marker, "\n")
		}
		was := strings.TrimSuffix(BoundTail(whole, limit, "overrides"), marker)
		if !cut || !strings.HasPrefix(was, head) {
			t.Fatalf("limit %d: %q is not the head of %q and the marker", limit, got, was)
		}
		dropped := was[len(head):]
		if dropped != "" && !strings.HasPrefix("\n  Reason: ", dropped) && !strings.HasPrefix("\n- Finding: ", dropped) && !strings.HasPrefix("- Finding: ", dropped) {
			t.Fatalf("limit %d: dropped %q, which is not part of a label", limit, dropped)
		}
		french := words.In(l10n.For("fr"))
		if !strings.HasSuffix(french, "…[dérogations tronquées]…") || strings.Contains(french, "Finding") || strings.Contains(french, "Reason") {
			t.Fatalf("limit %d: the French list is %q", limit, french)
		}
	}
}

// A long list read back from its stored form says what it said, in English and
// in French, cut or not.
func TestDeclinedNoticeReadsBackFromItsStoredForm(t *testing.T) {
	var overrides []core.ReviewOverride
	var entries []string
	for i := range 100 {
		finding, reason := fmt.Sprintf("[P3] finding %d é", i), fmt.Sprintf("reason %d\nüß", i)
		overrides = append(overrides, core.ReviewOverride{Finding: finding, Reason: reason})
		entries = append(entries, fmt.Sprintf("- Finding: %s\n  Reason: %s", finding, strings.ReplaceAll(reason, "\n", "\n    ")))
	}
	whole := strings.Join(entries, "\n")
	// The second limit cuts inside the reason "reason 40".
	for _, limit := range []int{len(whole), strings.Index(whole, "reason 40") + len("reason 4\n…[overrides truncated]…")} {
		words := DeclinedNotice(overrides, limit)
		if english := words.English(); english != BoundTail(whole, limit, "overrides") {
			t.Fatalf("limit %d: the English list is %q", limit, english)
		}
		stored, err := json.Marshal(words)
		if err != nil {
			t.Fatal(err)
		}
		var read l10n.Message
		if err := json.Unmarshal(stored, &read); err != nil {
			t.Fatal(err)
		}
		french := l10n.For("fr")
		if read.English() != words.English() || read.In(french) != words.In(french) {
			t.Fatalf("limit %d: read back as %q", limit, read.In(french))
		}
	}
}
