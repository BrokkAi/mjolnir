//go:build unix

package worker

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"io/fs"
	"math"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"syscall"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/unix"
)

func keepS3ValidPath(p string) bool {
	return p != "" && p != "." && path.Clean(p) == p && !strings.HasPrefix(p, "/") && !strings.Contains(p, "\\") && !strings.ContainsRune(p, 0) && p != ".." && !strings.HasPrefix(p, "../")
}

// Open each component relative to a directory descriptor, never following a
// symlink even if an entry is replaced during the traversal.
func keepS3Open(root *os.File, name string) (*os.File, error) {
	if name != "." && !keepS3ValidPath(name) {
		return nil, errors.New("invalid keep file path")
	}
	rootFD, err := unix.Openat(int(root.Fd()), ".", unix.O_RDONLY|unix.O_DIRECTORY|unix.O_CLOEXEC, 0)
	if err != nil {
		return nil, err
	}
	dir := os.NewFile(uintptr(rootFD), ".")
	parts := strings.Split(name, "/")
	for i, component := range parts {
		flags := unix.O_RDONLY | unix.O_NOFOLLOW | unix.O_NONBLOCK | unix.O_CLOEXEC
		if i < len(parts)-1 {
			flags |= unix.O_DIRECTORY
		}
		fd, openErr := unix.Openat(int(dir.Fd()), component, flags, 0)
		_ = dir.Close()
		if openErr != nil {
			return nil, openErr
		}
		dir = os.NewFile(uintptr(fd), component)
	}
	return dir, nil
}

// Open the checkout first, then pin all three keep components without following symlinks.
func keepS3OpenDirectory(dir string) (*os.File, error) {
	parent := filepath.Dir(dir)
	mj := filepath.Dir(parent)
	if filepath.Base(parent) != "keep" || filepath.Base(mj) != ".mj" {
		return os.Open(dir)
	}
	checkout, err := os.Open(filepath.Dir(mj))
	if err != nil {
		return nil, err
	}
	defer func() { _ = checkout.Close() }()
	return keepS3Open(checkout, ".mj/keep/"+filepath.Base(dir))
}

func keepS3SameRoot(root *os.File, dir string) bool {
	original, err := root.Stat()
	if err != nil {
		return false
	}
	current, err := keepS3OpenDirectory(dir)
	if err != nil {
		return false
	}
	defer func() { _ = current.Close() }()
	info, err := current.Stat()
	return err == nil && os.SameFile(original, info)
}

func keepS3Scan(ctx context.Context, dir string, known []core.KeepS3KnownFile) ([]core.KeepS3ScannedFile, error) {
	files := []core.KeepS3ScannedFile{}
	root, err := keepS3OpenDirectory(dir)
	if errors.Is(err, fs.ErrNotExist) {
		return files, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	cache := make(map[string]core.KeepS3KnownFile, len(known))
	for _, k := range known {
		cache[k.Path] = k
	}
	var walk func(string) error
	walk = func(prefix string) error {
		var d *os.File
		var err error
		if prefix == "" {
			d, err = keepS3Open(root, ".")
		} else {
			d, err = keepS3Open(root, prefix)
		}
		if err != nil {
			return err
		}
		entries, err := d.ReadDir(-1)
		_ = d.Close()
		if err != nil {
			return err
		}
		for _, entry := range entries {
			if err := ctx.Err(); err != nil {
				return err
			}
			name := entry.Name()
			if prefix != "" {
				name = prefix + "/" + name
			}
			if !keepS3ValidPath(name) {
				return errors.New("invalid keep file path")
			}
			if entry.Type()&os.ModeSymlink != 0 {
				return errors.New("symlink in keep directory")
			}
			if entry.Type()&os.ModeType != 0 && !entry.IsDir() {
				continue
			}
			f, err := keepS3Open(root, name)
			if err != nil {
				return fmt.Errorf("open keep entry: %w", err)
			}
			info, err := f.Stat()
			if err != nil {
				_ = f.Close()
				return err
			}
			if info.IsDir() {
				_ = f.Close()
				if err := walk(name); err != nil {
					return err
				}
				continue
			}
			if !info.Mode().IsRegular() {
				_ = f.Close()
				continue
			}
			stat, ok := info.Sys().(*syscall.Stat_t)
			if !ok {
				_ = f.Close()
				return errors.New("missing keep file inode")
			}
			item := core.KeepS3ScannedFile{Path: name, Size: uint64(info.Size()), MtimeNs: info.ModTime().UnixNano(), Inode: stat.Ino}
			cached := cache[name]
			if cached.SHA256 != "" && cached.Size == item.Size && cached.MtimeNs == item.MtimeNs && cached.Inode == item.Inode {
				item.SHA256 = cached.SHA256
			} else {
				h := sha256.New()
				_, err = io.Copy(h, &keepS3ContextReader{ctx: ctx, r: f})
				if err != nil {
					_ = f.Close()
					return err
				}
				after, err := f.Stat()
				if err != nil {
					_ = f.Close()
					return err
				}
				current, err := keepS3Open(root, name)
				if err != nil {
					_ = f.Close()
					return err
				}
				currentInfo, err := current.Stat()
				_ = current.Close()
				if err != nil {
					_ = f.Close()
					return err
				}
				if !keepS3SameMetadata(info, currentInfo) || !keepS3SameMetadata(info, after) {
					_ = f.Close()
					return errors.New("keep file changed during scan")
				}
				item.SHA256 = hex.EncodeToString(h.Sum(nil))
			}
			_ = f.Close()
			files = append(files, item)
		}
		return nil
	}
	if err := walk(""); err != nil {
		return nil, err
	}
	if !keepS3SameRoot(root, dir) {
		return nil, errors.New("keep directory changed during scan")
	}
	sort.Slice(files, func(i, j int) bool { return files[i].Path < files[j].Path })
	return files, nil
}

type keepS3ContextReader struct {
	ctx context.Context
	r   io.Reader
}

func (r *keepS3ContextReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.r.Read(p)
}
func keepS3SameMetadata(a, b fs.FileInfo) bool {
	return os.SameFile(a, b) && a.Size() == b.Size() && a.ModTime().Equal(b.ModTime())
}

func keepS3URL(raw string) bool {
	u, err := url.Parse(raw)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.User == nil
}
func keepS3Validate(item core.KeepS3UploadItem) error {
	if !keepS3ValidPath(item.Path) || item.Size > math.MaxInt64 {
		return errors.New("invalid keep S3 upload")
	}
	if item.URL != "" && !keepS3URL(item.URL) {
		return errors.New("invalid keep S3 upload URL")
	}
	if len(item.Parts) == 0 {
		if !keepS3URL(item.URL) {
			return errors.New("invalid keep S3 upload URL")
		}
		return nil
	}
	var offset uint64
	numbers := map[int]bool{}
	for _, part := range item.Parts {
		if part.PartNumber < 1 || numbers[part.PartNumber] || part.Size == 0 || part.Offset != offset || part.Size > item.Size-offset || !keepS3URL(part.URL) {
			return errors.New("invalid keep S3 upload parts")
		}
		numbers[part.PartNumber] = true
		offset += part.Size
	}
	if offset != item.Size {
		return errors.New("invalid keep S3 upload parts")
	}
	return nil
}

// keepS3HTTPClient is copied before use so the redirect policy cannot be
// overridden by a caller-provided transport.
var keepS3HTTPClient = http.DefaultClient

func keepS3Put(ctx context.Context, raw string, reader io.Reader, size uint64, h hash.Hash) (string, uint64, error) {
	counter := &keepS3CountingReader{r: io.TeeReader(reader, h)}
	var body io.Reader = http.NoBody
	var tracked *keepS3RequestBody
	if size != 0 {
		tracked = &keepS3RequestBody{reader: counter}
		body = tracked
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, raw, body)
	if err != nil {
		return "", 0, errors.New("keep S3 upload failed")
	}
	req.ContentLength = int64(size)
	client := *keepS3HTTPClient
	client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	resp, err := client.Do(req)
	if tracked != nil {
		// Closing under b.mu guarantees any lingering transport goroutine stops
		// touching counter/hash before we read them, without deadlocking if a
		// transport returns early without calling Body.Close.
		_ = tracked.Close()
	}
	if err != nil {
		if ctx.Err() != nil {
			return "", counter.n, ctx.Err()
		}
		return "", counter.n, errors.New("keep S3 upload failed")
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", counter.n, fmt.Errorf("keep S3 upload returned status %d", resp.StatusCode)
	}
	return resp.Header.Get("ETag"), counter.n, nil
}

type keepS3RequestBody struct {
	reader   io.Reader
	mu       sync.Mutex
	isClosed bool
}

func (b *keepS3RequestBody) Read(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.isClosed {
		return 0, io.ErrClosedPipe
	}
	return b.reader.Read(p)
}
func (b *keepS3RequestBody) Close() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.isClosed = true
	return nil
}

type keepS3CountingReader struct {
	r io.Reader
	n uint64
}

func (r *keepS3CountingReader) Read(p []byte) (int, error) {
	n, err := r.r.Read(p)
	r.n += uint64(n)
	return n, err
}

func keepS3Upload(ctx context.Context, dir string, uploads []core.KeepS3UploadItem) ([]core.KeepS3UploadedItem, error) {
	for _, item := range uploads {
		if err := keepS3Validate(item); err != nil {
			return nil, err
		}
	}
	results := make([]core.KeepS3UploadedItem, 0, len(uploads))
	root, err := keepS3OpenDirectory(dir)
	if errors.Is(err, fs.ErrNotExist) {
		for _, item := range uploads {
			results = append(results, core.KeepS3UploadedItem{Path: item.Path, Changed: true})
		}
		return results, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = root.Close() }()
	for _, item := range uploads {
		result := core.KeepS3UploadedItem{Path: item.Path}
		f, err := keepS3Open(root, item.Path)
		if errors.Is(err, fs.ErrNotExist) {
			result.Changed = true
			results = append(results, result)
			continue
		}
		if err != nil {
			return nil, err
		}
		info, err := f.Stat()
		if err != nil {
			_ = f.Close()
			return nil, err
		}
		if !info.Mode().IsRegular() {
			_ = f.Close()
			return nil, errors.New("keep upload target is not a regular file")
		}
		if uint64(info.Size()) != item.Size {
			_ = f.Close()
			result.Changed = true
			results = append(results, result)
			continue
		}
		if len(item.Parts) == 0 {
			limit := int64(item.Size)
			if limit < math.MaxInt64 {
				limit++
			}
			buf, readErr := io.ReadAll(&keepS3ContextReader{ctx: ctx, r: io.LimitReader(f, limit)})
			after, statErr := f.Stat()
			current, openErr := keepS3Open(root, item.Path)
			var currentInfo fs.FileInfo
			if openErr == nil {
				currentInfo, openErr = current.Stat()
				_ = current.Close()
			}
			_ = f.Close()
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			if readErr != nil {
				return nil, readErr
			}
			sum := sha256.Sum256(buf)
			if statErr != nil || openErr != nil || !keepS3SameMetadata(info, after) || !keepS3SameMetadata(info, currentInfo) || !keepS3SameRoot(root, dir) || uint64(len(buf)) != item.Size || hex.EncodeToString(sum[:]) != item.SHA256 {
				results = append(results, core.KeepS3UploadedItem{Path: item.Path, Changed: true})
				continue
			}
			etag, _, uploadErr := keepS3Put(ctx, item.URL, bytes.NewReader(buf), item.Size, sha256.New())
			if uploadErr != nil {
				return nil, uploadErr
			}
			results = append(results, core.KeepS3UploadedItem{Path: item.Path, ETag: etag})
			continue
		}
		h := sha256.New()
		var count uint64
		var uploadErr error
		for _, part := range item.Parts {
			var etag string
			var n uint64
			etag, n, uploadErr = keepS3Put(ctx, part.URL, io.NewSectionReader(f, int64(part.Offset), int64(part.Size)), part.Size, h)
			count += n
			if uploadErr != nil {
				break
			}
			if etag == "" {
				uploadErr = errors.New("keep S3 upload missing part ETag")
				break
			}
			result.Parts = append(result.Parts, core.KeepS3UploadedPart{PartNumber: part.PartNumber, ETag: etag})
		}
		after, statErr := f.Stat()
		current, openErr := keepS3Open(root, item.Path)
		var currentInfo fs.FileInfo
		if openErr == nil {
			currentInfo, openErr = current.Stat()
			_ = current.Close()
		}
		_ = f.Close()
		changed := statErr != nil || openErr != nil || !keepS3SameMetadata(info, after) || !keepS3SameMetadata(info, currentInfo) || !keepS3SameRoot(root, dir)
		if !changed && uploadErr != nil {
			return nil, uploadErr
		}
		changed = changed || count != item.Size || hex.EncodeToString(h.Sum(nil)) != item.SHA256
		if changed {
			if ctx.Err() != nil {
				return nil, ctx.Err()
			}
			result = core.KeepS3UploadedItem{Path: item.Path, Changed: true}
		} else if uploadErr != nil {
			return nil, uploadErr
		}
		results = append(results, result)
	}
	return results, nil
}

func keepS3Response(ctx context.Context, relay *RelayCell, envelope core.RelayRequestEnvelope, frames <-chan connectionFrame) (core.RelayResponseEnvelope, *connectionFrame) {
	response := core.RelayResponseEnvelope{RequestID: envelope.RequestID, ProtocolVersion: envelope.ProtocolVersion}
	rejection := RelayReadValue(relay, func(observer *DurableRelay) core.RelayResponseBody { return observer.envelopeRejection(&envelope) })
	if rejection != nil {
		response.Body = rejection
		return response, nil
	}
	root := RelayReadValue(relay, func(observer *DurableRelay) string { return observer.Root() })
	operation, stop := context.WithCancel(ctx)
	defer stop()
	type result struct {
		payload core.RelayResponsePayload
		err     error
	}
	task := core.SpawnBlocking(func() result {
		launch, err := core.WorkerLaunchConfigRead(filepath.Join(root, runtimeReloadLayout().settings))
		if err != nil {
			return result{err: err}
		}
		cwd := launch.Cwd
		if cwd == "" {
			cwd, err = os.Getwd()
			if err != nil {
				return result{err: err}
			}
		}
		dir, err := core.ResolveSessionKeepDir(cwd, launch.SessionID)
		if err != nil {
			return result{err: err}
		}
		switch request := envelope.Request.(type) {
		case core.RelayRequestKeepS3Scan:
			files, err := keepS3Scan(operation, dir, request.Known)
			return result{payload: core.RelayResponsePayloadKeepS3Scanned{Files: files}, err: err}
		case core.RelayRequestKeepS3Upload:
			uploads, err := keepS3Upload(operation, dir, request.Uploads)
			return result{payload: core.RelayResponsePayloadKeepS3Uploaded{Uploads: uploads}, err: err}
		default:
			return result{err: errors.New("invalid keep S3 request")}
		}
	})
	var interrupted *connectionFrame
	select {
	case <-task.Done():
	case frame := <-frames:
		interrupted = &frame
		stop()
	case <-ctx.Done():
		stop()
	}
	out, err := task.Join(context.Background())
	if err == nil {
		err = out.err
	}
	if err != nil {
		response.Body = compactionError(core.RelayErrorCodeInvalidState, err.Error())
	} else {
		response.Body = core.RelayResponseBodyOk{Payload: out.payload}
	}
	return response, interrupted
}
