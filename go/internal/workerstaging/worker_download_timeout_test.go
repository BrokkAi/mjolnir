package workerstaging

import (
	"context"
	"crypto/sha256"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestWorkerPublicationDeadlinePreservesSyncFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows has no directory sync")
	}
	dir := t.TempDir()
	file, err := os.CreateTemp(dir, ".tmp")
	if err != nil {
		t.Fatal(err)
	}
	data := []byte(core.WorkerBuildStamp())
	if _, err := file.Write(data); err != nil {
		t.Fatal(err)
	}
	digest := fmt.Sprintf("%x", sha256.Sum256(data))
	syncFailure := errors.New("directory sync failed")
	executor := core.CancellableProcessExecutorWithTimeout(time.Second)
	err = func() (err error) {
		ctx, finish := workerDownloadContext(context.Background(), executor)
		defer finish(&err)
		_, err = publishCachedWorker(ctx, file, dir, digest, func(string) error {
			<-ctx.Done()
			return syncFailure
		})
		return err
	}()
	if !errors.Is(err, context.DeadlineExceeded) || !errors.Is(err, context.Canceled) || !errors.Is(err, syncFailure) || errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("deadline and sync failure identities: %v", err)
	}
	if !strings.Contains(err.Error(), "worker staging timed out") || !strings.Contains(err.Error(), filepath.Join(dir, digest)) || !strings.Contains(err.Error(), syncFailure.Error()) {
		t.Fatalf("deadline and sync failure details: %v", err)
	}
}
