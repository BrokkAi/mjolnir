// Port of the tests in mj-core/src/draft.rs.

package core

import (
	"encoding/json"
	"testing"
)

func TestReferenceDraftAcceptsFileMetadataAndRejectsInlineBytes(t *testing.T) {
	reference, err := NewFileAttachmentRef([]byte("abc"), "notes.txt", "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	encodedReference, err := json.Marshal(reference)
	if err != nil {
		t.Fatal(err)
	}
	draft := func(file string) string {
		return ChatDraftPrefix + `{"text":"[file #1: notes.txt]","files":[` + file + `]}`
	}
	file := `{"number":1,"range":{"start":0,"end":20},"filename":"` + reference.Filename + `","reference":` + string(encodedReference)
	if err := ValidateReferenceDraft(draft(file + `}`)); err != nil {
		t.Fatal(err)
	}
	if err := ValidateReferenceDraft(draft(file + `,"data":[1,2,3]}`)); err == nil {
		t.Fatal("inline file bytes were accepted")
	}
	renamed := reference
	renamed.Filename = "../notes.txt"
	encodedRenamed, err := json.Marshal(renamed)
	if err != nil {
		t.Fatal(err)
	}
	unsafe := `{"number":1,"range":{"start":0,"end":20},"filename":"` + reference.Filename + `","reference":` + string(encodedRenamed) + `}`
	if err := ValidateReferenceDraft(draft(unsafe)); err == nil {
		t.Fatal("an unsafe reference filename was accepted")
	}
}
