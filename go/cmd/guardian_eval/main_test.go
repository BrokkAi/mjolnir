package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"testing"
)

func TestFailedScoreDoesNotPublish(t *testing.T) {
	output := filepath.Join(t.TempDir(), "scores.jsonl")
	err := writeNew(output, func(w io.Writer) error {
		if _, err := w.Write([]byte("partial score")); err != nil {
			return err
		}
		return errors.New("inference failed")
	})
	if err == nil {
		t.Fatal("expected inference failure")
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scores exist after failed score: %v", err)
	}
}
