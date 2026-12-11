package main

import (
	"bytes"
	"errors"
	"io"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

func TestPublishMetadataConcurrentDifferentRuns(t *testing.T) {
	path := filepath.Join(t.TempDir(), "metadata.json")
	values := [][]byte{[]byte(`{"provider":"WebGPU","model":"one"}`), []byte(`{"provider":"CPU","model":"two"}`)}
	start := make(chan struct{})
	results := make([]error, len(values))
	var wg sync.WaitGroup
	for i := range values {
		wg.Add(1)
		go func() { defer wg.Done(); <-start; results[i] = publishMetadata(path, values[i]) }()
	}
	close(start)
	wg.Wait()
	if (results[0] == nil) == (results[1] == nil) {
		t.Fatalf("expected exactly one winner: %v", results)
	}
	stored, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	winner := 0
	if results[1] == nil {
		winner = 1
	}
	if !bytes.Equal(bytes.TrimSpace(stored), values[winner]) {
		t.Fatalf("metadata = %s", stored)
	}
	if err := publishMetadata(path, values[winner]); err != nil {
		t.Fatalf("matching metadata: %v", err)
	}
}

func TestFailedScoreDoesNotPublishMetadata(t *testing.T) {
	dir := t.TempDir()
	output := filepath.Join(dir, "scores.jsonl")
	metadata := filepath.Join(dir, "metadata.json")
	err := writeNewWithPublish(output, func(w io.Writer) error {
		if _, err := w.Write([]byte("partial score")); err != nil {
			return err
		}
		return errors.New("inference failed")
	}, func() error { return publishMetadata(metadata, []byte(`{"provider":"WebGPU"}`)) })
	if err == nil {
		t.Fatal("expected inference failure")
	}
	if _, err := os.Stat(metadata); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("metadata exists after failed score: %v", err)
	}
	if _, err := os.Stat(output); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("scores exist after failed score: %v", err)
	}
}
