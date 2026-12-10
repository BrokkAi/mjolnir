//go:build unix

package workerbin

import (
	"bytes"
	"context"
	"encoding/binary"
	"io"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestFramedWriteFileRejectsTruncationAndPublishesComplete(t *testing.T) {
	const childRoot = "MJ_TEST_FRAMED_UPLOAD_ROOT"
	if root := os.Getenv(childRoot); root != "" {
		parsed, err := parseCli([]string{"hel", "worker", "write-file", "--root", root, "--path", "file", "--overwrite", "--framed"})
		if err != nil {
			t.Fatal(err)
		}
		if err := runCommand(context.Background(), parsed.command, nil); err != nil {
			t.Fatal(err)
		}
		return
	}
	payload := bytes.Repeat([]byte("0123456789"), 20000)
	framed, err := io.ReadAll(core.NewFramedUploadEncoder(bytes.NewReader(payload)))
	if err != nil {
		t.Fatal(err)
	}
	var header [4]byte
	binary.BigEndian.PutUint32(header[:], 100)
	cases := []struct {
		name    string
		body    []byte
		success bool
	}{
		{"mid-chunk", append(header[:], []byte("partial")...), false},
		{"between-chunks", append([]byte{0, 0, 0, 3}, []byte("abc")...), false},
		{"complete", framed, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			path := filepath.Join(root, "file")
			if err := os.WriteFile(path, []byte("original"), 0600); err != nil {
				t.Fatal(err)
			}
			var output core.CommandOutput
			if tc.success {
				executable, err := os.Executable()
				if err != nil {
					t.Fatal(err)
				}
				command := core.NewCommandSpec(executable, []string{"-test.run=^TestFramedWriteFileRejectsTruncationAndPublishesComplete$"}).WithKeepStdinOpen()
				command.Env = map[string]string{childRoot: root}
				output, err = core.CancellableProcessExecutorWithTimeout(5*time.Second).ExecuteWithStdin(&command, bytes.NewReader(tc.body))
				if err != nil {
					t.Fatalf("framed writer did not exit with stdin open: %v", err)
				}
			} else {
				output = runSelf(t, "TestFramedWriteFileRejectsTruncationAndPublishesComplete", tc.body, map[string]string{childRoot: root})
			}
			if (output.Status == 0) != tc.success {
				t.Fatalf("status %d stderr %s", output.Status, output.Stderr)
			}
			got, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			expected := []byte("original")
			if tc.success {
				expected = payload
			}
			if !bytes.Equal(got, expected) {
				t.Fatal("destination contents changed unexpectedly")
			}
			entries, err := os.ReadDir(root)
			if err != nil || len(entries) != 1 {
				t.Fatalf("temporary file remains: %v %v", entries, err)
			}
		})
	}
}
