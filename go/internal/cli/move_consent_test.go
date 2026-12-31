package cli

import (
	"errors"
	"fmt"
	"os"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// The daemon refuses a Move whose preparation carries other consent than it
// was submitted with, and files can change while a person answers. So every
// answer must reach a new preparation, and no question may be asked twice. What
// the command then says about the checkout must match the answers.
// Hard-won: #2570: after a yes to discarding untracked files, Move said they would be copied into the container
func TestGoldenInteractiveMoveAsksOnceForWhatItWouldLose(t *testing.T) {
	linked := core.CheckoutKey{RepositoryID: "api", CheckoutPath: "linked"}
	path := func(name string) core.UntrackedPath {
		return core.UntrackedPath{Checkout: linked, Path: name}
	}
	untracked := core.SuspendPreflight{
		Untracked:          []core.UntrackedPath{path("notes  draft.txt"), path("a\x1b[2Jb\r\n\t\u009b\u202e")},
		NestedRepositories: []core.UntrackedPath{path("vendor/tool")},
		UntrackedStashes:   []core.SuspendUntrackedStash{{Checkout: linked, Commit: "0123456789abcdef", Message: "WIP"}},
		KeepDirs:           []core.KeepDir{{Checkout: core.DefaultCheckoutKey(), Title: "workspace: Loose files in .mj/keep"}},
		KeepDirBytes:       12_099_999,
		KeepSizeGaps:       core.KeepSizeGaps{KeepDirBytesIncomplete: true},
	}
	rebase := core.SuspendPreflight{Operations: []core.GitOperation{{Checkout: core.DefaultCheckoutKey(), Kind: core.GitOperationKindRebase}}}
	both := untracked
	both.Operations = rebase.Operations
	more := untracked
	more.Untracked = append([]core.UntrackedPath{path("later.txt")}, untracked.Untracked...)
	blocked := untracked
	blocked.Blockers = []core.SuspendBlocker{{Kind: "dirty_submodule", Paths: []string{"vendor/module"}, Remedy: "commit or discard the changes in vendor/module"}}
	raw := both
	raw.Raw = true
	idle := untracked
	idle.Raw = true
	managed := core.RawConversionPreview{
		Checkout: "/work/repo", Destination: "/workspace/session-1/repo", DefaultBranch: "main",
		FetchURL: "https://github.com/example/repo.git", UntrackedFiles: 3, UntrackedBytes: 2_621_440,
	}
	kept := managed
	kept.StagedFiles, kept.UnstagedFiles, kept.UntrackedFiles, kept.HostCheckoutRetained = 1, 2, 1, true
	discard, abort := core.SuspendConsent{DiscardUntracked: true}, core.SuspendConsent{AbortOperations: true}

	var golden strings.Builder
	for _, tc := range []struct {
		name             string
		given            core.SuspendConsent
		detail           string
		dropped          string
		yes, unavailable bool
		finds            []*core.SuspendPreflight // one for each preparation
		answers          string
		fails            bool
		lost             bool // the last preparation finds the source gone
		// converts is the local checkout the Move turns into a container workspace.
		converts *core.RawConversionPreview
		// subagents is how many sub-agents the Move stops that have not
		// handed back, or why that could not be read.
		subagents workingSubagents
	}{
		{name: "untracked, accepted, and another file appears", finds: []*core.SuspendPreflight{&untracked, &more}, answers: "y"},
		{name: "untracked, declined", finds: []*core.SuspendPreflight{&untracked}, answers: "n"},
		{name: "both, accepted", dropped: "Dropped /saved/\nlibrary on the bare target.", finds: []*core.SuspendPreflight{&both, &both}, answers: "yy"},
		{name: "both, only the operation accepted", finds: []*core.SuspendPreflight{&both}, answers: "yn"},
		{name: "a rebase starts after the first answer", finds: []*core.SuspendPreflight{&untracked, &both, &both}, answers: "yy"},
		{name: "a blocker", finds: []*core.SuspendPreflight{&blocked}},
		{name: "a blocker appears after the answer", finds: []*core.SuspendPreflight{&untracked, &blocked}, answers: "y"},
		{name: "preparing again fails", finds: []*core.SuspendPreflight{&untracked}, answers: "y", fails: true},
		{name: "the source is lost after the answer", finds: []*core.SuspendPreflight{&untracked, nil}, answers: "y", lost: true},
		{name: "--discard-untracked", given: discard, finds: []*core.SuspendPreflight{&untracked}},
		{name: "--abort-operation", given: abort, finds: []*core.SuspendPreflight{&both, &both}, answers: "y"},
		{name: "raw checkout, with two working sub-agents", finds: []*core.SuspendPreflight{&raw}, subagents: workingSubagents{count: 2}},
		{name: "a managed checkout moves into a container", finds: []*core.SuspendPreflight{&untracked, &untracked}, answers: "y", converts: &managed},
		{
			name: "a raw checkout moves into a container; the sub-agents' verdict cannot be read", finds: []*core.SuspendPreflight{&idle}, converts: &kept,
			subagents: workingSubagents{unreadable: errors.New("connection refused")},
		},
		{name: "inventory failed", detail: "source offline", finds: []*core.SuspendPreflight{nil}},
		{name: "inventory failed --yes", detail: "source offline", yes: true, finds: []*core.SuspendPreflight{nil}},
		{name: "source unavailable", detail: "source offline", unavailable: true, finds: []*core.SuspendPreflight{nil}},
		{name: "in place", finds: []*core.SuspendPreflight{nil}},
	} {
		fmt.Fprintf(&golden, "=== %s ===\n", tc.name)
		finds, answers := tc.finds, tc.answers
		prepare := func(consent core.SuspendConsent) (core.MovePreparation, error) {
			if len(finds) == 0 {
				if tc.fails {
					return core.MovePreparation{}, errors.New("the destination is gone")
				}
				t.Fatalf("%s: prepared once more than expected", tc.name)
			}
			found := finds[0]
			finds = finds[1:]
			preparation := core.MovePreparation{
				Selection:              core.MoveSelection{SessionID: "session-1", Consent: consent},
				SourceTargetTemplateID: "podman",
				SuspendPreflight:       found,
				DroppedSettings:        tc.dropped,
				SourceUnavailable:      tc.unavailable,
				Conversion:             tc.converts,
				StopsSubagents:         tc.subagents != workingSubagents{},
			}
			if tc.detail != "" {
				preparation.SuspendPreflightFailure = &core.SuspendPreflightFailure{Detail: tc.detail}
			}
			if tc.lost && len(finds) == 0 {
				preparation.SourceUnavailable = true
				preparation.SourceRecovery = &core.MoveRecoveryNotice{CreatedAt: "2026-12-24T00:00:00Z", LiveCheckpoint: true}
			}
			return preparation, nil
		}
		first, err := prepare(tc.given)
		if err != nil {
			t.Fatal(err)
		}
		if tc.dropped != "" || tc.detail != "" && !tc.yes && !tc.unavailable {
			golden.WriteString("dry run:\n" + formatMoveDryRun(&first, tc.subagents) + "interactive:\n")
		}
		ask := func(question string) (bool, error) {
			if answers == "" {
				t.Fatalf("%s: unexpected question: %s", tc.name, question)
			}
			answer := answers[:1]
			answers = answers[1:]
			golden.WriteString(question + answer + "\n")
			return answer == "y", nil
		}
		if tc.yes {
			ask = nil
		}
		settled, refusal, err := consentToMove(first, prepare, ask)
		if len(finds) != 0 || answers != "" {
			t.Errorf("%s: %d preparations and answers %q left over", tc.name, len(finds), answers)
		}
		switch {
		case refusal != nil:
			fmt.Fprintf(&golden, "refused: %s\n\n", refusal)
		case err != nil:
			fmt.Fprintf(&golden, "failed: %s\n\n", err)
		default:
			golden.WriteString(formatMoveNotices(&settled, tc.subagents))
			golden.WriteString(moveConversionText(&settled))
			consent := settled.Selection.Consent
			fmt.Fprintf(&golden, "submitted: discard %t, abort %t\n\n", consent.DiscardUntracked, consent.AbortOperations)
		}
	}
	// A bare destination requests a clear even when there is no size to lose.
	null, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	defer null.Close()
	saved := os.Stdin
	os.Stdin = null
	defer func() { os.Stdin = saved }()
	golden.WriteString("=== bare destination without saved settings ===\n")
	golden.WriteString(capture(t, &os.Stderr, func() error {
		bare := "bare"
		discard := core.ResumeQueueDispositionDiscard
		_, err := promptMoveConfirmation(t.Context(), &core.MovePreparation{
			SourceProfileID: "source", SourceTargetTemplateID: "podman",
			Selection:       core.MoveSelection{SessionID: "session-1", TargetTemplateID: &bare, ClearResourceAllocation: true},
			CarriedCommands: []core.MaterializedQueuedPrompt{{CommandID: "Continue", Kind: core.QueuedCommandKindPrompt{}, Content: []any{map[string]any{"type": "text", "text": "Continue"}}}},
			QueuedCommands:  []core.MaterializedQueuedPrompt{{CommandID: "Summarize", Kind: core.QueuedCommandKindPrompt{}, Content: []any{map[string]any{"type": "text", "text": "Summarize"}}}},
		}, &discard)
		return err
	}) + "n\n")
	core.AssertGolden(t, "testdata", "move-consent", golden.String())
}
