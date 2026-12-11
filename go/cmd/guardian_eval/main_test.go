package main

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"runtime/debug"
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

func TestCalibrationBuildIdentity(t *testing.T) {
	clean := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: "0123456789abcdef0123456789abcdef01234567"}, {Key: "vcs.modified", Value: "false"}}}
	if got, err := evalBuildCommit(clean, true); err != nil || got != clean.Settings[0].Value {
		t.Fatalf("clean = %q, %v", got, err)
	}
	dirty := &debug.BuildInfo{Settings: []debug.BuildSetting{{Key: "vcs.revision", Value: clean.Settings[0].Value}, {Key: "vcs.modified", Value: "true"}}}
	if _, err := evalBuildCommit(dirty, true); err == nil {
		t.Fatal("dirty calibration accepted")
	}
	if got, err := evalBuildCommit(dirty, false); err != nil || got != clean.Settings[0].Value+"+dirty" {
		t.Fatalf("dirty = %q, %v", got, err)
	}
	if _, err := evalBuildCommit(nil, true); err == nil {
		t.Fatal("unstamped calibration accepted")
	}
	if got, err := evalBuildCommit(nil, false); err != nil || got != "unknown" {
		t.Fatalf("unstamped = %q, %v", got, err)
	}
}

func TestGPUProcessMemoryRequiresMatchingProcess(t *testing.T) {
	if _, err := gpuProcessMemory([]byte("123, 100\n"), 456); !errors.Is(err, errGPUProcessNotListed) {
		t.Fatalf("missing process: %v", err)
	}
	if got, err := gpuProcessMemory([]byte("456, 21\n123, 100\n456, 4\n"), 456); err != nil || got != 25 {
		t.Fatalf("matching process: %d, %v", got, err)
	}
}

func TestGPUPeakSamplerExcludesQueriesOutsideInference(t *testing.T) {
	t.Run("already finished", func(t *testing.T) {
		done := make(chan struct{})
		close(done)
		result := sampleGPUPeak(done, func() (uint64, error) { t.Error("queried after inference"); return 0, nil })
		if result.sampled || result.err != nil {
			t.Fatalf("sample = %+v", result)
		}
	})
	t.Run("finished during query", func(t *testing.T) {
		done, started, resume := make(chan struct{}), make(chan struct{}), make(chan struct{})
		results := make(chan gpuPeakSample, 1)
		go func() {
			results <- sampleGPUPeak(done, func() (uint64, error) { close(started); <-resume; return 999, nil })
		}()
		<-started
		close(done)
		close(resume)
		if result := <-results; result.sampled || result.err != nil {
			t.Fatalf("late sample = %+v", result)
		}
	})
	t.Run("keep only completed in-flight sample", func(t *testing.T) {
		done, second, resume := make(chan struct{}), make(chan struct{}), make(chan struct{})
		results := make(chan gpuPeakSample, 1)
		go func() {
			count := 0
			results <- sampleGPUPeak(done, func() (uint64, error) {
				count++
				if count == 1 {
					return 12, nil
				}
				close(second)
				<-resume
				return 999, nil
			})
		}()
		<-second
		close(done)
		close(resume)
		if result := <-results; !result.sampled || result.peak != 12 || result.err != nil {
			t.Fatalf("sample = %+v", result)
		}
	})
}
