package core

import (
	"archive/tar"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path"
	"path/filepath"
	"strconv"
	"strings"
)

// ProjectMemorySeedCompleteMarker is the final entry of a complete seed stream.
const ProjectMemorySeedCompleteMarker = ".memory-seed-complete"

// WindowsMemorySeed performs one locked seed operation on the target. A local
// Windows daemon calls it directly; the SSH worker subcommand calls the same
// function with its stdin as input.
func WindowsMemorySeed(operation, destination, boot string, sequence uint64, input io.Reader) error {
	return WindowsMemorySeedWithLogger(operation, destination, boot, sequence, input, slog.Default())
}

// WindowsMemorySeedWithLogger reports cleanup warnings through logger.
func WindowsMemorySeedWithLogger(operation, destination, boot string, sequence uint64, input io.Reader, logger *slog.Logger) error {
	logger = logger.With("destination", destination)
	if operation != "stage" && operation != "publish" && operation != "discard" {
		return fmt.Errorf("unknown project memory seed operation %q", operation)
	}
	if operation == "stage" && input == nil {
		return errors.New("project memory seed stream is missing")
	}
	if len(boot) != 16 || sequence == 0 {
		return errors.New("invalid project memory seed attempt")
	}
	if _, err := hex.DecodeString(boot); err != nil {
		return fmt.Errorf("invalid project memory seed boot id: %w", err)
	}
	cleanDestination := filepath.Clean(destination)
	if destination == "" || cleanDestination == "." || filepath.Dir(cleanDestination) == cleanDestination {
		return errors.New("invalid project memory seed destination")
	}
	parent := filepath.Dir(destination)
	if err := CreateOwnerOnlyDirectory(parent); err != nil {
		return fmt.Errorf("create project memory seed parent: %w", err)
	}
	lock, err := AcquireFileLockBlocking(filepath.Join(parent, ".memory-seed.lock"))
	if err != nil {
		return fmt.Errorf("lock project memory seed: %w", err)
	}
	defer lock.Drop()
	if strings.HasPrefix(strings.ToLower(filepath.Base(cleanDestination)), ".memory-seed-") {
		return errors.New("project memory seed destination conflicts with its recovery path")
	}
	if err := sweepWindowsMemorySeedTrash(parent); err != nil {
		logger.Warn("could not remove previous project memory seed", "error", err)
	}
	// Only the latest stage owns publication, even if cleanup could not
	// remove an older stage. Discard only touches its own attempt.
	attempt := MemorySeedAttempt{Boot: boot, Sequence: sequence}
	fence := filepath.Join(parent, MemorySeedFenceFile)
	if operation != "discard" {
		previous, err := os.ReadFile(fence)
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			return err
		}
		latest := strings.TrimSuffix(string(previous), "\n")
		token := attempt.Fence()
		if token < latest || operation == "publish" && token != latest {
			return errors.New("project memory seed attempt was superseded")
		}
		if operation == "stage" {
			if err := AtomicWriteExisting(fence, []byte(token+"\n")); err != nil {
				return err
			}
		}
	}
	prefix := fmt.Sprintf(".memory-seed-stage-%s-%d-", boot, sequence)
	staging, stageNumber, err := latestWindowsMemoryStage(parent, prefix)
	if err != nil {
		return err
	}
	switch operation {
	case "stage":
		if err := sweepWindowsMemorySeedStages(parent); err != nil {
			logger.Warn("could not remove superseded project memory seed stages", "error", err)
		}
		// A retry gets a fresh stage even if an older one cannot be removed.
		stage := filepath.Join(parent, fmt.Sprintf("%s%d", prefix, stageNumber+1))
		if err := createOwnerOnlyDirectoryExclusive(stage); err != nil {
			return err
		}
		return stageWindowsMemorySeed(stage, input)
	case "publish":
		if staging == "" {
			return errors.New("project memory seed staging was superseded or incomplete")
		}
		marker, err := os.Stat(filepath.Join(staging, ProjectMemorySeedCompleteMarker))
		if err != nil {
			return fmt.Errorf("project memory seed staging was superseded or incomplete: %w", err)
		}
		if !marker.Mode().IsRegular() {
			return errors.New("project memory seed staging has an invalid completion marker")
		}
		if err := ReachTestHook("memory_seed_after_sequence"); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(staging, ProjectMemorySeedCompleteMarker)); err != nil {
			return err
		}
		previousSeed, err := reserveWindowsMemoryAside(parent, boot, sequence)
		if err != nil {
			return err
		}
		hadPrevious := false
		if _, err := os.Lstat(destination); err == nil {
			if err := os.Rename(destination, previousSeed); err != nil {
				return fmt.Errorf("preserve previous project memory seed: %w", err)
			}
			hadPrevious = true
			if err := ReachTestHook("memory_seed_after_aside"); err != nil {
				return err
			}
		} else if !errors.Is(err, os.ErrNotExist) {
			return err
		}
		if err := os.Rename(staging, destination); err != nil {
			if hadPrevious {
				if restoreErr := os.Rename(previousSeed, destination); restoreErr != nil {
					return errors.Join(fmt.Errorf("publish project memory seed: %w", err), fmt.Errorf("restore previous project memory seed: %w", restoreErr))
				}
			}
			return fmt.Errorf("publish project memory seed: %w", err)
		}
		if err := ReachTestHook("memory_seed_after_rename"); err != nil {
			return err
		}
		if hadPrevious {
			if err := os.RemoveAll(previousSeed); err != nil {
				logger.Warn("could not remove previous project memory seed", "path", previousSeed, "error", err)
			}
		}
		if err := sweepWindowsMemorySeedStages(parent); err != nil {
			logger.Warn("could not remove superseded project memory seed stages", "error", err)
		}
		return nil
	case "discard":
		if staging != "" {
			if err := os.RemoveAll(staging); err != nil {
				logger.Warn("could not discard project memory seed stage", "error", err)
			}
		}
		return nil
	}
	panic("validated project memory seed operation is unknown")
}

// An interrupted swap leaves trash, never a candidate for a later restore.
func sweepWindowsMemorySeedTrash(parent string) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	var cleanupErr error
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), ".memory-seed-previous-") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(parent, entry.Name())); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove previous project memory seed %s: %w", entry.Name(), err))
		}
	}
	return cleanupErr
}

func reserveWindowsMemoryAside(parent, boot string, sequence uint64) (string, error) {
	name, err := CreateOwnerOnlyTempDir(parent, fmt.Sprintf(".memory-seed-previous-%s-%d-", boot, sequence))
	if err != nil {
		return "", err
	}
	if err := os.Remove(name); err != nil {
		return "", err
	}
	return name, nil
}

func latestWindowsMemoryStage(parent, prefix string) (string, uint64, error) {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return "", 0, err
	}
	var latest string
	var latestNumber uint64
	for _, entry := range entries {
		suffix, ok := strings.CutPrefix(entry.Name(), prefix)
		if !ok {
			continue
		}
		number, err := strconv.ParseUint(suffix, 10, 64)
		if err != nil || number == 0 {
			continue
		}
		if number > latestNumber {
			latest, latestNumber = filepath.Join(parent, entry.Name()), number
		}
	}
	return latest, latestNumber, nil
}

func sweepWindowsMemorySeedStages(parent string) error {
	var cleanupErr error
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasPrefix(name, ".memory-seed-stage-") && !strings.HasPrefix(name, ".memory-seed-stage.") {
			continue
		}
		if err := os.RemoveAll(filepath.Join(parent, name)); err != nil {
			cleanupErr = errors.Join(cleanupErr, fmt.Errorf("remove superseded project memory seed %s: %w", name, err))
		}
	}
	return cleanupErr
}

type memorySeedCountingReader struct {
	reader io.Reader
	count  int64
}

func (r *memorySeedCountingReader) Read(buffer []byte) (int, error) {
	n, err := r.reader.Read(buffer)
	r.count += int64(n)
	return n, err
}

func stageWindowsMemorySeed(staging string, input io.Reader) (err error) {
	defer func() {
		if err != nil {
			if removeErr := os.RemoveAll(staging); removeErr != nil {
				err = errors.Join(err, fmt.Errorf("remove incomplete project memory seed: %w", removeErr))
			}
		}
	}()
	counted := &memorySeedCountingReader{reader: input}
	archive := tar.NewReader(counted)
	for {
		header, nextErr := archive.Next()
		if nextErr != nil {
			if errors.Is(nextErr, io.EOF) {
				return errors.New("project memory seed stream ended before its completion marker")
			}
			return fmt.Errorf("read project memory seed: %w", nextErr)
		}
		name := path.Clean(header.Name)
		if name == ProjectMemorySeedCompleteMarker {
			if header.Typeflag != tar.TypeReg || header.Size != 0 {
				return errors.New("invalid project memory seed completion marker")
			}
			beforeTrailer := counted.count
			if _, nextErr := archive.Next(); !errors.Is(nextErr, io.EOF) || counted.count-beforeTrailer < 1024 {
				return errors.New("project memory seed stream ended early or has entries after its marker")
			}
			if _, err := io.Copy(io.Discard, counted); err != nil {
				return fmt.Errorf("finish project memory seed stream: %w", err)
			}
			marker, err := CreateOwnerOnlyFile(filepath.Join(staging, ProjectMemorySeedCompleteMarker))
			if err != nil {
				return err
			}
			return marker.Close()
		}
		if strings.ContainsAny(name, `\:`) || (name != "." && !filepath.IsLocal(filepath.FromSlash(name))) {
			return fmt.Errorf("invalid project memory seed path %q", header.Name)
		}
		destination := filepath.Join(staging, filepath.FromSlash(name))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := CreateOwnerOnlyDirectory(destination); err != nil {
				return err
			}
		case tar.TypeReg, 0: // Older tar writers use NUL for a regular file.
			if err := CreateOwnerOnlyDirectory(filepath.Dir(destination)); err != nil {
				return err
			}
			output, err := CreateOwnerOnlyFile(destination)
			if err != nil {
				return err
			}
			_, copyErr := io.Copy(output, archive)
			closeErr := output.Close()
			if err := errors.Join(copyErr, closeErr); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsupported project memory seed entry %q", header.Name)
		}
	}
}
