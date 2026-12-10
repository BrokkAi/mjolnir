// Port of mj-worker/src/worker_runtime/unix/live_sync.rs.
//
// One prepared live checkpoint sync: the worker's restore fields, the native
// files, the supplemental files and the Git capture, staged under the
// worker's root and served range by range to the connection that prepared
// it.

package worker

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/BrokkAi/mjolnir/go/internal/checkpoint"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// nextPrepare numbers the syncs this process prepares, from 1.
var nextPrepare atomic.Uint64

// liveSyncPermit is the ownership of the relay's one-sync lock: held from
// preparation until the prepared sync is released or dropped. Rust's owned
// mutex guard; a sync.Mutex may be unlocked by another goroutine.
type liveSyncPermit struct {
	mutex *sync.Mutex
	once  sync.Once
}

func newLiveSyncPermit(mutex *sync.Mutex) *liveSyncPermit {
	return &liveSyncPermit{mutex: mutex}
}

func (p *liveSyncPermit) release() {
	p.once.Do(p.mutex.Unlock)
}

// preparedSync is the sync a bulk connection owns until it releases it or
// disconnects. Its staging directory and the relay's sync lock go together.
type preparedSync struct {
	id        string
	directory string
	// paths are the sources of each file's bytes, by sync path; SQLite
	// pages keep logical offsets.
	paths  map[string]string
	permit *liveSyncPermit
}

// drop removes the staging directory and releases the sync lock, as Rust's
// Drop and then its fields' drops do. Calling it again does nothing more.
func (p *preparedSync) drop() {
	// The lock goes even if the removal panics, as a struct's fields drop
	// after its Drop.
	defer p.permit.release()
	if err := removeDirAll(p.directory); err != nil {
		slog.Warn("remove live sync staging", "error", err, "path", p.directory)
	}
}

// prepareLiveSync stages a sync. It owns permit: on any failure, including a
// panic, the staging is removed and the lock released, as Rust drops what the
// function holds.
func prepareLiveSync(ctx context.Context, root string, known []core.KnownFile, repositories []core.SyncRepository, reportDirectories *[]string, fields core.SyncWorkerFields, nativeID *string, permit *liveSyncPermit) (*preparedSync, core.RelayResponsePayload, error) {
	return prepareLiveSyncContext(ctx, root, known, repositories, reportDirectories, fields, nativeID, permit, func(string) {})
}

func prepareLiveSyncContext(ctx context.Context, root string, known []core.KnownFile, repositories []core.SyncRepository, reportDirectories *[]string, fields core.SyncWorkerFields, nativeID *string, permit *liveSyncPermit, progress func(string)) (*preparedSync, core.RelayResponsePayload, error) {
	id := fmt.Sprintf("%d-%d", os.Getpid(), nextPrepare.Add(1))
	directory := filepath.Join(root, "sync-staging", id)
	if err := os.MkdirAll(directory, 0o777); err != nil {
		permit.release()
		return nil, nil, err
	}
	prepared := &preparedSync{id: id, directory: directory, paths: map[string]string{}, permit: permit}
	succeeded := false
	defer func() {
		if !succeeded {
			prepared.drop()
		}
	}()
	payload, err := prepared.stage(ctx, root, known, repositories, reportDirectories, fields, nativeID, progress)
	if err != nil {
		return nil, nil, err
	}
	succeeded = true
	return prepared, payload, nil
}

// stage fills the staging directory and describes it.
func (prepared *preparedSync) stage(ctx context.Context, root string, known []core.KnownFile, repositories []core.SyncRepository, reportDirectories *[]string, fields core.SyncWorkerFields, nativeID *string, progress func(string)) (core.RelayResponsePayload, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	launch, err := core.WorkerLaunchConfigRead(filepath.Join(root, "launch.json"))
	if err != nil {
		return nil, err
	}
	currentDirectory, err := os.Getwd()
	if err != nil {
		return nil, err
	}
	initializeLaunchEnvironment(&launch, currentDirectory)
	endpoint, err := credentialEndpoint(&launch)
	if err != nil {
		return nil, err
	}
	launch.HarnessHome = endpoint.Home
	files := []core.SyncFile{}
	ordinal := fields.Ordinal
	fieldsPath := filepath.Join(prepared.directory, "fields-source.json")
	encodedFields, err := core.SerdeJSON(fields)
	if err != nil {
		return nil, err
	}
	if err := os.WriteFile(fieldsPath, encodedFields, 0o666); err != nil {
		return nil, err
	}
	if err := prepared.addFile(ctx, func() { progress("fields") }, &files, known, "fields.json", fieldsPath, core.SyncTypeWholeFile); err != nil {
		return nil, err
	}
	progress("fields")
	derived := filepath.Join(prepared.directory, "derived")
	if err := os.MkdirAll(derived, 0o777); err != nil {
		return nil, err
	}
	if nativeID != nil {
		selected, err := checkpoint.CollectNativeSyncArtifactsContext(ctx, launch.Harness, launch.HarnessHome, *nativeID, true, derived, func() { progress("native") })
		if err != nil {
			return nil, err
		}
		for _, item := range selected {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := prepared.addArtifact(ctx, func() { progress("native") }, &files, known, item.Artifact, item.SyncType, item.Derived); err != nil {
				return nil, err
			}
			progress("native")
		}
		if launch.Harness == core.HarnessKindCodex {
			goal, found, err := codexGoalCollect(launch.HarnessHome, *nativeID)
			if err != nil {
				return nil, err
			}
			if found {
				if err := ctx.Err(); err != nil {
					return nil, err
				}
				if err := prepared.addArtifact(ctx, func() { progress("native") }, &files, known, goal, core.SyncTypeWholeFile, true); err != nil {
					return nil, err
				}
				progress("native")
			}
		}
	}
	supplemental, _, err := checkpoint.CollectCheckpointSupplementalArtifactsContext(ctx, func() { progress("supplemental") }, root, launch.HarnessHome, launch.Cwd, reportDirectories)
	if err != nil {
		return nil, err
	}
	for _, artifact := range supplemental {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		text, err := core.ArchivePathText(artifact.RelativePath)
		if err != nil {
			return nil, err
		}
		path := core.LiveSyncNativePrefix + text
		if _, present := prepared.paths[path]; !present {
			if err := prepared.addArtifact(ctx, func() { progress("supplemental") }, &files, known, artifact, core.SyncTypeWholeFile, true); err != nil {
				return nil, err
			}
			progress("supplemental")
		}
	}
	git := []core.RepositoryGitCapture{}
	for _, repository := range repositories {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		id := repository.ID
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		phase := "git:" + id
		progress(phase)
		runner := liveSyncGit{ctx: ctx, activity: func() { progress(phase) }}
		if id != "" && !singleNormalComponent(id) {
			return nil, errors.New("invalid repository id")
		}
		prefix := "git"
		if id != "" {
			prefix = "git/" + id
		}
		var capture core.GitCapture
		if repository.Borrowed {
			capture = core.GitCaptureBorrowed{}
		} else {
			base := filepath.Join(prepared.directory, fmt.Sprintf("capture-%d", len(git)))
			captureRoot := repository.Checkout
			if repository.Primary && core.PathStartsWith(launch.Cwd, repository.Checkout) {
				captureRoot = launch.Cwd
			}
			pack := base + ".pack"
			// Git is captured from the checkout's root, not from a
			// directory inside it.
			var snapshot checkpoint.WorkspaceSnapshot
			captured := false
			checkout, subdirectory, captureErr := checkpoint.CheckoutLocation(runner, captureRoot)
			if captureErr == nil {
				var originOverride *string
				required := false
				retain := false
				switch repository.AcceptedOrigin.Kind {
				case core.AcceptedOriginKindNotAccepted:
					if repository.Cutoff == nil && repository.OriginOverride == nil {
						hasOrigin, err := checkpoint.LiveCheckoutHasOrigin(runner, checkout)
						if err != nil {
							captureErr = err
						} else if !hasOrigin {
							retain = true
						}
					}
					originOverride = repository.OriginOverride
				case core.AcceptedOriginKindURL:
					url := repository.AcceptedOrigin.URL
					originOverride, required = &url, true
				case core.AcceptedOriginKindNoOrigin:
					if repository.Cutoff == nil {
						retain = true
					}
				case core.AcceptedOriginKindPresentURLUnknown:
					hasOrigin, err := checkpoint.LiveCheckoutHasOrigin(runner, checkout)
					switch {
					case err != nil:
						captureErr = err
					case !hasOrigin:
						captureErr = errors.New("the origin observed at acceptance is no longer configured")
					}
					required = true
				}
				if captureErr == nil && !retain {
					snapshot, captureErr = checkpoint.CaptureLiveWorkspaceSnapshotWithCutoff(runner, checkout, pack,
						originOverride, &launch.SessionID, repository.Cutoff, required, repository.Managed)
					captured = captureErr == nil
				} else if captureErr == nil {
					// A local-only checkout survives Restart in place; no Git
					// part may be sent as if it could reconstruct that
					// checkout elsewhere.
					capture = core.GitCaptureRetained{Checkout: checkout}
				}
			}
			// A capture that was stopped did not fail: the whole sync is
			// abandoned rather than reported with this repository failed.
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if captureErr != nil {
				capture = core.GitCaptureFailed{Error: captureErr.Error()}
			} else if captured {
				metadata := base + ".json"
				encoded, err := core.SerdeJSON(snapshot.Metadata)
				if err != nil {
					return nil, err
				}
				if err := os.WriteFile(metadata, encoded, 0o666); err != nil {
					return nil, err
				}
				if err := prepared.addFile(ctx, func() { progress(phase) }, &files, known, prefix+"/metadata.json", metadata, core.SyncTypeWholeFile); err != nil {
					return nil, err
				}
				checkoutFile := base + ".checkout.json"
				checkoutJSON, err := core.SerdeJSON(struct {
					CheckoutSubdirectory *string `json:"checkout_subdirectory"`
				}{subdirectory})
				if err != nil {
					return nil, err
				}
				if err := os.WriteFile(checkoutFile, checkoutJSON, 0o666); err != nil {
					return nil, err
				}
				if err := prepared.addFile(ctx, func() { progress(phase) }, &files, known, prefix+"/checkout.json", checkoutFile, core.SyncTypeWholeFile); err != nil {
					return nil, err
				}
				if snapshot.Pack != nil {
					if err := prepared.addFile(ctx, func() { progress(phase) }, &files, known, prefix+"/pack", *snapshot.Pack, core.SyncTypeWholeFile); err != nil {
						return nil, err
					}
				}
				capture = core.GitCaptureCaptured{}
			}
		}
		git = append(git, core.RepositoryGitCapture{ID: id, Capture: capture})
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if err := core.ReachTestHook("live_sync_worker_prepared"); err != nil {
		return nil, err
	}
	return core.RelayResponsePayloadSyncPrepared{
		PrepareID:           prepared.id,
		Files:               files,
		WorkerFieldsOrdinal: ordinal,
		Git:                 git,
	}, nil
}

func (p *preparedSync) addArtifact(ctx context.Context, progress func(), files *[]core.SyncFile, known []core.KnownFile, artifact core.NativeArtifact, syncType core.SyncType, derived bool) error {
	text, err := core.ArchivePathText(artifact.RelativePath)
	if err != nil {
		return err
	}
	path := core.LiveSyncNativePrefix + text
	var source string
	switch data := artifact.Data.(type) {
	case core.NativeArtifactDataFile:
		source = string(data)
	case core.NativeArtifactDataBytes:
		source = filepath.Join(p.directory, fmt.Sprintf("source-%d", len(*files)))
		file, err := os.OpenFile(source, os.O_WRONLY|os.O_CREATE|os.O_TRUNC, 0o666)
		if err != nil {
			return err
		}
		input := bytes.NewReader(data)
		buffer := make([]byte, 65536)
		for input.Len() > 0 {
			if err := ctx.Err(); err != nil {
				file.Close()
				return err
			}
			n, err := input.Read(buffer)
			if err != nil {
				file.Close()
				return err
			}
			if _, err := file.Write(buffer[:n]); err != nil {
				file.Close()
				return err
			}
			progress()
		}
		if err := file.Close(); err != nil {
			return err
		}
	default:
		return errors.New("native artifact has no data")
	}
	if syncType == core.SyncTypeSqlitePages && !derived {
		// A database the sync does not transform is read straight from its
		// source, in one read transaction.
		if _, present := p.paths[path]; present {
			return fmt.Errorf("duplicate live sync path %s", path)
		}
		staged := filepath.Join(p.directory, fmt.Sprintf("file-%d", len(*files)))
		file, err := checkpoint.PrepareSqliteDirectContext(ctx, path, source, staged, knownFor(known, path), progress)
		if err != nil {
			return err
		}
		p.paths[path] = file.ReadPath
		*files = append(*files, file.File)
		return nil
	}
	return p.addFile(ctx, progress, files, known, path, source, syncType)
}

// knownFor is the known file at path, if the mirror holds one.
func knownFor(known []core.KnownFile, path string) *core.KnownFile {
	for index := range known {
		if known[index].Path == path {
			return &known[index]
		}
	}
	return nil
}

func (p *preparedSync) addFile(ctx context.Context, progress func(), files *[]core.SyncFile, known []core.KnownFile, path string, source string, syncType core.SyncType) error {
	if _, present := p.paths[path]; present {
		return fmt.Errorf("duplicate live sync path %s", path)
	}
	staged := filepath.Join(p.directory, fmt.Sprintf("file-%d", len(*files)))
	file, err := checkpoint.PrepareFileContext(ctx, path, source, staged, syncType, knownFor(known, path), progress)
	if err != nil {
		return err
	}
	p.paths[path] = file.ReadPath
	*files = append(*files, file.File)
	return nil
}

// singleNormalComponent is whether id, as a Rust path, is exactly one normal
// component: not empty, not rooted, not "." or "..", and not several
// components. Rust's Path::components drops empty and interior "." parts.
func singleNormalComponent(id string) bool {
	if strings.HasPrefix(id, "/") {
		return false
	}
	components := []string{}
	for index, part := range strings.Split(id, "/") {
		switch {
		case part == "":
		case part == "." && index != 0:
		default:
			components = append(components, part)
		}
	}
	return len(components) == 1 && components[0] != "." && components[0] != ".."
}

// readLiveSync serves len bytes at offset of one prepared file, base64
// encoded.
func readLiveSync(prepared *preparedSync, id string, file string, offset uint64, length uint64) (core.RelayResponsePayload, error) {
	return readLiveSyncContext(context.Background(), prepared, id, file, offset, length, func(string) {})
}

func readLiveSyncContext(ctx context.Context, prepared *preparedSync, id string, file string, offset uint64, length uint64, progress func(string)) (core.RelayResponsePayload, error) {
	if prepared.id != id {
		return nil, errors.New("unknown prepare id")
	}
	if length > core.RelayReplayByteBudget {
		return nil, errors.New("range exceeds relay frame budget")
	}
	path, ok := prepared.paths[file]
	if !ok {
		return nil, errors.New("unknown sync file")
	}
	input, err := core.NativeArtifactDataOpenFile(path)
	if err != nil {
		return nil, err
	}
	defer input.Close()
	end := offset + length
	if end < offset {
		return nil, errors.New("range overflow")
	}
	info, err := input.Stat()
	if err != nil {
		return nil, err
	}
	if end > uint64(info.Size()) {
		return nil, errors.New("range exceeds file")
	}
	if _, err := input.Seek(int64(offset), io.SeekStart); err != nil {
		return nil, err
	}
	data := make([]byte, length)
	for start := 0; start < len(data); {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		end := min(start+256*1024, len(data))
		if err := readFully(input, data[start:end]); err != nil {
			return nil, err
		}
		start = end
		if start < len(data) {
			progress("read")
		}
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return core.RelayResponsePayloadSyncRange{Data: base64.StdEncoding.EncodeToString(data)}, nil
}

// readFully is std::io::Read::read_exact.
func readFully(input io.Reader, buffer []byte) error {
	if _, err := io.ReadFull(input, buffer); err != nil {
		if errors.Is(err, io.ErrUnexpectedEOF) || errors.Is(err, io.EOF) {
			return errors.New("failed to fill whole buffer")
		}
		return err
	}
	return nil
}

// releaseLiveSync removes the prepared sync's staging. The caller drops the
// sync itself.
func releaseLiveSync(prepared *preparedSync, id string) (core.RelayResponsePayload, error) {
	if prepared.id != id {
		return nil, errors.New("unknown prepare id")
	}
	if err := removeDirAllStrict(prepared.directory); err != nil {
		return nil, fmt.Errorf("remove live sync staging: %w", err)
	}
	return core.RelayResponsePayloadSyncReleased{}, nil
}

// liveSyncGit uses the same environment as checkpoint's system runner.
type liveSyncGit struct {
	ctx      context.Context
	activity func()
}

func (g liveSyncGit) Run(repo string, cmd *checkpoint.GitCommand) (checkpoint.GitOutput, error) {
	return g.run(repo, cmd, nil)
}
func (g liveSyncGit) RunToFile(repo string, cmd *checkpoint.GitCommand, output *os.File) (checkpoint.GitOutput, error) {
	return g.run(repo, cmd, output)
}
func (g liveSyncGit) run(repo string, cmd *checkpoint.GitCommand, output *os.File) (checkpoint.GitOutput, error) {
	result, err := core.RunWithInputActivity(g.ctx, checkpoint.PrepareGitCommand(repo, cmd), cmd.Stdin, output, g.activity)
	if err != nil {
		return checkpoint.GitOutput{}, fmt.Errorf("run git in %s: %w", repo, err)
	}
	return checkpoint.GitOutput{Status: result.Status.ExitCode(), Stdout: result.Stdout, Stderr: result.Stderr}, nil
}
