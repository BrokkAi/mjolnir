package workerstaging

import (
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"runtime"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func stagedCacheWorker(t *testing.T, cacheRoot string, data []byte) *os.File {
	t.Helper()
	file, err := os.CreateTemp(cacheRoot, ".tmp")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write(data); err != nil {
		file.Close() //nolint:errcheck // already failing
		os.Remove(file.Name())
		t.Fatal(err)
	}
	return file
}

func TestPublishingAWorkerRemovesItsStagingLinkBeforeTheArtifactIsPublished(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no directory sync")
	}
	cache := t.TempDir()
	data := StampedWorker([]byte(strings.Repeat("\x07", 256<<10)))
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	file := stagedCacheWorker(t, cache, data)
	staging := file.Name()
	_, err := publishCachedWorker(t.Context(), file, cache, digest, func(directory string) error {
		if _, err := os.Stat(staging); !errors.Is(err, os.ErrNotExist) {
			return fmt.Errorf("staging name remains during directory sync: %v", err)
		}
		info, err := os.Stat(pathJoin(directory, pinnedWorkerFileName()))
		if err != nil {
			return err
		}
		if linkedElsewhere(info) {
			return errors.New("published worker still has a staging hard link")
		}
		return syncDirectory(directory)
	})
	if err != nil {
		t.Fatal(err)
	}
	published := pathJoin(cache, digest, pinnedWorkerFileName())
	if err := core.VerifyWorkerBuild(published); err != nil {
		t.Fatal(err)
	}
}

func TestConcurrentPublicationOfTheSameDigestSucceeds(t *testing.T) {
	cache := t.TempDir()
	data := StampedWorker([]byte(strings.Repeat("\x07", 1<<20)))
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	const publishers = 8
	start := make(chan struct{})
	type outcome struct {
		path string
		err  error
	}
	results := make(chan outcome, publishers)
	for range publishers {
		go func() {
			file, err := os.CreateTemp(cache, ".tmp")
			if err != nil {
				results <- outcome{err: err}
				return
			}
			<-start
			if _, err := file.Write(data); err != nil {
				file.Close() //nolint:errcheck // already failing
				os.Remove(file.Name())
				results <- outcome{err: err}
				return
			}
			path, err := PublishCachedWorker(file, cache, digest)
			results <- outcome{path: path, err: err}
		}()
	}
	close(start)
	wantName := "hel"
	if runtime.GOOS == "windows" {
		wantName = "hel.exe"
	}
	want := pathJoin(cache, digest, wantName)
	for range publishers {
		result := <-results
		if result.err != nil {
			t.Errorf("publish worker: %v", result.err)
			continue
		}
		if result.path != want {
			t.Errorf("published path = %s, want %s", result.path, want)
		}
	}
	if err := core.VerifyWorkerBuild(want); err != nil {
		t.Fatal(err)
	}
}
