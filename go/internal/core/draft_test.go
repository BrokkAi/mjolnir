// Port of the tests in mj-core/src/draft.rs.

package core

import (
	"strings"
	"testing"

	"github.com/BrokkAi/acp-go/jsonvalue"
)

// draftTestValue reads a JSON value as the draft module holds one.
func draftTestValue(t *testing.T, body string) any {
	t.Helper()
	value, err := jsonvalue.Parse([]byte(body))
	if err != nil {
		t.Fatal(err)
	}
	return value
}

func draftTestAddFile(t *testing.T, text *string, number uint64, filename string) jsonvalue.Object {
	t.Helper()
	reference, err := NewFileAttachmentRef([]byte("contents"), filename, "text/plain")
	if err != nil {
		t.Fatal(err)
	}
	encoded, err := transcriptMarshal(reference)
	if err != nil {
		t.Fatal(err)
	}
	start := len(*text)
	*text += FileMarker(number, filename)
	return jsonvalue.Object{
		{Key: "range", Value: jsonvalue.Object{{Key: "start", Value: uint64(start)}, {Key: "end", Value: uint64(len(*text))}}},
		{Key: "number", Value: number},
		{Key: "file", Value: jsonvalue.Object{{Key: "filename", Value: filename}, {Key: "reference", Value: draftTestValue(t, string(encoded))}}},
	}
}

func draftTestImage(start, end int, number uint64) jsonvalue.Object {
	return jsonvalue.Object{
		{Key: "range", Value: jsonvalue.Object{{Key: "start", Value: uint64(start)}, {Key: "end", Value: uint64(end)}}},
		{Key: "number", Value: number},
		{Key: "image", Value: jsonvalue.Object{}},
	}
}

func draftTestDraft(t *testing.T, text string, images, files []any) string {
	t.Helper()
	if images == nil {
		images = []any{}
	}
	if files == nil {
		files = []any{}
	}
	encoded, err := jsonvalue.Marshal(jsonvalue.Object{
		{Key: "text", Value: text},
		{Key: "images", Value: images},
		{Key: "files", Value: files},
	})
	if err != nil {
		t.Fatal(err)
	}
	return ChatDraftPrefix + string(encoded)
}

func TestDraftMergePreservesInterleavedMarkersWithIndependentNumbers(t *testing.T) {
	left := "left "
	leftFile := draftTestAddFile(t, &left, 8, "left.txt")
	leftDraft := draftTestDraft(t, left, nil, []any{leftFile})
	right := "right λ "
	rightFile := draftTestAddFile(t, &right, 8, "right.txt")
	start := len(right)
	right += "[image 9]"
	image := draftTestImage(start, len(right), 9)
	tailFile := draftTestAddFile(t, &right, 1, "tail.txt")
	rightDraft := draftTestDraft(t, right, []any{image}, []any{rightFile, tailFile})
	plainDraft, err := MergeDrafts("plain", rightDraft)
	if err != nil {
		t.Fatal(err)
	}
	plain, err := envelopeDecode(plainDraft)
	if err != nil {
		t.Fatal(err)
	}
	if want := "plain\n\nright λ [file 1: right.txt][image 1][file 2: tail.txt]"; plain.text != want {
		t.Fatalf("plain merge %q, want %q", plain.text, want)
	}

	mergedDraft, err := MergeDrafts(leftDraft, rightDraft)
	if err != nil {
		t.Fatal(err)
	}
	merged, err := envelopeDecode(mergedDraft)
	if err != nil {
		t.Fatal(err)
	}
	if want := "left [file 8: left.txt]\n\nright λ [file 9: right.txt][image 1][file 10: tail.txt]"; merged.text != want {
		t.Fatalf("merge %q, want %q", merged.text, want)
	}
	if len(merged.files) != 3 {
		t.Fatalf("%d files", len(merged.files))
	}
	if len(merged.images) != 1 {
		t.Fatalf("%d images", len(merged.images))
	}
}

func TestDraftRejectsFileOverflowAndAnImageInsideAFilenameMarker(t *testing.T) {
	text := ""
	files := make([]any, 0, MaxFiles)
	for i := 1; i <= MaxFiles; i++ {
		files = append(files, draftTestAddFile(t, &text, uint64(i), "note.txt"))
	}
	other := ""
	extra := draftTestAddFile(t, &other, 1, "extra.txt")
	if _, err := MergeDrafts(draftTestDraft(t, text, nil, files), draftTestDraft(t, other, nil, []any{extra})); err == nil {
		t.Fatal("a merge past MaxFiles files was accepted")
	}

	text = ""
	file := draftTestAddFile(t, &text, 1, "[image 1].txt")
	start := strings.Index(text, "[image 1]")
	if start < 0 {
		t.Fatal("the filename marker holds no image marker")
	}
	image := draftTestImage(start, start+len("[image 1]"), 1)
	if _, err := envelopeDecode(draftTestDraft(t, text, []any{image}, []any{file})); err == nil {
		t.Fatal("an image inside a filename marker was accepted")
	}
}

func TestReferenceDraftRejectsFilePlaceholdersBytesAndInvalidNames(t *testing.T) {
	text := ""
	file := draftTestAddFile(t, &text, 1, "report.txt")
	if err := ValidateReferenceDraft(draftTestDraft(t, text, nil, []any{file})); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		field string
		value any
	}{
		{"placeholder", "pending"},
		{"data_base64", "YQ=="},
		{"filename", "../report.txt"},
	} {
		invalid := file.Clone()
		metadataValue, _ := invalid.Get("file")
		metadata := metadataValue.(jsonvalue.Object).Clone()
		metadata.Set(c.field, c.value)
		invalid.Set("file", metadata)
		if err := ValidateReferenceDraft(draftTestDraft(t, text, nil, []any{invalid})); err == nil {
			t.Fatalf("a file with %s %v was accepted", c.field, c.value)
		}
	}
	mismatch := file.Clone()
	metadataValue, _ := mismatch.Get("file")
	metadata := metadataValue.(jsonvalue.Object).Clone()
	referenceValue, _ := metadata.Get("reference")
	reference := referenceValue.(jsonvalue.Object).Clone()
	reference.Set("filename", "another.txt")
	metadata.Set("reference", reference)
	mismatch.Set("file", metadata)
	if err := ValidateReferenceDraft(draftTestDraft(t, text, nil, []any{mismatch})); err == nil {
		t.Fatal("a reference naming another file was accepted")
	}
}
