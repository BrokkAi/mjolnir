// Tests of mj-daemon/src/server_runtime/actions.rs, and the tests of
// mj-daemon/src/server_runtime/tests.rs that call its functions.

package daemon

import (
	"encoding/json"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/server"
)

func TestANewActionWithoutATitleIsNotARename(t *testing.T) {
	empty, blank := "", "  \n"
	directory := "/work/project"
	for _, title := range []*string{nil, &empty, &blank} {
		createdWith, rename := newSessionTitles(title, &directory, "bundle", "claude")
		if createdWith != "project via claude" {
			t.Fatalf("created with %q, want %q", createdWith, "project via claude")
		}
		if rename != nil {
			t.Fatalf("rename = %q, want none", *rename)
		}
	}
}

func TestANewActionKeepsTheTitleAPersonSuppliedAsARename(t *testing.T) {
	title := "My name"
	createdWith, rename := newSessionTitles(&title, nil, "bundle", "claude")
	if createdWith != "My name" {
		t.Fatalf("created with %q, want %q", createdWith, "My name")
	}
	if rename == nil || *rename != "My name" {
		t.Fatalf("rename = %v, want %q", rename, "My name")
	}
}

func TestPhoneCancelTargetsTheMatchingBackgroundAction(t *testing.T) {
	first := phoneActionControl{cancelled: new(atomic.Bool)}
	second := phoneActionControl{cancelled: new(atomic.Bool)}
	actionSessions := map[uint64]string{1: "session-1", 2: "session-2"}
	cancellations := map[uint64]phoneActionControl{1: first, 2: second}

	if !requestPhoneActionCancellation("session-2", actionSessions, cancellations) {
		t.Fatal("the cancel of the matching action was refused")
	}
	if first.cancelled.Load() {
		t.Fatal("the first action was cancelled")
	}
	if !second.cancelled.Load() {
		t.Fatal("the second action was not cancelled")
	}
	if requestPhoneActionCancellation("missing", actionSessions, cancellations) {
		t.Fatal("a session without an action was cancelled")
	}
}

func TestPhoneFileOnlyPromptCarriesAResourceLinkAndHistoryLabel(t *testing.T) {
	file, err := core.NewFileAttachmentRef([]byte("notes"), "review notes.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	encodedFile, err := json.Marshal(file)
	if err != nil {
		t.Fatal(err)
	}
	body := `{"action":"prompt","session_id":"session-1","text":"","files":[` + string(encodedFile) + `]}`
	decoded, err := server.DecodeControllerAction([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	action, ok := decoded.(server.ControllerActionPrompt)
	if !ok {
		t.Fatalf("expected a prompt, got %T", decoded)
	}
	prompt, history, err := preparePhonePrompt(action.Text, action.Images, action.Files)
	if err != nil {
		t.Fatal(err)
	}
	// The attachment readers take the unstable schema's block type.
	blocks, err := referenceBlocks(prompt)
	if err != nil {
		t.Fatal(err)
	}
	references, err := core.FileReferences(blocks)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(references, []core.FileAttachmentRef{file}) {
		t.Fatalf("file references = %+v, want %+v", references, []core.FileAttachmentRef{file})
	}
	if history != "[file: review notes.txt]" {
		t.Fatalf("history = %q, want %q", history, "[file: review notes.txt]")
	}
}
