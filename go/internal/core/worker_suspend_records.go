package core

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"time"
)

// ReadSuspendRecords reads a fresh batch of worker records; missing files are nil.
func ReadSuspendRecords(root string, names []string) ([]*[]byte, error) {
	answers := make([]*[]byte, 0, len(names))
	for _, name := range names {
		path := filepath.Join(root, name)
		body, err := ReadSharedFile(path)
		switch {
		case err == nil:
			answers = append(answers, &body)
		case errors.Is(err, fs.ErrNotExist):
			answers = append(answers, nil)
		default:
			return nil, fmt.Errorf("read %s: %w", path, err)
		}
	}
	return answers, nil
}

// ClearSuspendRecords removes records, treating a missing record as cleared.
func ClearSuspendRecords(root string, names []string) error {
	for _, name := range names {
		err := os.Remove(filepath.Join(root, name))
		if err != nil && !errors.Is(err, fs.ErrNotExist) {
			return fmt.Errorf("remove suspend record %s: %w", name, err)
		}
	}
	return nil
}

// WriteSuspendRecord atomically publishes the serialized record.
func WriteSuspendRecord(root, name string, body []byte) error {
	return AtomicWriteExisting(filepath.Join(root, name), body)
}

// SuspendOrigins is the accepted-record and Git-origin result from one probe.
type SuspendOrigins struct {
	Origins     []bool
	NotAccepted bool
}

// SuspendHasOrigin interprets RemoteURLArgs("origin") for suspend. A
// missing or replaced checkout can exit nonzero (including status 128).
// Leave it to suspend's missing-checkout handling.
func SuspendHasOrigin(status int, stdout []byte) (bool, error) {
	if status != 0 {
		return false, nil
	}
	urls, err := ParseRemoteURLs(&CommandOutput{Stdout: stdout})
	return urls.FetchURL() != nil, err
}

// ReadSuspendOrigins checks acceptance before examining the repositories.
func ReadSuspendOrigins(root string, repositories []string) (SuspendOrigins, error) {
	records, err := ReadSuspendRecords(root, []string{WorkerSuspendAccepted})
	if err != nil {
		return SuspendOrigins{}, err
	}
	if records[0] != nil {
		return SuspendOrigins{}, nil
	}
	result := SuspendOrigins{NotAccepted: true, Origins: make([]bool, 0, len(repositories))}
	for _, repo := range repositories {
		output, err := runGit(repo, RemoteURLArgs("origin")...)
		if err != nil {
			return SuspendOrigins{}, err
		}
		present, err := SuspendHasOrigin(output.Status.ExitCode(), output.Stdout)
		if err != nil {
			return SuspendOrigins{}, err
		}
		result.Origins = append(result.Origins, present)
	}
	return result, nil
}

// SuspendPoll is one liveness and progress decision.
type SuspendPoll struct {
	Alive    bool
	Progress *SuspendProgress
}

// PollSuspendWorker polls the original worker, then reads its latest progress.
func PollSuspendWorker(root string, identity WorkerIdentity, wait bool) (SuspendPoll, error) {
	count := 1
	if wait {
		count = 20
	}
	for i := 0; i < count; i++ {
		alive, err := identity.IsAlive()
		if err != nil {
			return SuspendPoll{}, err
		}
		if !alive {
			return SuspendPoll{}, nil
		}
		if wait {
			time.Sleep(100 * time.Millisecond)
		}
	}
	progress, present, err := WorkerSuspendRead[SuspendProgress](root, WorkerSuspendProgress)
	if err != nil {
		return SuspendPoll{}, err
	}
	result := SuspendPoll{Alive: true}
	if present {
		result.Progress = &progress
	}
	return result, nil
}
