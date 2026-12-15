package checkpoint

import (
	"os"
	"path/filepath"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestReadCheckpointTranscriptSelectiveVerification(t *testing.T) {
	newArchive := func(t *testing.T) (string, ArchiveInput) {
		t.Helper()
		path := filepath.Join(t.TempDir(), "checkpoint.hel.zip")
		in := input()
		if len(in.CanonicalSession.Transcript) == 0 {
			t.Fatal("fixture transcript is empty")
		}
		archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &in))
		return path, in
	}
	t.Run("unrelated payload corruption", func(t *testing.T) {
		path, in := newArchive(t)
		archiveOverwriteEntryData(t, path, "native/sessions/native-1/rollout.jsonl", []byte("X"))
		if _, err := VerifyArchiveStreaming(path); err == nil {
			t.Fatal("full verification accepted corrupt native payload")
		}
		got, err := ReadCheckpointTranscript(path, in.Session.ID, nil)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(got, in.CanonicalSession.Transcript) {
			t.Fatalf("transcript = %#v", got)
		}
	})
	t.Run("transcript corruption", func(t *testing.T) {
		path, in := newArchive(t)
		archiveOverwriteEntryData(t, path, canonicalSessionPath, []byte("X"))
		if _, err := ReadCheckpointTranscript(path, in.Session.ID, nil); err == nil {
			t.Fatal("accepted corrupt canonical transcript")
		}
	})
	t.Run("manifest corruption", func(t *testing.T) {
		path, in := newArchive(t)
		archiveOverwriteEntryData(t, path, manifestPath, []byte("X"))
		if _, err := ReadCheckpointTranscript(path, in.Session.ID, nil); err == nil {
			t.Fatal("accepted corrupt manifest")
		}
	})
	t.Run("directory corruption", func(t *testing.T) {
		path, in := newArchive(t)
		info, err := os.Stat(path)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.Truncate(path, info.Size()-32); err != nil {
			t.Fatal(err)
		}
		if _, err := ReadCheckpointTranscript(path, in.Session.ID, nil); err == nil {
			t.Fatal("accepted incomplete ZIP directory")
		}
	})
	t.Run("wrong session", func(t *testing.T) {
		path, _ := newArchive(t)
		if _, err := ReadCheckpointTranscript(path, "different-session", nil); err == nil {
			t.Fatal("accepted different session")
		}
	})
	t.Run("cancellation", func(t *testing.T) {
		path, in := newArchive(t)
		var reads atomic.Int32
		_, err := ReadCheckpointTranscript(path, in.Session.ID, func() bool { return reads.Add(1) >= 3 })
		if !ArchiveVerificationCancelled(err) {
			t.Fatalf("cancellation not propagated: %v", err)
		}
		if reads.Load() < 3 {
			t.Fatalf("canceled after %d probes", reads.Load())
		}
	})
}

func TestReadCheckpointTranscriptSharded(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sharded.hel.zip")
	in := input()
	if len(in.CanonicalSession.Transcript) == 0 {
		t.Fatal("fixture transcript is empty")
	}
	// A small part size forces the canonical snapshot itself into parts.
	if err := writeArchiveInstalledWithPartSize(path, &in, 64); err != nil {
		t.Fatal(err)
	}
	manifest := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(path)).Manifest
	var partPath string
	for _, payload := range manifest.Payloads {
		if payload.Path == canonicalSessionPath && len(payload.Parts) > 1 {
			partPath = payload.Parts[0].Path
		}
	}
	if partPath == "" {
		t.Fatal("canonical payload was not sharded")
	}
	got, err := ReadCheckpointTranscript(path, in.Session.ID, nil)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, in.CanonicalSession.Transcript) {
		t.Fatalf("transcript = %#v", got)
	}
	archiveOverwriteEntryData(t, path, partPath, []byte("X"))
	if _, err := ReadCheckpointTranscript(path, in.Session.ID, nil); err == nil {
		t.Fatal("accepted corrupt canonical part")
	}
}

func TestReadCheckpointTranscriptInMemoryCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "sharded.hel.zip")
	in := input()
	if err := writeArchiveInstalledWithPartSize(path, &in, 64); err != nil {
		t.Fatal(err)
	}
	manifest := archiveMust[VerifiedArchiveMetadata](t)(VerifyArchiveStreaming(path)).Manifest
	var descriptor *core.PayloadDescriptor
	for i := range manifest.Payloads {
		if manifest.Payloads[i].Path == canonicalSessionPath {
			descriptor = &manifest.Payloads[i]
		}
	}
	if descriptor == nil || len(descriptor.Parts) < 3 {
		t.Fatal("fixture has too few canonical parts")
	}
	bodies := make(map[string][]byte, len(descriptor.Parts))
	for _, part := range descriptor.Parts {
		reader, entry := archiveZipEntry(t, path, part.Path)
		body, err := readZipEntry(entry, entry.UncompressedSize64)
		reader.Close()
		if err != nil {
			t.Fatal(err)
		}
		bodies[part.Path] = body
	}
	probes := 0
	_, _, err := reassemblePayload(descriptor, bodies, payloadRetentionCanonicalOnly, func() error {
		probes++
		if probes == 3 {
			return ArchiveReadCancelled{}
		}
		return nil
	})
	if !ArchiveVerificationCancelled(err) || probes != 3 {
		t.Fatalf("in-memory shard cancellation: probes=%d err=%v", probes, err)
	}
}

func TestReadCheckpointTranscriptLateCancellation(t *testing.T) {
	path := filepath.Join(t.TempDir(), "checkpoint.hel.zip")
	in := input()
	archiveMust[VerifiedArchiveMetadata](t)(WriteArchiveAtomic(path, &in))
	var probes atomic.Int32
	if _, err := ReadCheckpointTranscript(path, in.Session.ID, func() bool { probes.Add(1); return false }); err != nil {
		t.Fatal(err)
	}
	last := probes.Load()
	probes.Store(0)
	_, err := ReadCheckpointTranscript(path, in.Session.ID, func() bool { return probes.Add(1) >= last })
	if !ArchiveVerificationCancelled(err) || probes.Load() != last {
		t.Fatalf("late cancellation: probes=%d last=%d err=%v", probes.Load(), last, err)
	}
}

func TestReadCheckpointTranscriptValidationCancellation(t *testing.T) {
	in := input()
	if len(in.CanonicalSession.Transcript) < 2 {
		t.Fatal("fixture needs at least two transcript items")
	}
	checks := 0
	err := in.CanonicalSession.ValidateWithCancellation(func() error {
		checks++
		if checks == 2 {
			return ArchiveReadCancelled{}
		}
		return nil
	})
	if !ArchiveVerificationCancelled(err) || checks != 2 {
		t.Fatalf("validation cancellation: checks=%d err=%v", checks, err)
	}
}
