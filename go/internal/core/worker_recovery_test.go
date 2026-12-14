package core

import (
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestWorkerOwnershipMarkersOnlyListsDepthTwoRegularFiles(t *testing.T) {
	root := t.TempDir()
	first := filepath.Join(root, "11111111111111111111111111111111")
	second := filepath.Join(root, "22222222222222222222222222222222")
	for _, directory := range []string{filepath.Join(first, "nested"), second} {
		if err := os.MkdirAll(directory, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	firstMarker := filepath.Join(first, "ownership.json")
	secondMarker := filepath.Join(second, "ownership.json")
	for _, path := range []string{firstMarker, secondMarker, filepath.Join(first, "nested", "ownership.json")} {
		if err := os.WriteFile(path, []byte(`{}`), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(root, "33333333333333333333333333333333"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, "loose.json"), []byte(`{}`), 0o600); err != nil {
		t.Fatal(err)
	}
	got, err := WorkerOwnershipMarkers(root)
	if err != nil {
		t.Fatal(err)
	}
	want := []string{firstMarker, secondMarker}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("markers = %q, want %q", got, want)
	}
}
