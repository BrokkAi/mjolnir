// Port of the tests in mj-review/src/lib.rs.

package review

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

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
	bounded := BoundTailOf(text, 120, "…[synthesis truncated]…").Words().English()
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
// label or a line that says a finding or a reason was cut, and stays within
// the size and on a character boundary; a French reader reads no English in
// it.
func TestDeclinedNoticeIsCutAsTheTextWasAtEverySize(t *testing.T) {
	overrides := []Declined{
		{Finding: Bounded{Head: "[P2] é\nüß"}, Reason: Bounded{Head: "支持 it"}},
		{Finding: Bounded{Head: "second 🔥", Cut: "…[finding truncated]…"}, Reason: Bounded{Head: "why\nnot ", Cut: "…[override reason truncated]…"}},
		{Finding: Bounded{Head: "third"}, Reason: Bounded{Head: "done"}},
	}
	var entries []string
	for _, entry := range overrides {
		stored := entry.Override()
		entries = append(entries, fmt.Sprintf("- Finding: %s\n  Reason: %s",
			strings.ReplaceAll(stored.Finding, "\n", "\n    "), strings.ReplaceAll(stored.Reason, "\n", "\n    ")))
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
		was := strings.ToValidUTF8(whole[:limit-len(marker)], "")
		if !cut || !strings.HasPrefix(was, head) {
			t.Fatalf("limit %d: %q is not the head of %q and the marker", limit, got, was)
		}
		dropped := was[len(head):]
		if dropped != "" && !slices.ContainsFunc([]string{"\n  Reason: ", "\n- Finding: ", "- Finding: ", "\n    …[finding truncated]…", "\n    …[override reason truncated]…"},
			func(label string) bool { return strings.HasPrefix(label, dropped) }) {
			t.Fatalf("limit %d: dropped %q, which is not part of a label", limit, dropped)
		}
		french := words.In(l10n.For("fr"))
		if !strings.HasSuffix(french, "…[dérogations tronquées]…") || strings.Contains(french, "Finding") || strings.Contains(french, "Reason") || strings.Contains(french, "truncated") {
			t.Fatalf("limit %d: the French list is %q", limit, french)
		}
	}
}

// A long list read back from its stored form says what it said, in English and
// in French, cut or not.
func TestDeclinedNoticeReadsBackFromItsStoredForm(t *testing.T) {
	var overrides []Declined
	var entries []string
	for i := range 100 {
		finding, reason := fmt.Sprintf("[P3] finding %d é", i), fmt.Sprintf("reason %d\nüß", i)
		overrides = append(overrides, Declined{Finding: Bounded{Head: finding}, Reason: Bounded{Head: reason}})
		entries = append(entries, fmt.Sprintf("- Finding: %s\n  Reason: %s", finding, strings.ReplaceAll(reason, "\n", "\n    ")))
	}
	whole := strings.Join(entries, "\n")
	// The second limit cuts inside the reason "reason 40".
	for _, limit := range []int{len(whole), strings.Index(whole, "reason 40") + len("reason 4\n…[overrides truncated]…")} {
		words := DeclinedNotice(overrides, limit)
		want := whole
		if limit < len(whole) {
			want = whole[:strings.Index(whole, "reason 40")] + "reason 4\n…[overrides truncated]…"
		}
		if english := words.English(); english != want {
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

// repositoriesAsText is the list of repositories, each value bounded, as an
// override's notice has always written it when the whole list fits.
func repositoriesAsText(repositories []OverriddenRepository) string {
	var text strings.Builder
	for _, repository := range repositories {
		fmt.Fprintf(&text, "%s: %s..%s (tree %s)\n",
			repository.Root, repository.BaseCommit,
			repository.HeadCommit, repository.Tree)
	}
	return text.String()
}

// At every size the list of repositories can be cut to, it is the text the
// notice wrote when it fits, and otherwise the most whole lines that fit and
// the line that says the list was cut, within the size; a French reader reads
// no English in it.
func TestOverriddenRepositoriesAreCutBetweenLinesAtEverySize(t *testing.T) {
	repositories := []OverriddenRepository{
		{Root: "/workspace/app é", BaseCommit: "aaaa", HeadCommit: "bbbb", Tree: "tree1"},
		{Root: strings.Repeat("ü", 520), BaseCommit: strings.Repeat("a", 130), HeadCommit: "支持", Tree: strings.Repeat("t", 129)},
		{Root: "/r3", BaseCommit: "c", HeadCommit: "🔥", Tree: "d"},
	}
	expected := slices.Clone(repositories)
	expected[1].Root = strings.Repeat("ü", (1024-len("\n…[repository path truncated]…"))/2) + "\n…[repository path truncated]…"
	expected[1].BaseCommit = strings.Repeat("a", 128-len("\n…[base commit truncated]…")) + "\n…[base commit truncated]…"
	expected[1].Tree = strings.Repeat("t", 128-len("\n…[tree truncated]…")) + "\n…[tree truncated]…"
	whole := repositoriesAsText(expected)
	const cut = "…[repositories truncated]…"
	french := l10n.For("fr")
	for limit := 0; limit <= len(whole); limit++ {
		words := OverriddenRepositories(repositories, limit)
		english := words.English()
		worded := words.In(french)
		for _, english := range []string{"(tree ", "(tre", " truncated]…"} {
			if strings.Contains(worded, english) {
				t.Fatalf("limit %d: the French list keeps %q: %q", limit, english, worded)
			}
		}
		if limit == len(whole) {
			if english != whole {
				t.Fatalf("the whole list fits in %d bytes, got %q", limit, english)
			}
			break
		}
		kept := 0
		for len(repositoriesAsText(expected[:kept+1]))+len(cut) <= limit {
			kept++
		}
		if want := repositoriesAsText(expected[:kept]) + cut; english != want {
			t.Fatalf("limit %d: the English list is %q, want %q", limit, english, want)
		}
		if limit >= len(cut) && len(english) > limit {
			t.Fatalf("limit %d: %d bytes", limit, len(english))
		}
		if !strings.HasSuffix(worded, "…[dépôts tronqués]…") {
			t.Fatalf("limit %d: the French list does not say it was cut: %q", limit, worded)
		}
	}
}

// A list of thousands of repositories, more than encoding/json reads when
// nested once per line, reads back from its stored form as it was, in English
// and in French, cut or not.
func TestOverriddenRepositoriesReadBackFromTheirStoredForm(t *testing.T) {
	var repositories []OverriddenRepository
	for i := range 3000 {
		repositories = append(repositories, OverriddenRepository{
			Root: fmt.Sprintf("/workspace/repo-%d-é", i), BaseCommit: fmt.Sprintf("%040d", i),
			HeadCommit: fmt.Sprintf("%040x", i), Tree: fmt.Sprintf("%040o", i),
		})
	}
	whole := repositoriesAsText(repositories)
	french := l10n.For("fr")
	for _, limit := range []int{len(whole), 8 * 1024} {
		words := OverriddenRepositories(repositories, limit)
		if english := words.English(); len(english) > limit || !strings.HasPrefix(whole, strings.TrimSuffix(english, "…[repositories truncated]…")) {
			t.Fatalf("limit %d: the English list is %q", limit, english)
		}
		stored, err := json.Marshal(words)
		if err != nil {
			t.Fatal(err)
		}
		if depth := storedDepth(t, stored); depth > 64 {
			t.Fatalf("limit %d: the stored list nests %d deep", limit, depth)
		}
		var read l10n.Message
		if err := json.Unmarshal(stored, &read); err != nil {
			t.Fatal(err)
		}
		if read.English() != words.English() || read.In(french) != words.In(french) {
			t.Fatalf("limit %d: read back as %q", limit, read.In(french))
		}
	}
}

// storedDepth is how deep the JSON in data nests.
func storedDepth(t *testing.T, data []byte) int {
	t.Helper()
	decoder := json.NewDecoder(bytes.NewReader(data))
	depth, deepest := 0, 0
	for {
		token, err := decoder.Token()
		if errors.Is(err, io.EOF) {
			return deepest
		}
		if err != nil {
			t.Fatal(err)
		}
		switch token {
		case json.Delim('{'), json.Delim('['):
			depth++
			deepest = max(deepest, depth)
		case json.Delim('}'), json.Delim(']'):
			depth--
		}
	}
}
