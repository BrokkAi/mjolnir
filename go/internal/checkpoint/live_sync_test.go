//go:build unix

// Port of the tests in mj-checkpoint/src/live_sync.rs.

package checkpoint

import (
	"crypto/sha256"
	"os"
	"path/filepath"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func liveSyncSHA(data string) string {
	sum := sha256.Sum256([]byte(data))
	return core.LowerHex(sum[:])
}

func TestLiveSyncAppendAndReplacement(t *testing.T) {
	dir := t.TempDir()
	source := filepath.Join(dir, "log")
	checkpointNoError(t, os.WriteFile(source, []byte("first\n"), 0o644))
	first := checkpointMust(PrepareFile("native/log", source, filepath.Join(dir, "a"), core.SyncTypeAppendLog, nil))(t)
	known := core.KnownFile{
		Path:     first.File.Path,
		SyncType: core.SyncTypeAppendLog,
		Inode:    first.File.Inode,
		State: core.KnownFileStateAppend{
			Len:        6,
			TailSha256: liveSyncSHA("first\n"),
		},
	}
	appendFile := checkpointMust(os.OpenFile(source, os.O_WRONLY|os.O_APPEND, 0))(t)
	checkpointMust(appendFile.Write([]byte("next\n")))(t)
	checkpointNoError(t, appendFile.Close())
	second := checkpointMust(PrepareFile("native/log", source, filepath.Join(dir, "b"), core.SyncTypeAppendLog, &known))(t)
	if delta, ok := second.File.Delta.(core.SyncFileDeltaAppend); !ok || delta.From != 6 || delta.To != 11 {
		t.Fatalf("second delta %#v", second.File.Delta)
	}
	replacement := filepath.Join(dir, "replacement")
	checkpointNoError(t, os.WriteFile(replacement, []byte("first\nnew\n"), 0o644))
	checkpointNoError(t, os.Rename(replacement, source))
	third := checkpointMust(PrepareFile("native/log", source, filepath.Join(dir, "c"), core.SyncTypeAppendLog, &known))(t)
	if _, ok := third.File.Delta.(core.SyncFileDeltaWhole); !ok {
		t.Fatalf("third delta %#v", third.File.Delta)
	}
	checkpointNoError(t, os.WriteFile(source, []byte("x"), 0o644))
	fourth := checkpointMust(PrepareFile("native/log", source, filepath.Join(dir, "d"), core.SyncTypeAppendLog, &known))(t)
	if _, ok := fourth.File.Delta.(core.SyncFileDeltaWhole); !ok {
		t.Fatalf("fourth delta %#v", fourth.File.Delta)
	}
}
