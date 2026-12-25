// Port of mj-checkpoint/src/archive/fetch.rs.

package checkpoint

import (
	"archive/zip"
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/wiretypes"
	"lukechampine.com/blake3"
)

// FetchMode is what a caller asked of a path.
type FetchMode struct {
	List          bool
	Sort          *string
	Offset, Limit *uint64
	// Keep refuses a path that is not in a session keep directory or that a
	// symlink leads out of one.
	Keep bool
}

func (m FetchMode) paged() bool {
	return m.Sort != nil || m.Offset != nil || m.Limit != nil
}

// fetchPage is the part of items that mode asks for.
func fetchPage[T any](mode FetchMode, items []T) []T {
	if mode.Offset != nil {
		items = items[min(*mode.Offset, uint64(len(items))):]
	}
	if mode.Limit != nil {
		items = items[:min(*mode.Limit, uint64(len(items)))]
	}
	return items
}

func (m FetchMode) InvalidReason() l10n.Message {
	if !m.List && m.paged() {
		return l10n.Msg("sort, offset and limit require list=true")
	}
	if m.Sort != nil && *m.Sort != "newest" {
		return l10n.Msg("sort must be newest")
	}
	return l10n.Message{}
}

// FetchedKind is what a fetch returned.
type FetchedKind string

const (
	// FetchedKindFile: a regular file, returned as it is.
	FetchedKindFile FetchedKind = "file"
	// FetchedKindDirectory: a directory, returned as a zip archive of
	// everything below it.
	FetchedKindDirectory FetchedKind = "directory"
	// FetchedKindListing: a SessionListing as JSON.
	FetchedKindListing FetchedKind = "listing"
)

func (k *FetchedKind) UnmarshalJSON(data []byte) error {
	var text string
	if err := json.Unmarshal(data, &text); err != nil {
		return err
	}
	switch FetchedKind(text) {
	case FetchedKindFile, FetchedKindDirectory, FetchedKindListing:
		*k = FetchedKind(text)
		return nil
	}
	return fmt.Errorf("unknown variant `%s`, expected one of `file`, `directory`, `listing`", text)
}

// FetchedPath is one path read from a session's target by FetchSessionPath.
type FetchedPath struct {
	Kind FetchedKind
	// Path is the path on the target after symlinks were resolved.
	Path string
	// SourceOS is set by the daemon from the layout used for the fetch.
	SourceOS core.SshHostOs
	payload  *os.File
	length   uint64
	offset   uint64
}

// SavedFetch is a fetched copy on the calling machine, without its content
// in the response.
type SavedFetch struct {
	Path   string      `json:"path"`
	Kind   FetchedKind `json:"kind"`
	Source string      `json:"source"`
	Bytes  uint64      `json:"bytes"`
}

func (s *SavedFetch) UnmarshalJSON(data []byte) error {
	type plain SavedFetch
	return fetchDecodeRequired(data, (*plain)(s), "path", "kind", "source", "bytes")
}

type fetchedHeader struct {
	Kind   FetchedKind `json:"kind"`
	Path   string      `json:"path"`
	Length *uint64     `json:"length,omitempty"`
	// EncodedPath is the exact path when Path cannot hold it.
	EncodedPath string `json:"encoded_path,omitempty"`
}

func (h *fetchedHeader) UnmarshalJSON(data []byte) error {
	type plain fetchedHeader
	err := fetchDecodeRequired(data, (*plain)(h), "kind", "path")
	if err == nil && h.EncodedPath != "" {
		h.Path, err = core.DecodePath(h.EncodedPath)
	}
	return err
}

// LocalPath keeps the source's whole path below `<temp>/mjolnir/<session>`
// so equal filenames from different paths or sessions cannot overwrite each
// other.
func (p *FetchedPath) LocalPath(temp, session string) (string, error) {
	return localFetchPath(p.Kind, p.localSource(), temp, session)
}

// localSource is Path with the names its copy on this machine gets.
func (p *FetchedPath) localSource() string {
	return FetchComponents(p.Path, "/"+string(filepath.Separator))
}

// FetchedPathFromFile is Rust's FetchedPath::from_file. It takes ownership
// of file, closing it on failure.
func FetchedPathFromFile(kind FetchedKind, path string, file *os.File) (*FetchedPath, error) {
	info, err := file.Stat()
	if err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
		return nil, fmt.Errorf("inspect fetched payload: %w", err)
	}
	return &FetchedPath{Kind: kind, Path: path, payload: file, length: uint64(info.Size())}, nil
}

// FetchedPathFromReader is Rust's FetchedPath::from_reader. It takes
// ownership of file, closing it on failure.
func FetchedPathFromReader(kind FetchedKind, path string, reader io.Reader, file *os.File) (*FetchedPath, error) {
	if _, err := io.Copy(file, reader); err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
		return nil, fmt.Errorf("spool fetched payload: %w", err)
	}
	return FetchedPathFromFile(kind, path, file)
}

func (p *FetchedPath) Len() uint64 {
	return p.length
}

func (p *FetchedPath) IsEmpty() bool {
	return p.length == 0
}

// Reader reads the payload from its start. Readers have independent
// positions even though their file handle is shared.
func (p *FetchedPath) Reader() *io.SectionReader {
	return io.NewSectionReader(p.payload, int64(p.offset), int64(p.length))
}

// Close releases the payload file, which every Reader shares. (Rust closes it
// when the last clone drops.)
func (p *FetchedPath) Close() error {
	return p.payload.Close()
}

func (p *FetchedPath) Save(temp, session string) (SavedFetch, error) {
	saved, err := FetchedPathStore(p.Kind, p.localSource(), temp, session, p.length, p.Reader())
	if err == nil {
		saved.Source = p.Path
	}
	return saved, err
}

// FetchedPathStore stages on the destination filesystem and publishes only a
// complete transfer. The copy keeps source's names as they are; see
// FetchComponent. (Rust's FetchedPath::store.)
func FetchedPathStore(kind FetchedKind, source, temp, session string, expected uint64, reader io.Reader) (SavedFetch, error) {
	path, err := localFetchPath(kind, source, temp, session)
	if err != nil {
		return SavedFetch{}, err
	}
	parent := filepath.Dir(path)
	if err := os.MkdirAll(parent, 0o777); err != nil {
		return SavedFetch{}, fmt.Errorf("create fetch destination: %w", err)
	}
	// One lock owns this destination's staging path, including across
	// killed worker processes. Never remove the lock inode: another owner
	// may already be waiting on it. Unrelated destinations stay concurrent.
	keyHash := blake3.Sum256([]byte(path))
	key := hex.EncodeToString(keyHash[:])
	lockFile, err := os.OpenFile(filepath.Join(parent, ".mj-fetch-"+key+".lock"), os.O_WRONLY|os.O_CREATE, 0o666)
	if err != nil {
		return SavedFetch{}, fmt.Errorf("open fetch destination lock: %w", err)
	}
	defer lockFile.Close() //nolint:errcheck // lock file: closing releases the lock; nothing is written
	if err := fetchLockExclusive(lockFile); err != nil {
		return SavedFetch{}, fmt.Errorf("lock fetch destination: %w", err)
	}
	lock := core.NewFileLock(lockFile)
	defer lock.Drop()
	stagePath := filepath.Join(parent, ".mj-fetch-"+key+".part")
	// The lock proves the preceding writer has stopped. Reclaim its partial
	// file before reading a retried payload, so restarts cannot accumulate it.
	if err := os.Remove(stagePath); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return SavedFetch{}, fmt.Errorf("reclaim interrupted fetch: %w", err)
	}
	stageFile, err := os.OpenFile(stagePath, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0o600)
	if err != nil {
		return SavedFetch{}, fmt.Errorf("stage fetch destination: %w", err)
	}
	staged := &stagedFetch{file: stageFile, path: stagePath}
	defer staged.drop()
	received, err := io.Copy(staged.file, reader)
	if err != nil {
		return SavedFetch{}, fmt.Errorf("write fetched payload: %w", err)
	}
	if uint64(received) != expected {
		return SavedFetch{}, fmt.Errorf("incomplete fetch transfer: expected %d bytes, received %d", expected, received)
	}
	if err := core.ReachTestHook("fetch_destination_ready"); err != nil {
		return SavedFetch{}, err
	}
	file := staged.file
	staged.file = nil
	err = file.Sync()
	closeErr := file.Close()
	if err != nil {
		return SavedFetch{}, fmt.Errorf("sync fetched payload: %w", err)
	}
	if closeErr != nil {
		return SavedFetch{}, fmt.Errorf("close fetched payload: %w", closeErr)
	}
	if err := os.Rename(staged.path, path); err != nil {
		return SavedFetch{}, fmt.Errorf("publish fetched payload: %w", err)
	}
	if err := core.SyncDirectory(parent); err != nil {
		return SavedFetch{}, err
	}
	return SavedFetch{Path: path, Kind: kind, Source: source, Bytes: uint64(received)}, nil
}

// WriteTo writes the wire form: metadata framing is unchanged, a JSON line
// followed by payload bytes. It returns the bytes written.
func (p *FetchedPath) WriteTo(writer io.Writer) (int64, error) {
	length := p.length
	header, err := fetchMarshal(fetchedHeader{Kind: p.Kind, Path: p.Path, Length: &length, EncodedPath: core.EncodedPathOf(p.Path)})
	if err != nil {
		return 0, err
	}
	written, err := writer.Write(append(header, '\n'))
	if err != nil {
		return int64(written), err
	}
	copied, err := io.Copy(writer, p.Reader())
	total := int64(written) + copied
	if err != nil {
		return total, fmt.Errorf("stream fetched payload: %w", err)
	}
	if flusher, ok := writer.(interface{ Flush() error }); ok {
		if err := flusher.Flush(); err != nil {
			return total, fmt.Errorf("flush fetched payload: %w", err)
		}
	}
	return total, nil
}

// FetchedPathReadFrom keeps the wire payload in its original anonymous file.
// The metadata line is a prefix, not another copy of the artifact to
// allocate or rewrite. (Rust's FetchedPath::read_from.) It takes ownership
// of file, closing it on failure.
func FetchedPathReadFrom(file *os.File) (*FetchedPath, error) {
	fetched, err := fetchedPathReadFrom(file)
	if err != nil {
		file.Close() //nolint:errcheck // already failing; the earlier error is reported
	}
	return fetched, err
}

func fetchedPathReadFrom(file *os.File) (*FetchedPath, error) {
	if _, err := file.Seek(0, io.SeekStart); err != nil {
		return nil, err
	}
	line, err := bufio.NewReader(file).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	if line == "" {
		return nil, errors.New("the fetched path has no header line")
	}
	if !utf8.ValidString(line) {
		return nil, errors.New("stream did not contain valid UTF-8")
	}
	var header fetchedHeader
	if err := json.Unmarshal([]byte(line), &header); err != nil {
		return nil, fmt.Errorf("decode fetched path header: %w", err)
	}
	offset := uint64(len(line))
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if uint64(info.Size()) < offset {
		return nil, errors.New("fetch header exceeds payload")
	}
	length := uint64(info.Size()) - offset
	if header.Length != nil && length != *header.Length {
		return nil, fmt.Errorf("incomplete fetch transfer: expected %d bytes, received %d", *header.Length, length)
	}
	return &FetchedPath{Kind: header.Kind, Path: header.Path, payload: file, length: length, offset: offset}, nil
}

// CreateFetchSpool creates an anonymous transfer spool file. Internal
// transfer spools belong to the instance's data filesystem, not `/tmp`,
// which is commonly tmpfs. The final user copy keeps its requested
// destination; only rebuildable transport scratch lives here.
func CreateFetchSpool() (*os.File, error) {
	directory := core.CurrentDataLayout().FetchSpoolDir()
	if err := os.MkdirAll(directory, 0o777); err != nil {
		return nil, fmt.Errorf("create fetch spool directory: %w", err)
	}
	file, err := fetchAnonymousFile(directory)
	if err != nil {
		return nil, fmt.Errorf("create fetch spool: %w", err)
	}
	return file, nil
}

// stagedFetch is a partial fetch destination, removed by drop unless it was
// published first.
type stagedFetch struct {
	file *os.File
	path string
}

// drop is Rust's Drop for StagedFetch.
func (s *stagedFetch) drop() {
	if s.file != nil {
		s.file.Close() //nolint:errcheck // already failing; the earlier error is reported
		s.file = nil
	}
	if err := os.Remove(s.path); err != nil && !errors.Is(err, fs.ErrNotExist) {
		slog.Warn("could not remove staged fetch", "path", s.path, "error", err)
	}
}

// FetchDigestPrefix starts a name that stands for one the destination of a
// fetch cannot hold.
const FetchDigestPrefix = "mj-fetch-"

// FetchComponent is the name a fetched copy gives one component of its
// source's path. A name that is not UTF-8 is replaced by its digest: macOS
// refuses such a name, and the JSON that reports where the copy landed could
// not say it. A name with the digests' prefix is replaced too, so it cannot
// be another name's digest. Its letter case does not matter, because the
// destination may ignore case.
//
// Mapping a digest again gives another name, so only the side that knows the
// source's exact path maps it: FetchedPath.Save, or the daemon before it asks
// a worker to store the copy. FetchedPathStore takes the names it is given.
func FetchComponent(name string) string {
	reserved := len(name) >= len(FetchDigestPrefix) && strings.EqualFold(name[:len(FetchDigestPrefix)], FetchDigestPrefix)
	if utf8.ValidString(name) && !reserved {
		return name
	}
	return FetchComponentDigest(name)
}

// FetchComponents applies FetchComponent to each part of path between
// separators.
func FetchComponents(path, separators string) string {
	var mapped strings.Builder
	for {
		end := strings.IndexAny(path, separators)
		if end < 0 {
			mapped.WriteString(FetchComponent(path))
			return mapped.String()
		}
		mapped.WriteString(FetchComponent(path[:end]))
		mapped.WriteByte(path[end])
		path = path[end+1:]
	}
}

func FetchComponentDigest(name string) string {
	digest := sha256.Sum256([]byte(name))
	return FetchDigestPrefix + hex.EncodeToString(digest[:])
}

func localFetchPath(kind FetchedKind, source, temp, session string) (string, error) {
	sessionComponents := archivePathComponents(session)
	if len(sessionComponents) != 1 || sessionComponents[0].kind != archiveComponentNormal {
		return "", fmt.Errorf("session id %s cannot name a directory", archiveDebugString(session))
	}
	local := filepath.Join(temp, "mjolnir", session)
	named := false
	for _, component := range archivePathComponents(source) {
		if component.kind == archiveComponentNormal {
			local = filepath.Join(local, component.text)
			named = true
		}
	}
	if !named {
		return "", errors.New("the target answered no path for the fetch")
	}
	if kind == FetchedKindDirectory {
		local += ".zip"
	}
	return local, nil
}

// FetchSessionPath reads a file, zips a directory, or lists either, when it
// lies inside one of roots or of the temporary directories temp.
//
// Containment is checked after symlinks are resolved, so neither a `..` nor
// a link can reach the rest of the filesystem. The path is then opened below
// its root through directory handles, so a link that a session process plants
// there after the check is not followed either. The first of roots is the
// session's workspace; see sharedDirectories for links in the names of roots
// and temp. One that does not exist is skipped: nothing can lie inside it.
// Inside a directory, symlinks are stored or listed as links and never
// followed. A refusal is a SessionExportError refusal; any other failure is a
// SessionExportError failure. It takes ownership of payload, closing it on
// failure.
func FetchSessionPath(path string, roots, temp []string, mode FetchMode, payload *os.File) (*FetchedPath, error) {
	fetched, err := fetchSessionPath(path, roots, temp, mode, payload)
	if err != nil {
		// The payload file was handed over; a failed fetch releases it, as
		// Rust drops it.
		payload.Close() //nolint:errcheck // already failing; the earlier error is reported
	}
	return fetched, err
}

// fetchTarget is a shared path that is held open, so what is read is what was
// checked, whatever a session process does to the path meanwhile.
type fetchTarget struct {
	// path is the path after symlinks were resolved.
	path string
	// dir is the directory at path or, when path is not a directory, the one
	// that holds it as name.
	dir  *os.Root
	name string
	info fs.FileInfo
}

func (t *fetchTarget) close() {
	t.dir.Close() //nolint:errcheck // read-only directory handle
}

// display is path as text.
func (t *fetchTarget) display() string { return strings.ToValidUTF8(t.path, "�") }

// errFetchLink reports a link in a path that must be opened without one.
var errFetchLink = errors.New("the path goes through a symbolic link")

// openBelow opens path, which lies in root. Both have their links resolved.
//
// The root is whatever directory its name leads to when it is opened here, so
// a process that can replace it can redirect the read. sharedDirectories picks
// one that is not inside another shared directory where it can. Nothing below
// the root is read through a link. Each name is opened
// from the directory before it, and one that is a link by now was planted
// after path was resolved.
func openBelow(root, path string) (_ *fetchTarget, err error) {
	relative, err := filepath.Rel(root, path)
	if err != nil {
		return nil, err
	}
	// With a separator at its end, the name of a FIFO is refused instead of
	// waiting for a writer.
	if !os.IsPathSeparator(root[len(root)-1]) {
		root += string(filepath.Separator)
	}
	dir, err := os.OpenRoot(root)
	if err != nil {
		return nil, err
	}
	target := &fetchTarget{path: path, dir: dir}
	defer func() {
		if err != nil {
			target.close()
		}
	}()
	if relative == "." {
		target.name = relative
		target.info, err = dir.Stat(relative)
		return target, err
	}
	names := strings.Split(relative, string(filepath.Separator))
	for index, name := range names {
		info, err := target.dir.Lstat(name)
		if err != nil {
			return nil, err
		}
		if core.ModeIsLink(info.Mode()) {
			return nil, errFetchLink
		}
		target.name, target.info = name, info
		if index == len(names)-1 && !info.IsDir() {
			break
		}
		next, err := core.OpenCheckedDirectory(target.dir, name, info)
		if err != nil {
			return nil, err
		}
		target.close()
		target.dir = next
	}
	return target, nil
}

// openRegularFile opens the regular file name in dir that info, from an
// earlier Lstat, describes. It refuses any other object that took the file's
// place since. A FIFO is opened without waiting for its writer.
func openRegularFile(dir *os.Root, name string, info fs.FileInfo) (*os.File, fs.FileInfo, error) {
	file, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, nil, err
	}
	opened, err := file.Stat()
	if err == nil && !os.SameFile(info, opened) {
		err = fmt.Errorf("%s was replaced while it was opened", strings.ToValidUTF8(name, "�"))
	}
	if err != nil {
		file.Close() //nolint:errcheck // read-only handle
		return nil, nil, err
	}
	return file, opened, nil
}

// sharedDirectory is a directory that a session shares, with its links
// resolved. A read opens base by its name, and from there on, through path,
// it follows no link.
type sharedDirectory struct{ base, path string }

// temporaryDirectory is a shared temporary directory and the directories that
// resolving its name looks a name up in.
type temporaryDirectory struct {
	sharedDirectory
	lookups []string
}

// inside reports whether a process that can write in other can replace a part
// of the directory's name with a link.
func (d temporaryDirectory) inside(other sharedDirectory) bool {
	return slices.ContainsFunc(d.lookups, func(directory string) bool { return archivePathStartsWith(directory, other.path) })
}

// sharedDirectories resolves the directories that roots and temp name. It
// leaves out those that do not exist. A process in the session can replace a
// directory that is inside another shared one, so a link there is not followed:
//
//   - The first of roots is the session's workspace. The user chose its name,
//     which may be a link wherever it is.
//   - Another of roots that is a report root is opened from the directory that
//     holds it. Mjolnir makes the names below that, and never as links.
//   - One of temp whose name leads through another shared directory is left out.
//     That directory covers it, unless a link there leads out.
func sharedDirectories(roots, temp []string) ([]sharedDirectory, error) {
	var shared []sharedDirectory
	for index, root := range roots {
		anchor, names := root, []string(nil)
		if index > 0 {
			anchor, names = core.SubagentReportRootAnchor(root)
		}
		base, err := core.Canonicalize(anchor)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", anchor, err)
		}
		shared = append(shared, sharedDirectory{base, filepath.Join(append([]string{base}, names...)...)})
	}
	var temporary []temporaryDirectory
	for _, directory := range temp {
		resolved, err := core.Canonicalize(directory)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		var lookups []string
		if err == nil {
			lookups, err = lookupDirectories(directory)
		}
		if err != nil {
			return nil, fmt.Errorf("resolve %s: %w", directory, err)
		}
		found := temporaryDirectory{sharedDirectory{resolved, resolved}, lookups}
		// A name such as `t/sub/..` leads through the directory itself, where
		// `sub` can be replaced.
		if !found.inside(found.sharedDirectory) {
			temporary = append(temporary, found)
		}
	}
	// The outermost temporary directories are settled first. One that is left
	// out must not cover another by where its link leads.
	for {
		temporary = slices.DeleteFunc(temporary, func(directory temporaryDirectory) bool {
			return slices.ContainsFunc(shared, directory.inside)
		})
		var outermost []sharedDirectory
		var rest []temporaryDirectory
		for index, directory := range temporary {
			covered := false
			for other := range temporary {
				covered = covered || other != index && directory.inside(temporary[other].sharedDirectory)
			}
			if covered {
				rest = append(rest, directory)
			} else {
				outermost = append(outermost, directory.sharedDirectory)
			}
		}
		// Directories that all lead through each other do so by links, and none
		// of them is shared.
		if len(outermost) == 0 {
			return shared, nil
		}
		shared, temporary = append(shared, outermost...), rest
	}
}

// lookupDirectories returns each directory, resolved, that resolving path looks
// a name up in, those on the way of a link included. It does not say where path
// leads: core.Canonicalize does, and it must have resolved path before.
func lookupDirectories(path string) ([]string, error) {
	absolute, err := core.AbsolutePath(path)
	if err != nil {
		return nil, err
	}
	volume := filepath.VolumeName(absolute)
	prefix := volume + string(filepath.Separator)
	var lookups []string
	for _, name := range strings.FieldsFunc(absolute[len(volume):], func(r rune) bool { return r < utf8.RuneSelf && os.IsPathSeparator(uint8(r)) }) {
		directory, err := core.Canonicalize(prefix)
		if err != nil {
			return nil, err
		}
		// Joined as written: cleaning would drop a link before a `..`.
		prefix = core.Join(prefix, name)
		if name == "." || name == ".." {
			continue
		}
		lookups = append(lookups, directory)
		named := core.Join(directory, name)
		info, err := os.Lstat(named)
		if err != nil {
			return nil, err
		}
		if !core.ModeIsLink(info.Mode()) {
			continue
		}
		// This fails for a chain of links that does not end. A volume mounted on
		// a folder resolves to itself.
		resolved, err := core.Canonicalize(named)
		if err != nil {
			return nil, err
		}
		if core.PathEqual(resolved, named) {
			continue
		}
		target, err := os.Readlink(named)
		if err != nil && info.Mode()&fs.ModeSymlink == 0 {
			// A Windows reparse point with no target to read is no link.
			continue
		}
		if err != nil {
			return nil, err
		}
		if !filepath.IsAbs(target) {
			target = core.Join(directory, target)
		}
		through, err := lookupDirectories(target)
		if err != nil {
			return nil, err
		}
		lookups = append(lookups, through...)
	}
	return lookups, nil
}

// openFetchPath resolves path after symlinks and opens it only inside one of
// roots or temp. With keep, path must also be in a keep directory without going
// through a link.
func openFetchPath(path string, roots, temp []string, keep bool) (*fetchTarget, error) {
	// The temporary directory is usually `/tmp` itself; a refusal names each
	// directory once.
	seen := map[string]struct{}{}
	repeated := func(root string) bool {
		key := archivePathKey(root)
		_, duplicate := seen[key]
		seen[key] = struct{}{}
		return duplicate
	}
	roots = slices.DeleteFunc(slices.Clone(roots), repeated)
	temp = slices.DeleteFunc(slices.Clone(temp), repeated)
	shared, err := sharedDirectories(roots, temp)
	if err != nil {
		return nil, SessionExportErrorFailed{err}
	}
	resolved, err := core.Canonicalize(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil, SessionExportErrorRefused(fmt.Sprintf("%s does not exist on the session's target", path))
	}
	if err != nil {
		return nil, SessionExportErrorFailed{fmt.Errorf("resolve %s: %w", path, err)}
	}
	within := slices.IndexFunc(shared, func(directory sharedDirectory) bool { return archivePathStartsWith(resolved, directory.path) })
	if within < 0 {
		return nil, SessionExportErrorRefused(fmt.Sprintf("%s is outside the directories a session shares: %s",
			path, strings.Join(slices.Concat(roots, temp), ", ")))
	}
	opened := resolved
	linked := SessionExportErrorRefused(fmt.Sprintf("%s goes through a symbolic link, not a keep directory", strings.ToValidUTF8(path, "�")))
	if keep {
		if opened, err = keepPath(path); err != nil {
			return nil, err
		}
		// Only a link leads from a keep directory to another root.
		if !archivePathStartsWith(opened, shared[within].path) {
			return nil, linked
		}
	}
	if err := core.ReachTestHook("fetch_path_resolved"); err != nil {
		return nil, SessionExportErrorFailed{err}
	}
	target, err := openBelow(shared[within].base, opened)
	if keep && errors.Is(err, errFetchLink) {
		return nil, linked
	}
	if err != nil {
		return nil, SessionExportErrorFailed{fmt.Errorf("open %s: %w", strings.ToValidUTF8(resolved, "�"), err)}
	}
	target.path = resolved
	return target, nil
}

// keepPath is path with the links above its first `.mj/keep` resolved, and
// refuses a path that has none. Links above `.mj` lead to the same keep
// directory. A link from `.mj` down stays in the result, for openBelow to
// refuse: Suspend deletes such a link and not what it leads to, so its
// contents are not a preview of what is lost.
func keepPath(path string) (string, error) {
	outside := SessionExportErrorRefused(fmt.Sprintf("%s is not in a .mj/keep directory", strings.ToValidUTF8(path, "�")))
	// Cleaning would undo a link that a `..` follows.
	if slices.Contains(core.PathComponents(path), "..") {
		return "", outside
	}
	absolute, err := filepath.Abs(path)
	if err != nil {
		return "", SessionExportErrorFailed{fmt.Errorf("resolve %s: %w", path, err)}
	}
	same := func(a, b string) bool {
		return a == b || runtime.GOOS == "windows" && strings.EqualFold(a, b)
	}
	checkout := ""
	for at := absolute; filepath.Dir(at) != at; at = filepath.Dir(at) {
		if parent := filepath.Dir(at); same(filepath.Base(at), "keep") && same(filepath.Base(parent), ".mj") {
			checkout = filepath.Dir(parent)
		}
	}
	if checkout == "" {
		return "", outside
	}
	within, err := filepath.Rel(checkout, absolute)
	if err != nil {
		return "", SessionExportErrorFailed{fmt.Errorf("resolve %s: %w", path, err)}
	}
	canonical, err := core.Canonicalize(checkout)
	if err != nil {
		return "", SessionExportErrorFailed{fmt.Errorf("resolve %s: %w", checkout, err)}
	}
	return filepath.Join(canonical, within), nil
}

func fetchSessionPath(path string, roots, temp []string, mode FetchMode, payload *os.File) (*FetchedPath, error) {
	target, err := openFetchPath(path, roots, temp, mode.Keep)
	if err != nil {
		return nil, err
	}
	defer target.close()
	display := target.display()
	var kind FetchedKind
	switch {
	case mode.List:
		if err := listPath(target, mode, payload); err != nil {
			return nil, err
		}
		kind = FetchedKindListing
	case target.info.Mode().IsRegular():
		file, _, err := openRegularFile(target.dir, target.name, target.info)
		if err != nil {
			return nil, SessionExportErrorFailed{fmt.Errorf("open %s: %w", display, err)}
		}
		_, err = io.Copy(payload, file)
		file.Close() //nolint:errcheck // read-only handle
		if err != nil {
			return nil, SessionExportErrorFailed{fmt.Errorf("read %s: %w", display, err)}
		}
		kind = FetchedKindFile
	case target.info.IsDir():
		if err := zipDirectory(target.dir, target.path, payload); err != nil {
			return nil, err
		}
		kind = FetchedKindDirectory
	default:
		return nil, SessionExportErrorRefused(fmt.Sprintf("%s is neither a regular file nor a directory", display))
	}
	fetched, err := FetchedPathFromFile(kind, target.path, payload)
	if err != nil {
		return nil, SessionExportErrorFailed{err}
	}
	return fetched, nil
}

// Per-call caps for ReadSessionLines, matching read_file's page size: at
// most 800 lines and 46,080 bytes of content in one call.
const (
	ReadLinesMaxLines = 800
	ReadLinesMaxBytes = 46_080
)

// ReadLinesResult is the bounded text slice ReadSessionLines returns.
// StartLine and EndLine are the first and last lines with returned bytes;
// when no bytes are returned StartLine is the requested start line and
// EndLine is one before it. When Truncated, NextStartLine and
// NextByteOffset continue the requested range with no gap or overlap:
// call again with start_line=NextStartLine and byte_offset=NextByteOffset
// and the same end_line.
type ReadLinesResult struct {
	Path string `json:"path"`
	// EncodedPath is the exact path when Path cannot hold it.
	EncodedPath    string  `json:"encoded_path,omitempty"`
	TotalLines     uint64  `json:"total_lines"`
	StartLine      uint64  `json:"start_line"`
	EndLine        uint64  `json:"end_line"`
	Content        string  `json:"content"`
	Truncated      bool    `json:"truncated"`
	NextStartLine  *uint64 `json:"next_start_line,omitempty"`
	NextByteOffset *uint64 `json:"next_byte_offset,omitempty"`
}

// ReadSessionLines streams one text file inside roots (or temp) once and
// returns the requested line range, sliced here so only the slice crosses
// to the caller. Lines are 1-based and inclusive; a nil startLine means 1
// and a nil endLine means the end of the file. ByteOffset bytes are
// skipped from the start of the start line, for continuing a
// byte-truncated read. Memory stays bounded by the caps while every line
// is counted for TotalLines. A refusal is a SessionExportErrorRefused; any
// other failure is a SessionExportErrorFailed.
func ReadSessionLines(path string, roots, temp []string, startLine, endLine *uint64, byteOffset uint64) (ReadLinesResult, error) {
	start := uint64(1)
	if startLine != nil {
		start = *startLine
	}
	if start == 0 {
		return ReadLinesResult{}, SessionExportErrorRefused("start_line is 1-based; it must be at least 1")
	}
	end := ^uint64(0)
	if endLine != nil {
		end = *endLine
		if end < start {
			return ReadLinesResult{}, SessionExportErrorRefused(fmt.Sprintf("end_line %d is before start_line %d", end, start))
		}
	}
	target, err := openFetchPath(path, roots, temp, false)
	if err != nil {
		return ReadLinesResult{}, err
	}
	defer target.close()
	display := target.display()
	if target.info.IsDir() {
		return ReadLinesResult{}, SessionExportErrorRefused(fmt.Sprintf("%s is a directory; use fetch with ls=true to list it, or fetch to copy it", display))
	}
	if !target.info.Mode().IsRegular() {
		return ReadLinesResult{}, SessionExportErrorRefused(fmt.Sprintf("%s is neither a regular file nor a directory", display))
	}
	file, _, err := openRegularFile(target.dir, target.name, target.info)
	if err != nil {
		return ReadLinesResult{}, SessionExportErrorFailed{fmt.Errorf("open %s: %w", display, err)}
	}
	defer func() { _ = file.Close() }()

	var content []byte
	var (
		completedLines uint64
		lineNum        uint64 = 1
		offsetInLine   uint64
		lineHasBytes   bool
		startLineBytes uint64
		returnedLines  uint64
		lineCounted    bool
		firstReturned  uint64
		lastReturned   uint64
		lastLineBytes  uint64
		cutLine        uint64
		cutOffset      uint64
		cutSet         bool
		text           utf8Stream
	)
	binary := SessionExportErrorRefused(fmt.Sprintf("%s is a binary file; use fetch to copy it", display))
	reader := bufio.NewReaderSize(file, 32*1024)
	for {
		segment, readErr := reader.ReadSlice('\n')
		lineComplete := false
		if len(segment) > 0 {
			// The whole file is streamed anyway, so it is text only when
			// all of it has no NUL and is valid UTF-8, whatever page the
			// caller asked for.
			if bytes.IndexByte(segment, 0) >= 0 {
				return ReadLinesResult{}, binary
			}
			if !text.feed(segment) {
				return ReadLinesResult{}, binary
			}
			skip := uint64(0)
			if lineNum == start && offsetInLine < byteOffset {
				skip = min(byteOffset-offsetInLine, uint64(len(segment)))
			}
			wanted := segment[skip:]
			wantedStart := offsetInLine + skip
			if len(wanted) > 0 && lineNum >= start && lineNum <= end && !cutSet {
				switch {
				case !lineCounted && returnedLines >= ReadLinesMaxLines:
					cutLine, cutOffset, cutSet = lineNum, wantedStart, true
				default:
					take := min(uint64(len(wanted)), ReadLinesMaxBytes-uint64(len(content)))
					if take > 0 {
						content = append(content, wanted[:take]...)
						if !lineCounted {
							lineCounted = true
							returnedLines++
							if firstReturned == 0 {
								firstReturned = lineNum
							}
						}
						if lineNum == lastReturned {
							lastLineBytes += take
						} else {
							lastReturned, lastLineBytes = lineNum, take
						}
					}
					if uint64(len(wanted)) > take {
						cutLine, cutOffset, cutSet = lineNum, wantedStart+take, true
					}
				}
			}
			offsetInLine += uint64(len(segment))
			lineHasBytes = true
			lineComplete = !errors.Is(readErr, bufio.ErrBufferFull) && segment[len(segment)-1] == '\n'
		}
		if lineComplete {
			if lineNum == start {
				startLineBytes = offsetInLine
			}
			completedLines++
			lineNum++
			offsetInLine = 0
			lineHasBytes = false
			lineCounted = false
		}
		if readErr != nil && !errors.Is(readErr, bufio.ErrBufferFull) {
			if !errors.Is(readErr, io.EOF) {
				return ReadLinesResult{}, SessionExportErrorFailed{fmt.Errorf("read %s: %w", display, readErr)}
			}
			break
		}
	}
	if text.carried > 0 {
		// The file ends inside a UTF-8 character.
		return ReadLinesResult{}, binary
	}
	totalLines := completedLines
	if lineHasBytes {
		totalLines++
		if lineNum == start {
			startLineBytes = offsetInLine
		}
	}
	if start > max(totalLines, 1) {
		return ReadLinesResult{}, SessionExportErrorRefused(fmt.Sprintf("start_line %d is past the end of the file (total_lines=%d)", start, totalLines))
	}
	if byteOffset > startLineBytes {
		return ReadLinesResult{}, SessionExportErrorRefused(fmt.Sprintf("byte_offset %d is past the end of line %d, which has %d bytes", byteOffset, start, startLineBytes))
	}
	if cutSet {
		if complete := completeRunes(content); complete < len(content) {
			trimmed := uint64(len(content) - complete)
			content = content[:complete]
			cutOffset -= trimmed
			lastLineBytes -= trimmed
			if lastLineBytes == 0 {
				// The trimmed line contributed only the incomplete
				// rune; the previous returned line is now the last.
				lastReturned--
				if lastReturned < firstReturned {
					firstReturned, lastReturned = 0, 0
				}
			}
		}
	}
	if byteOffset > 0 && len(content) > 0 && !utf8.RuneStart(content[0]) {
		return ReadLinesResult{}, SessionExportErrorRefused(fmt.Sprintf("byte_offset %d falls inside a UTF-8 character of line %d", byteOffset, start))
	}
	result := ReadLinesResult{
		Path:        display,
		EncodedPath: core.EncodedPathOf(target.path),
		TotalLines:  totalLines,
		StartLine:   start,
		EndLine:     start - 1,
		Content:     string(content),
		Truncated:   cutSet,
	}
	if len(content) > 0 {
		result.StartLine = firstReturned
		result.EndLine = lastReturned
	}
	if cutSet {
		nextStart, nextOffset := cutLine, cutOffset
		result.NextStartLine = &nextStart
		result.NextByteOffset = &nextOffset
	}
	return result, nil
}

// utf8Stream checks that a stream fed in segments is valid UTF-8 without
// copying the segments: only the one to three bytes of a character split
// between two segments are carried.
type utf8Stream struct {
	carry   [utf8.UTFMax]byte
	carried int
}

// feed reports whether segment continues the stream as valid UTF-8.
func (u *utf8Stream) feed(segment []byte) bool {
	if u.carried > 0 {
		var head [utf8.UTFMax]byte
		n := copy(head[:], u.carry[:u.carried])
		n += copy(head[n:], segment)
		if !utf8.FullRune(head[:n]) {
			// The segment ended before the character did.
			u.carry, u.carried = head, n
			return true
		}
		r, size := utf8.DecodeRune(head[:n])
		if r == utf8.RuneError && size == 1 {
			return false
		}
		segment = segment[size-u.carried:]
		u.carried = 0
	}
	complete := completeRunes(segment)
	if !utf8.Valid(segment[:complete]) {
		return false
	}
	u.carried = copy(u.carry[:], segment[complete:])
	return true
}

// completeRunes is the length of content without a trailing UTF-8
// character that the end cuts in half. Invalid bytes count as complete, so
// a later utf8.Valid still sees them.
func completeRunes(content []byte) int {
	for back := 1; back <= utf8.UTFMax && back <= len(content); back++ {
		if start := len(content) - back; utf8.RuneStart(content[start]) {
			if utf8.FullRune(content[start:]) {
				return len(content)
			}
			return start
		}
	}
	return len(content)
}

// listPath writes a SessionListing of target as JSON.
func listPath(target *fetchTarget, mode FetchMode, writer io.Writer) error {
	path, display := target.path, target.display()
	listing := wiretypes.SessionListing{Path: display}
	infos := []fs.FileInfo{target.info}
	total := uint64(1)
	if !target.info.IsDir() {
		infos = fetchPage(mode, infos)
	} else {
		var err error
		if infos, total, err = listDirectory(target.dir, mode); err != nil {
			return SessionExportErrorFailed{fmt.Errorf("list %s: %w", display, err)}
		}
	}
	if mode.paged() {
		listing.Total = &total
	}
	for _, item := range infos {
		entryPath, name := path, display
		if target.info.IsDir() {
			entryPath = filepath.Join(path, item.Name())
			name = strings.ToValidUTF8(item.Name(), "�")
		} else if components := archivePathComponents(path); len(components) > 0 &&
			components[len(components)-1].kind == archiveComponentNormal {
			name = strings.ToValidUTF8(components[len(components)-1].text, "�")
		}
		entry, err := listedEntry(target.dir, name, item)
		if errors.Is(err, fs.ErrNotExist) { // A symlink vanished before Readlink.
			continue
		}
		if err != nil {
			return SessionExportErrorFailed{err}
		}
		entry.EncodedPath = core.EncodedPathOf(entryPath)
		listing.Entries = append(listing.Entries, entry)
	}
	encoded, err := fetchMarshal(listing)
	if err == nil {
		_, err = writer.Write(encoded)
	}
	if err != nil {
		return SessionExportErrorFailed{fmt.Errorf("encode the listing: %w", err)}
	}
	return nil
}

// directoryNames is the names in dir, in name order.
func directoryNames(dir *os.Root) ([]string, error) {
	directory, err := dir.Open(".")
	if err != nil {
		return nil, err
	}
	defer directory.Close() //nolint:errcheck // read-only directory handle
	names, err := directory.Readdirnames(-1)
	slices.Sort(names)
	return names, err
}

// listDirectory is the entries of dir that mode asks for, and how many there
// are in all. Every entry is inspected through dir's handle.
func listDirectory(dir *os.Root, mode FetchMode) ([]fs.FileInfo, uint64, error) {
	if mode.Sort == nil && runtime.GOOS != "windows" {
		// The name order is final, so inspect only this page.
		names, err := directoryNames(dir)
		if err != nil {
			return nil, 0, err
		}
		var infos []fs.FileInfo
		for _, name := range fetchPage(mode, names) {
			info, err := dir.Lstat(name)
			if errors.Is(err, fs.ErrNotExist) {
				continue
			}
			if err != nil {
				return nil, 0, err
			}
			infos = append(infos, info)
		}
		return infos, uint64(len(names)), nil
	}
	// Windows reads a directory's names and what they are at once. Lstat there
	// fails for a file that another process has locked.
	directory, err := dir.Open(".")
	if err != nil {
		return nil, 0, err
	}
	defer directory.Close() //nolint:errcheck // read-only directory handle
	infos, err := directory.Readdir(-1)
	if err != nil {
		return nil, 0, err
	}
	slices.SortFunc(infos, func(a, b fs.FileInfo) int {
		if mode.Sort != nil {
			// The wire timestamps lose subseconds.
			if order := b.ModTime().Compare(a.ModTime()); order != 0 {
				return order
			}
		}
		return strings.Compare(a.Name(), b.Name())
	})
	return fetchPage(mode, infos), uint64(len(infos)), nil
}

func listedEntry(dir *os.Root, name string, info fs.FileInfo) (wiretypes.ListedEntry, error) {
	entry := wiretypes.ListedEntry{Name: name, Size: uint64(info.Size())}
	switch mode := info.Mode(); {
	case mode&fs.ModeSymlink != 0:
		target, err := dir.Readlink(info.Name())
		if err != nil {
			return wiretypes.ListedEntry{}, fmt.Errorf("read link %s: %w", filepath.Join(dir.Name(), info.Name()), err)
		}
		// Unix's lstat gives a link's size as its target's length; Windows
		// gives 0, so the size is taken from the target itself.
		entry.Size = uint64(len(target))
		target = strings.ToValidUTF8(target, "�")
		entry.Kind, entry.Target = wiretypes.ListedKindSymlink, &target
	case mode.IsDir():
		entry.Kind = wiretypes.ListedKindDirectory
	case mode.IsRegular():
		entry.Kind = wiretypes.ListedKindFile
	default:
		entry.Kind = wiretypes.ListedKindOther
	}
	// RFC 3339 in UTC to the second, as chrono's
	// to_rfc3339_opts(SecondsFormat::Secs, true) writes it.
	modified := info.ModTime().UTC().Format("2006-01-02T15:04:05Z")
	entry.Modified = &modified
	return entry, nil
}

// zipDirectory archives dir, whose path is path, so that it unpacks into one
// directory of the same name.
func zipDirectory(dir *os.Root, path string, output io.Writer) error {
	name := "root"
	if components := archivePathComponents(path); len(components) > 0 &&
		components[len(components)-1].kind == archiveComponentNormal {
		name = components[len(components)-1].text
	}
	writer := zip.NewWriter(output)
	err := zipEntries(writer, dir, path, strings.ToValidUTF8(name, "�"))
	if err == nil {
		err = writer.Close()
	}
	if err != nil {
		return SessionExportErrorFailed{fmt.Errorf("archive %s: %w", path, err)}
	}
	return nil
}

// zipEntries archives dir as zipName and then everything below it, in name
// order. Zip names use `/` whatever the target's separator is.
func zipEntries(writer *zip.Writer, dir *os.Root, path, zipName string) error {
	if _, err := writer.CreateHeader(archiveFileHeader(zipName+"/", zip.Store, fs.ModeDir|0o755)); err != nil {
		return err
	}
	names, err := directoryNames(dir)
	if err != nil {
		return fmt.Errorf("list %s: %w", path, err)
	}
	for _, name := range names {
		if err := zipEntry(writer, dir, name, filepath.Join(path, name), zipName+"/"+strings.ToValidUTF8(name, "�")); err != nil {
			return err
		}
	}
	return nil
}

func zipEntry(writer *zip.Writer, dir *os.Root, name, path, zipName string) error {
	// Archiving the entries before this one can have taken minutes.
	info, err := dir.Lstat(name)
	if err != nil {
		return fmt.Errorf("inspect %s: %w", path, err)
	}
	switch mode := info.Mode(); {
	case mode&fs.ModeSymlink != 0:
		target, err := dir.Readlink(name)
		if err != nil {
			return fmt.Errorf("read link %s: %w", path, err)
		}
		link, err := writer.CreateHeader(archiveFileHeader(zipName, zip.Store, fs.ModeSymlink|0o777))
		if err != nil {
			return err
		}
		_, err = io.WriteString(link, strings.ToValidUTF8(target, "�"))
		return err
	case mode.IsDir():
		child, err := core.OpenCheckedDirectory(dir, name, info)
		if err != nil {
			return fmt.Errorf("open %s: %w", path, err)
		}
		defer child.Close() //nolint:errcheck // read-only directory handle
		return zipEntries(writer, child, path, zipName)
	case mode.IsRegular():
		file, info, err := openRegularFile(dir, name, info)
		if err != nil {
			return fmt.Errorf("open %s: %w", path, err)
		}
		defer file.Close() //nolint:errcheck // read-only handle
		permissions := fs.FileMode(0o644)
		if runtime.GOOS != "windows" {
			permissions = info.Mode().Perm()
		}
		// archive/zip switches to ZIP64 by itself, which also covers a
		// file that grows past 4 GiB while it is read.
		content, err := writer.CreateHeader(archiveFileHeader(zipName, zip.Deflate, permissions))
		if err != nil {
			return err
		}
		if _, err := io.Copy(content, file); err != nil {
			return fmt.Errorf("read %s: %w", path, err)
		}
	}
	// Sockets, FIFOs and devices have no content to archive.
	return nil
}

// fetchMarshal encodes v as serde_json writes it: compact, without escaping
// HTML characters.
func fetchMarshal(v any) ([]byte, error) {
	var buffer bytes.Buffer
	encoder := json.NewEncoder(&buffer)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(buffer.Bytes(), []byte("\n")), nil
}

// fetchDecodeRequired decodes data into v, a pointer to a struct type without
// its own UnmarshalJSON, after checking that data is an object holding every
// required member, as serde requires fields that have no default.
func fetchDecodeRequired(data []byte, v any, required ...string) error {
	var members map[string]json.RawMessage
	if err := json.Unmarshal(data, &members); err != nil {
		return err
	}
	for _, name := range required {
		if _, ok := members[name]; !ok {
			return fmt.Errorf("missing field `%s`", name)
		}
	}
	return json.Unmarshal(data, v)
}
