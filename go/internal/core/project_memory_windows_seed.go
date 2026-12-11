package core

import (
	"archive/tar"
	"bytes"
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
	if err := os.MkdirAll(parent, 0o700); err != nil {
		return fmt.Errorf("create project memory seed parent: %w", err)
	}
	lock, err := AcquireFileLockBlocking(filepath.Join(parent, ".memory-seed.lock"))
	if err != nil {
		return fmt.Errorf("lock project memory seed: %w", err)
	}
	defer lock.Drop()
	previousSeed := filepath.Join(parent, ".memory-seed-previous")
	if strings.EqualFold(filepath.Clean(destination), filepath.Clean(previousSeed)) {
		return errors.New("project memory seed destination conflicts with its recovery path")
	}
	if err := recoverWindowsMemorySeed(destination, previousSeed); err != nil {
		return err
	}
	file := lock.File()
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return err
	}
	previous, err := io.ReadAll(file)
	if err != nil {
		return err
	}
	// A torn final append is ignored; every complete prior record stays intact.
	completeEnd := bytes.LastIndexByte(previous, '\n') + 1
	var previousBoot string
	var latest uint64
	for _, line := range strings.Split(strings.TrimSuffix(string(previous[:completeEnd]), "\n"), "\n") {
		if line == "" {
			continue
		}
		fields := strings.Fields(line)
		if len(fields) != 2 {
			return errors.New("invalid project memory seed sequence record")
		}
		previousBoot = fields[0]
		latest, err = strconv.ParseUint(fields[1], 10, 64)
		if err != nil {
			return fmt.Errorf("invalid project memory seed sequence record: %w", err)
		}
	}
	if previousBoot == boot && sequence < latest && operation != "discard" {
		return errors.New("project memory seed attempt was superseded by a newer publication")
	}
	name := fmt.Sprintf(".memory-seed-stage-%s-%d", boot, sequence)
	staging := filepath.Join(parent, name)
	switch operation {
	case "stage":
		if err := sweepWindowsMemorySeedStages(parent, boot, sequence, false); err != nil {
			logger.Warn("could not remove superseded project memory seed stages", "error", err)
		}
		// A retry may replace its own incomplete stage after a crash.
		if err := os.RemoveAll(staging); err != nil {
			return fmt.Errorf("remove previous project memory seed attempt: %w", err)
		}
		return stageWindowsMemorySeed(staging, input)
	case "publish":
		marker, err := os.Stat(filepath.Join(staging, ProjectMemorySeedCompleteMarker))
		if err != nil {
			return fmt.Errorf("project memory seed staging was superseded or incomplete: %w", err)
		}
		if !marker.Mode().IsRegular() {
			return errors.New("project memory seed staging has an invalid completion marker")
		}
		if previousBoot != boot || latest != sequence {
			if err := file.Truncate(int64(completeEnd)); err != nil {
				return err
			}
			if _, err := file.Seek(0, io.SeekEnd); err != nil {
				return err
			}
			if _, err := fmt.Fprintf(file, "%s %d\n", boot, sequence); err != nil {
				return err
			}
		}
		// A crash may leave the sequence ahead of the live seed, but cannot
		// then admit an older attempt over a newer publication. Sync even an
		// equal retry, in case a previous write's sync failed.
		if err := file.Sync(); err != nil {
			return err
		}
		if err := ReachTestHook("memory_seed_after_sequence"); err != nil {
			return err
		}
		if err := os.Remove(filepath.Join(staging, ProjectMemorySeedCompleteMarker)); err != nil {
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
		// This is garbage collection and best-effort invalidation, not the
		// publication fence; cross-boot ordering is tracked by #1863.
		if err := sweepWindowsMemorySeedStages(parent, boot, sequence, true); err != nil {
			logger.Warn("could not remove superseded project memory seed stages", "error", err)
		}
		return nil
	case "discard":
		return os.RemoveAll(staging)
	}
	panic("validated project memory seed operation is unknown")
}

// A crash can leave the prior seed aside either before or after publication.
// Restore it only when there is no live seed; otherwise the live one wins.
func recoverWindowsMemorySeed(destination, previous string) error {
	if _, err := os.Lstat(previous); errors.Is(err, os.ErrNotExist) {
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect previous project memory seed: %w", err)
	}
	if _, err := os.Lstat(destination); errors.Is(err, os.ErrNotExist) {
		if err := os.Rename(previous, destination); err != nil {
			return fmt.Errorf("restore previous project memory seed: %w", err)
		}
		return nil
	} else if err != nil {
		return fmt.Errorf("inspect project memory seed: %w", err)
	}
	currentInfo, currentErr := os.Stat(destination)
	if currentErr != nil {
		return fmt.Errorf("inspect live project memory seed: %w", currentErr)
	}
	previousInfo, previousErr := os.Stat(previous)
	if previousErr != nil {
		return fmt.Errorf("inspect previous project memory seed: %w", previousErr)
	}
	if os.SameFile(currentInfo, previousInfo) {
		return errors.New("previous project memory seed aliases the live seed")
	}
	if err := os.RemoveAll(previous); err != nil {
		return fmt.Errorf("remove superseded project memory seed: %w", err)
	}
	return nil
}

func sweepWindowsMemorySeedStages(parent, boot string, sequence uint64, publish bool) error {
	entries, err := os.ReadDir(parent)
	if err != nil {
		return err
	}
	for _, entry := range entries {
		name := entry.Name()
		rest, modern := strings.CutPrefix(name, ".memory-seed-stage-")
		if !modern && !(publish && strings.HasPrefix(name, ".memory-seed-stage.")) {
			continue
		}
		attemptBoot, attemptText, hasSequence := strings.Cut(rest, "-")
		attempt, parseErr := strconv.ParseUint(attemptText, 10, 64)
		if !publish {
			if !modern || !hasSequence || parseErr != nil || attemptBoot != boot || attempt >= sequence {
				continue
			}
		} else if modern && hasSequence && parseErr == nil && attemptBoot == boot && attempt > sequence {
			continue
		}
		if err := os.RemoveAll(filepath.Join(parent, name)); err != nil {
			return fmt.Errorf("remove superseded project memory seed %s: %w", name, err)
		}
	}
	return nil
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
	if err := os.Mkdir(staging, 0o700); err != nil {
		return fmt.Errorf("create project memory seed staging: %w", err)
	}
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
			return os.WriteFile(filepath.Join(staging, ProjectMemorySeedCompleteMarker), nil, 0o600)
		}
		if strings.ContainsAny(name, `\:`) || (name != "." && !filepath.IsLocal(filepath.FromSlash(name))) {
			return fmt.Errorf("invalid project memory seed path %q", header.Name)
		}
		destination := filepath.Join(staging, filepath.FromSlash(name))
		switch header.Typeflag {
		case tar.TypeDir:
			if err := os.MkdirAll(destination, 0o700); err != nil {
				return err
			}
		case tar.TypeReg, 0: // Older tar writers use NUL for a regular file.
			if err := os.MkdirAll(filepath.Dir(destination), 0o700); err != nil {
				return err
			}
			output, err := os.OpenFile(destination, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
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
