// Port of mj-checkpoint/src/archive/git/operation.rs.
//
// Capture and restore of an unfinished Git operation in an independent
// clone.
//
// A clone stopped in a merge, cherry-pick, revert, rebase or bisect keeps the
// operation in three places: unmerged index entries, the working-tree files
// of the unmerged paths, and state files in the Git directory. A patch can
// carry none of them, so the operation travels beside the snapshot's patches
// and is written back after the rest of the clone is restored.

package checkpoint

import (
	"archive/tar"
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// stateFiles are the Git-directory files an unfinished operation keeps. Each
// is found with `git rev-parse --git-path`, which knows which ones belong to
// the worktree and which to the repository. The names are those Git's
// merge, sequencer, am, bisect and rerere code write.
var stateFiles = [20]string{
	"AUTO_MERGE",
	"BISECT_ANCESTORS_OK",
	"BISECT_EXPECTED_REV",
	"BISECT_FIRST_PARENT",
	"BISECT_HEAD",
	"BISECT_LOG",
	"BISECT_NAMES",
	"BISECT_RUN",
	"BISECT_START",
	"BISECT_TERMS",
	"CHERRY_PICK_HEAD",
	"MERGE_AUTOSTASH",
	"MERGE_HEAD",
	"MERGE_MODE",
	"MERGE_MSG",
	"MERGE_RR",
	"ORIG_HEAD",
	"REBASE_HEAD",
	"REVERT_HEAD",
	"SQUASH_MSG",
}

// stateDirectories are the Git-directory directories an unfinished operation
// keeps, copied whole.
var stateDirectories = [4]string{"rebase-apply", "rebase-merge", "rr-cache", "sequencer"}

// inProgressMarkers are the state entries whose presence means an operation
// is in progress. The others, such as `ORIG_HEAD` and `rr-cache`, outlive
// the operation that wrote them, so they are kept only alongside one.
var inProgressMarkers = [9]string{
	"BISECT_START",
	"CHERRY_PICK_HEAD",
	"MERGE_HEAD",
	"REBASE_HEAD",
	"REVERT_HEAD",
	"SQUASH_MSG",
	"rebase-apply",
	"rebase-merge",
	"sequencer",
}

// operationRefNamespaces are ref namespaces only an operation in progress
// writes: bisect's good and bad marks, and the labels of
// `git rebase --rebase-merges`.
var operationRefNamespaces = [2]string{"refs/bisect/", "refs/rewritten/"}

// todoLists are todo lists, whose instructions may name commits by
// abbreviated ids.
var todoLists = [4]string{
	"rebase-merge/done",
	"rebase-merge/git-rebase-todo",
	"rebase-merge/git-rebase-todo.backup",
	"sequencer/todo",
}

// rerereCache is the state directory that holds file contents rather than
// object names.
const rerereCache = "rr-cache"

// collectedOperation is an unfinished operation read from a clone, ready to
// archive.
type collectedOperation[B repositoryPayloadBody] struct {
	metadata core.SavedGitOperation
	payloads GitOperationPayloadsOf[B]
	// commits, tags and contents are the objects the operation names, by
	// type, for the temporary refs that put them in the committed bundle.
	// contents holds (type, object) pairs of trees and blobs.
	commits  []string
	tags     []string
	contents [][2]string
}

// unmergedPaths are the unmerged paths, each once, in index order. The
// staged and unstaged patches leave them out.
func (o *collectedOperation[B]) unmergedPaths() []string {
	return uniquePaths(o.metadata.Unmerged)
}

// carriesTags reports whether a carried object is an annotated tag, which a
// bundle must hold even when the commit it names is already on the base.
func (o *collectedOperation[B]) carriesTags() bool {
	return len(o.tags) > 0
}

// carryObjects points temporary refs below `prefix` at the objects the
// operation names, so the committed bundle carries them, and adds each ref
// to `refs` as soon as it exists so the caller removes it on every path.
//
// A bundle can only carry what refs reach. Commits become parents of one
// wrapper commit, whose tree holds the trees and blobs (an `AUTO_MERGE`
// tree, the stages of a conflict); annotated tags each get a ref.
func (o *collectedOperation[B]) carryObjects(runner GitCommandRunner, repository string, prefix string, refs *[]string) error {
	for index, tag := range o.tags {
		name := fmt.Sprintf("%s/tag/%08d", prefix, index)
		if _, err := gitBytes(runner, repository, []string{"update-ref", name, tag}, nil,
			"preserve a Git operation tag for the checkpoint bundle"); err != nil {
			return err
		}
		*refs = append(*refs, name)
	}
	if len(o.commits) == 0 && len(o.contents) == 0 {
		return nil
	}
	var listing strings.Builder
	for index, content := range o.contents {
		kind, object := content[0], content[1]
		mode := "100644"
		if kind == "tree" {
			mode = "040000"
		}
		fmt.Fprintf(&listing, "%s %s %s\t%08d\n", mode, kind, object, index)
	}
	treeOutput, err := gitBytes(runner, repository, []string{"mktree"}, []byte(listing.String()),
		"record the Git operation's trees and blobs")
	if err != nil {
		return err
	}
	tree, err := trimOutput(treeOutput, "decode the Git operation tree id")
	if err != nil {
		return err
	}
	// The commit goes through standard input: a long rebase names more
	// commits than fit as `git commit-tree` arguments on Windows (#2296).
	// The fixed identity needs none configured in the clone, and keeps the
	// wrapper the same for the same operation.
	var commit strings.Builder
	fmt.Fprintf(&commit, "tree %s\n", tree)
	for _, parent := range o.commits {
		fmt.Fprintf(&commit, "parent %s\n", parent)
	}
	const identity = "Mjolnir <mjolnir@localhost> 0 +0000"
	fmt.Fprintf(&commit, "author %s\ncommitter %s\n\n", identity, identity)
	commit.WriteString("Mjolnir checkpoint: objects of an unfinished Git operation\n")
	wrapperOutput, err := gitBytes(runner, repository, []string{"hash-object", "-t", "commit", "-w", "--stdin"},
		[]byte(commit.String()), "record the Git operation's commits")
	if err != nil {
		return err
	}
	wrapper, err := trimOutput(wrapperOutput, "decode the Git operation commit id")
	if err != nil {
		return err
	}
	name := prefix + "/objects"
	if _, err := gitBytes(runner, repository, []string{"update-ref", name, wrapper}, nil,
		"preserve the Git operation's objects for the checkpoint bundle"); err != nil {
		return err
	}
	*refs = append(*refs, name)
	return nil
}

func uniquePaths(entries []core.SavedUnmergedEntry) []string {
	var paths []string
	for _, entry := range entries {
		if len(paths) == 0 || paths[len(paths)-1] != entry.Path {
			paths = append(paths, entry.Path)
		}
	}
	return paths
}

// unmergedEntries lists the unmerged entries of repository's index, or of the
// index env names, by path and then stage.
func unmergedEntries(runner GitCommandRunner, repository string, env [][2]string) ([]core.SavedUnmergedEntry, error) {
	listed, err := gitSuccess(runner, repository, &GitCommand{
		Arguments: []string{"ls-files", "--unmerged", "-z"}, Env: env,
	}, "inspect merge conflicts")
	if err != nil {
		return nil, err
	}
	var unmerged []core.SavedUnmergedEntry
	// `git ls-files --unmerged -z` emits one mode/object/stage and path
	// record per index entry, ordered by path and stage.
	for _, record := range bytes.Split(listed, []byte{0}) {
		if len(record) == 0 {
			continue
		}
		tab := bytes.IndexByte(record, '\t')
		if tab < 0 {
			return nil, errors.New("an unmerged index entry has no path")
		}
		fields, err := gitDecodeUTF8(record[:tab])
		if err != nil {
			return nil, fmt.Errorf("decode an unmerged entry: %w", err)
		}
		parts := strings.Split(fields, " ")
		if len(parts) != 3 {
			return nil, fmt.Errorf("malformed unmerged index entry %s", gitRustDebugString(fields))
		}
		stage, err := gitParseUint(parts[2], 8)
		if err != nil {
			return nil, fmt.Errorf("parse an unmerged entry's stage: %w", err)
		}
		if stage < 1 || stage > 3 {
			return nil, fmt.Errorf("unexpected index stage %d", stage)
		}
		path, err := core.FromGitBytes(record[tab+1:])
		if err != nil {
			return nil, err
		}
		if err := validateWorktreeRelativePath(path); err != nil {
			return nil, err
		}
		unmerged = append(unmerged, core.SavedUnmergedEntry{
			Path:   path,
			Stage:  uint8(stage),
			Mode:   parts[0],
			Object: parts[1],
		})
	}
	return unmerged, nil
}

// operationCollect reads the operation `repository` is in the middle of, or
// nil when it has no unmerged entries and no operation in progress. nil
// leaves the snapshot exactly as it was before operations were captured.
// (Rust: operation::collect.)
func operationCollect[B repositoryPayloadBody](runner GitCommandRunner, repository string, payloads capturePayloads[B]) (*collectedOperation[B], error) {
	unmerged, err := unmergedEntries(runner, repository, nil)
	if err != nil {
		return nil, err
	}
	names := slices.Concat(stateFiles[:], stateDirectories[:])
	locations, err := gitPaths(runner, repository, names)
	if err != nil {
		return nil, err
	}
	inProgress := false
	for _, location := range locations {
		if !slices.Contains(inProgressMarkers[:], location[0]) {
			continue
		}
		exists, err := entryExists(location[1])
		if err != nil {
			return nil, err
		}
		inProgress = inProgress || exists
	}
	if len(unmerged) == 0 && !inProgress {
		return nil, nil
	}

	paths := uniquePaths(unmerged)
	// A patch leaves out an excluded path together with everything below it, so
	// an entry there would silently fall out of the staged patch, and a restore
	// removes what HEAD holds there. Git's merge backend never leaves one: it
	// moves the file aside instead, as `path~HEAD`.
	below, err := indexEntriesBelow(runner, repository, paths)
	if err != nil {
		return nil, err
	}
	if len(below) > 0 {
		return nil, fmt.Errorf("cannot checkpoint unmerged path '%s': the index also holds '%s' below it",
			below[0].ancestor, below[0].path)
	}
	var missingWorktreePaths []string
	conflictedWorktreeTar, err := payloads.write(func(output io.Writer) error {
		missing, err := buildConflictedWorktreeTar(repository, unmerged, output)
		missingWorktreePaths = missing
		return err
	})
	if err != nil {
		return nil, err
	}
	state, err := readState(locations)
	if err != nil {
		return nil, err
	}
	stateTar, err := payloads.write(func(output io.Writer) error { return writeStateTar(state, output) })
	if err != nil {
		return nil, err
	}
	stateReader, err := repositoryPayloadReader(stateTar)
	if err != nil {
		return nil, err
	}
	named, err := namedObjects(runner, repository, unmerged, stateReader)
	stateReader.Close()
	if err != nil {
		return nil, err
	}
	objects := gitSortedKeys(named)
	operation := &collectedOperation[B]{
		metadata: core.SavedGitOperation{
			Unmerged:             unmerged,
			MissingWorktreePaths: missingWorktreePaths,
		},
		payloads: GitOperationPayloadsOf[B]{
			ConflictedWorktreeTar: conflictedWorktreeTar,
			StateTar:              stateTar,
		},
	}
	for _, object := range objects {
		switch kind := named[object]; kind {
		case "commit":
			operation.commits = append(operation.commits, object)
		case "tag":
			operation.tags = append(operation.tags, object)
		case "tree", "blob":
			operation.contents = append(operation.contents, [2]string{kind, object})
		default:
			return nil, fmt.Errorf("Git operation names object %s of unknown type %s", object, kind)
		}
	}
	if len(objects) > 0 {
		operation.metadata.Objects = objects
	}
	return operation, nil
}

func entryExists(path string) (bool, error) {
	_, err := os.Lstat(path)
	switch {
	case err == nil:
		return true, nil
	case errors.Is(err, fs.ErrNotExist):
		return false, nil
	default:
		return false, fmt.Errorf("inspect %s: %w", path, err)
	}
}

// gitPaths is where Git keeps each named Git-directory entry in this
// checkout, as (name, absolute path) pairs in the order of `names`.
//
// Git prints each path as it is, followed by one line feed, and a path may
// hold line breaks (#3297). One line feed per name therefore proves that no
// path holds one, and the output splits exactly. With more line feeds, each
// name is asked for alone.
func gitPaths(runner GitCommandRunner, repository string, names []string) ([][2]string, error) {
	if len(names) == 0 {
		return nil, nil
	}
	arguments := []string{"rev-parse", "--path-format=absolute"}
	for _, name := range names {
		arguments = append(arguments, "--git-path", name)
	}
	output, err := gitSuccess(runner, repository, &GitCommand{Arguments: arguments}, "locate Git directory entries")
	if err != nil {
		return nil, err
	}
	located := make([][2]string, 0, len(names))
	if bytes.HasSuffix(output, []byte("\n")) && bytes.Count(output, []byte("\n")) == len(names) {
		lines := bytes.Split(bytes.TrimSuffix(output, []byte("\n")), []byte("\n"))
		for index, name := range names {
			path, err := absoluteGitPath(repository, lines[index])
			if err != nil {
				return nil, err
			}
			located = append(located, [2]string{name, path})
		}
		return located, nil
	}
	for _, name := range names {
		path, err := gitPath(runner, repository, name)
		if err != nil {
			return nil, err
		}
		located = append(located, [2]string{name, path})
	}
	return located, nil
}

// indexEntryBelow is an index entry at path, below the unmerged path ancestor.
type indexEntryBelow struct {
	ancestor string
	path     string
}

// indexEntriesBelow lists the index entries below an unmerged path, in index
// order.
func indexEntriesBelow(runner GitCommandRunner, repository string, unmerged []string) ([]indexEntryBelow, error) {
	unmergedPaths := make(map[string]struct{}, len(unmerged))
	for _, path := range unmerged {
		unmergedPaths[gitComponentKey(path)] = struct{}{}
	}
	listed, err := gitBytes(runner, repository, []string{"ls-files", "-z"}, nil, "list the clone's index")
	if err != nil {
		return nil, err
	}
	var below []indexEntryBelow
	for _, raw := range bytes.Split(listed, []byte{0}) {
		if len(raw) == 0 {
			continue
		}
		path, err := core.FromGitBytes(raw)
		if err != nil {
			return nil, err
		}
		// Path::ancestors after the path itself, nearest first. Git names
		// index paths with `/`, so an ancestor is a `/`-joined prefix.
		components := archivePathComponents(path)
		texts := make([]string, len(components))
		for index, component := range components {
			texts[index] = component.text
		}
		for length := len(texts) - 1; length >= 1; length-- {
			ancestor := strings.Join(texts[:length], "/")
			if _, found := unmergedPaths[ancestor]; found {
				below = append(below, indexEntryBelow{ancestor: ancestor, path: path})
				break
			}
		}
	}
	return below, nil
}

// removeEntriesBelow removes the restored files and index entries below an
// unmerged path. A capture refuses a checkout whose index holds one, so HEAD
// holds these and the index did not. The staged patch says nothing about them,
// because its exclusion of the unmerged path covers them too (#2327).
func removeEntriesBelow(runner GitCommandRunner, repository string, unmerged []string) error {
	below, err := indexEntriesBelow(runner, repository, unmerged)
	if err != nil || len(below) == 0 {
		return err
	}
	paths := make([]string, len(below))
	for index, entry := range below {
		paths[index] = entry.path
	}
	current, err := gitText(runner, repository, []string{"write-tree"})
	if err != nil {
		return err
	}
	without, err := TreeWithoutPaths(runner, repository, current, paths)
	if err != nil {
		return err
	}
	// Every other path is the same in both trees, so its staged and unstaged
	// edits stay. Git refuses to remove a file that is not as it checked it out.
	_, err = gitBytes(runner, repository, []string{"read-tree", "-m", "-u", "--no-recurse-submodules", current, without}, nil,
		"remove what HEAD holds below the conflicted paths")
	return err
}

// removeUnmergedPaths removes what a fresh checkout of HEAD holds at and below
// the unmerged paths of operation, which can be nil. The capture had something
// else there, or nothing. A file that took the place of a directory above an
// unmerged path travels in a patch or with the untracked files, so this comes
// before both.
func removeUnmergedPaths(runner GitCommandRunner, repository string, operation *core.SavedGitOperation) error {
	if operation == nil {
		return nil
	}
	paths := uniquePaths(operation.Unmerged)
	if err := removeEntriesBelow(runner, repository, paths); err != nil {
		return err
	}
	for _, path := range paths {
		if err := removeWorktreeFile(repository, path); err != nil {
			return err
		}
	}
	return nil
}

// stateEntry is one Git-directory entry of an operation's state.
type stateEntry struct {
	// name is the name `git rev-parse --git-path` resolves, with `/` between
	// parts.
	name     string
	metadata fs.FileInfo
	// source is the file the entry's bytes are read from; nil for a
	// directory.
	source *string
}

func readState(locations [][2]string) ([]stateEntry, error) {
	var entries []stateEntry
	for _, location := range locations {
		name, path := location[0], location[1]
		metadata, err := os.Lstat(path)
		if errors.Is(err, fs.ErrNotExist) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("inspect %s: %w", path, err)
		}
		if slices.Contains(stateDirectories[:], name) {
			if !metadata.IsDir() {
				return nil, fmt.Errorf("Git operation state %s is not a directory", path)
			}
			if err := readStateDirectory(name, path, metadata, &entries); err != nil {
				return nil, err
			}
			continue
		}
		if !metadata.Mode().IsRegular() {
			return nil, fmt.Errorf("Git operation state %s is not a file", path)
		}
		source := path
		entries = append(entries, stateEntry{name: name, metadata: metadata, source: &source})
	}
	return entries, nil
}

func readStateDirectory(name string, location string, metadata fs.FileInfo, entries *[]stateEntry) error {
	*entries = append(*entries, stateEntry{name: name, metadata: metadata})
	// os.ReadDir sorts by name, as Rust sorts the children by file name.
	children, err := os.ReadDir(location)
	if err != nil {
		return fmt.Errorf("list %s: %w", location, err)
	}
	for _, child := range children {
		path := gitJoin(location, child.Name())
		if !utf8.ValidString(child.Name()) {
			return fmt.Errorf("Git operation state %s is not UTF-8", path)
		}
		childName := name + "/" + child.Name()
		metadata, err := os.Lstat(path)
		if err != nil {
			return fmt.Errorf("inspect %s: %w", path, err)
		}
		if metadata.IsDir() {
			if err := readStateDirectory(childName, path, metadata, entries); err != nil {
				return err
			}
			continue
		}
		if !metadata.Mode().IsRegular() {
			return fmt.Errorf("unsupported Git operation state entry %s", path)
		}
		source := path
		*entries = append(*entries, stateEntry{name: childName, metadata: metadata, source: &source})
	}
	return nil
}

// deterministicTarTimestamp is the modification time the tar crate's
// `HeaderMode::Deterministic` writes for every entry.
const deterministicTarTimestamp = 1153704088

func writeStateTar(entries []stateEntry, output io.Writer) error {
	builder := tar.NewWriter(output)
	for index := range entries {
		if err := appendStateEntry(builder, &entries[index]); err != nil {
			return err
		}
	}
	if err := builder.Close(); err != nil {
		return fmt.Errorf("finish Git operation state tar: %w", err)
	}
	return nil
}

// appendStateEntry streams one state entry into the tar, refusing a file
// whose size changed since readState inspected it.
func appendStateEntry(builder *tar.Writer, entry *stateEntry) error {
	var source io.Reader = bytes.NewReader(nil)
	var size int64
	if entry.source != nil {
		file, err := core.NativeArtifactDataOpenFile(*entry.source)
		if err != nil {
			return fmt.Errorf("open Git operation state %s: %w", *entry.source, err)
		}
		defer file.Close() //nolint:errcheck // read-only handle
		source, size = file, entry.metadata.Size()
	}
	// HeaderMode::Deterministic: a fixed time, no owner, and 0755 or 0644
	// after the owner's execute bit.
	header := &tar.Header{
		Name:    entry.name,
		Mode:    0o644,
		Size:    size,
		ModTime: time.Unix(deterministicTarTimestamp, 0),
		Format:  tar.FormatGNU,
	}
	switch {
	case entry.metadata.IsDir():
		header.Typeflag, header.Mode = tar.TypeDir, 0o755
	default:
		header.Typeflag = tar.TypeReg
		if entry.metadata.Mode().Perm()&0o100 != 0 {
			header.Mode = 0o755
		}
	}
	if err := builder.WriteHeader(header); err != nil {
		return fmt.Errorf("archive Git operation state %s: %w", entry.name, err)
	}
	copied, err := io.CopyN(builder, source, size)
	if err != nil && !errors.Is(err, io.EOF) {
		return fmt.Errorf("archive Git operation state %s: %w", entry.name, err)
	}
	var extra [1]byte
	more, err := source.Read(extra[:])
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	if copied != size || more != 0 {
		return fmt.Errorf("Git operation state %s changed size during capture", entry.name)
	}
	return nil
}

// namedObjects is every object the unmerged entries and the state files
// name, keyed by id, with its type. A state file names an object by its full
// id, except for a todo list instruction, which may abbreviate the commit it
// names. A name that is no object here, such as a conflict hash in
// `MERGE_RR`, is skipped. A submodule conflict's stages name commits of the
// submodule, which this repository does not hold.
func namedObjects(
	runner GitCommandRunner,
	repository string,
	unmerged []core.SavedUnmergedEntry,
	state io.Reader,
) (map[string]string, error) {
	// Each request, and whether only a commit may answer it.
	requests := map[string]bool{}
	request := func(name string, commitOnly bool) {
		if existing, found := requests[name]; found {
			commitOnly = existing && commitOnly
		}
		requests[name] = commitOnly
	}
	for _, entry := range unmerged {
		if entry.Mode != "160000" {
			request(entry.Object, false)
		}
	}
	archive := tar.NewReader(state)
	for {
		header, err := archive.Next()
		if errors.Is(err, io.EOF) {
			break
		}
		if err != nil {
			return nil, err
		}
		// Path::starts_with compares whole components.
		if header.Typeflag != tar.TypeReg || header.Name == rerereCache || strings.HasPrefix(header.Name, rerereCache+"/") {
			continue
		}
		isTodo := slices.Contains(todoLists[:], header.Name)
		if err := scanObjectNames(archive, isTodo, request); err != nil {
			return nil, err
		}
	}
	if len(requests) == 0 {
		return map[string]string{}, nil
	}
	names := gitSortedKeys(requests)
	var input strings.Builder
	for _, name := range names {
		input.WriteString(name)
		input.WriteByte('\n')
	}
	output, err := gitBytes(runner, repository, []string{"cat-file", "--batch-check=%(objectname) %(objecttype)"},
		[]byte(input.String()), "resolve the objects a Git operation names")
	if err != nil {
		return nil, err
	}
	text, err := gitDecodeUTF8(output)
	if err != nil {
		return nil, fmt.Errorf("decode git cat-file --batch-check: %w", err)
	}
	answers := gitLines(text)
	if len(answers) != len(requests) {
		return nil, fmt.Errorf("git cat-file answered %d of %d object names", len(answers), len(requests))
	}
	named := map[string]string{}
	for index, name := range names {
		answer := answers[index]
		object, kind, found := strings.Cut(answer, " ")
		if !found {
			return nil, fmt.Errorf("malformed git cat-file answer %s", gitRustDebugString(answer))
		}
		if kind == "missing" || kind == "ambiguous" || (requests[name] && kind != "commit") {
			continue
		}
		if !core.IsObjectID(object) {
			return nil, fmt.Errorf("git cat-file answered %s", gitRustDebugString(answer))
		}
		named[object] = kind
	}
	return named, nil
}

// scanObjectNames looks for full object IDs and, in todo lists,
// abbreviated commit arguments.
func scanObjectNames(reader io.Reader, isTodo bool, request func(string, bool)) error {
	isAlphanumeric := func(b byte) bool {
		return b >= '0' && b <= '9' || b >= 'a' && b <= 'z' || b >= 'A' && b <= 'Z'
	}
	// u8::is_ascii_whitespace: space, tab, line feed, form feed and carriage
	// return.
	isWhitespace := func(b byte) bool {
		return b == ' ' || b == '\t' || b == '\n' || b == '\f' || b == '\r'
	}
	// SHA-256 is the longest object name Git can use. Keep one extra byte to
	// distinguish a valid name from the prefix of a longer word.
	word := make([]byte, 0, 65)
	todo := make([]byte, 0, 3*66)
	todoWords := 0
	inTodoWord := false
	todoWordLen := 0
	buffered := bufio.NewReader(reader)
	for done := false; !done; {
		b, err := buffered.ReadByte()
		if errors.Is(err, io.EOF) {
			b, done = '\n', true
		} else if err != nil {
			return err
		}
		if isAlphanumeric(b) {
			if len(word) < 65 {
				word = append(word, b)
			}
		} else {
			if (len(word) == 40 || len(word) == 64) &&
				!slices.ContainsFunc(word, func(b byte) bool { return !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f') }) {
				request(string(word), false)
			}
			word = word[:0]
		}

		if !isTodo {
			continue
		}
		switch {
		case b == '\n':
			if commit, ok := todoCommit(todo); ok {
				request(commit, true)
			}
			todo = todo[:0]
			todoWords = 0
			inTodoWord = false
		case isWhitespace(b):
			inTodoWord = false
		default:
			if !inTodoWord {
				todoWords++
				todoWordLen = 0
				inTodoWord = true
				if todoWords <= 3 {
					todo = append(todo, ' ')
				}
			}
			if todoWords <= 3 && todoWordLen < 65 {
				todo = append(todo, b)
				todoWordLen++
			}
		}
	}
	return nil
}

// todoCommit is the commit a todo list line names via instructions such as
// `pick <commit>`, `fixup -C <commit>`, or `reset <commit>`.
func todoCommit(line []byte) (string, bool) {
	// split_ascii_whitespace: space, tab, line feed, form feed and carriage
	// return.
	words := strings.FieldsFunc(gitFromUTF8Lossy(line), func(r rune) bool {
		return r == ' ' || r == '\t' || r == '\n' || r == '\f' || r == '\r'
	})
	if len(words) == 0 {
		return "", false
	}
	switch words[0] {
	case "pick", "p", "reword", "r", "edit", "e", "squash", "s", "fixup", "f", "drop", "d",
		"revert", "merge", "m", "reset", "t":
	default:
		return "", false
	}
	argument := 1
	if argument < len(words) && (words[argument] == "-C" || words[argument] == "-c") {
		argument++
	}
	if argument >= len(words) {
		return "", false
	}
	word := words[argument]
	if len(word) < 4 || len(word) > 64 {
		return "", false
	}
	if slices.ContainsFunc([]byte(word), func(b byte) bool {
		return !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F')
	}) {
		return "", false
	}
	return strings.ToLower(word), true
}

// operationRestore preserves the working files of unmerged paths from a
// legacy archive as ordinary unstaged edits, drops the saved in-progress Git
// operation state (without recreating index conflict stages or
// `.git/MERGE_HEAD` / `rebase-merge` / etc.), and returns a resume notice
// describing what was dropped and which conflicted working files were
// preserved. (Rust: operation::restore.)
func operationRestore(
	runner GitCommandRunner,
	repository string,
	operation *core.SavedGitOperation,
	payloads *GitOperationPayloads,
) (string, error) {
	paths := uniquePaths(operation.Unmerged)
	unmerged := make(map[string]struct{}, len(paths))
	for _, path := range paths {
		unmerged[gitComponentKey(path)] = struct{}{}
	}
	preserved := map[string]struct{}{}
	archive := tar.NewReader(bytes.NewReader(payloads.ConflictedWorktreeTar))
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read conflicted-file tar entry: %w", err)
		}
		if !mapsContains(unmerged, gitComponentKey(header.Name)) {
			return "", fmt.Errorf("conflicted-file tar holds '%s', which is not unmerged", header.Name)
		}
		preserved[header.Name] = struct{}{}
	}
	if err := restoreWorktreeTar(repository, payloads.ConflictedWorktreeTar, worktreeTarConflicted); err != nil {
		return "", err
	}
	for _, path := range operation.MissingWorktreePaths {
		if !mapsContains(unmerged, gitComponentKey(path)) {
			return "", fmt.Errorf("missing working-tree path '%s' is not unmerged", path)
		}
		preserved[path] = struct{}{}
	}
	kind, err := detectOperationKind(payloads.StateTar)
	if err != nil {
		return "", err
	}
	if len(preserved) == 0 {
		return fmt.Sprintf("Dropped saved in-progress %s state from this legacy archive.", kind), nil
	}
	list := slices.Sorted(maps.Keys(preserved))
	return fmt.Sprintf(
		"Dropped saved in-progress %s state from this legacy archive; preserved conflicted working files as unstaged edits: %s",
		kind, strings.Join(list, ", ")), nil
}

func mapsContains(set map[string]struct{}, key string) bool {
	_, found := set[key]
	return found
}

// detectOperationKind names the operation a legacy state tar recorded.
func detectOperationKind(data []byte) (string, error) {
	if err := validateOperationStateTar(data); err != nil {
		return "", err
	}
	names := map[string]struct{}{}
	archive := tar.NewReader(bytes.NewReader(data))
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			return "", fmt.Errorf("read Git operation state tar entry: %w", err)
		}
		if name, ok := topLevelStateName(header.Name); ok {
			names[name] = struct{}{}
		}
	}
	switch {
	case mapsContains(names, "MERGE_HEAD"):
		return "merge", nil
	case mapsContains(names, "rebase-merge") || mapsContains(names, "rebase-apply"):
		return "rebase", nil
	case mapsContains(names, "CHERRY_PICK_HEAD"):
		return "cherry-pick", nil
	case mapsContains(names, "REVERT_HEAD"):
		return "revert", nil
	case mapsContains(names, "BISECT_LOG") || mapsContains(names, "BISECT_START"):
		return "bisect", nil
	}
	return "Git operation", nil
}

// topLevelStateName is the state entry an archived path belongs to: its
// first component, when that is one Git keeps.
func topLevelStateName(path string) (string, bool) {
	components := archivePathComponents(path)
	if len(components) == 0 || components[0].kind != archiveComponentNormal {
		return "", false
	}
	for _, name := range slices.Concat(stateFiles[:], stateDirectories[:]) {
		if components[0].text == name {
			return name, true
		}
	}
	return "", false
}

func validateOperationStateTar(data []byte) error {
	return validateOperationStateTarReader(bytes.NewReader(data))
}

// validateOperationStateTarReader checks that every entry of an operation
// state tar is a Git state file or lies inside a Git state directory, so a
// restore writes only those.
func validateOperationStateTarReader(reader io.Reader) error {
	archive := tar.NewReader(reader)
	for {
		header, err := archive.Next()
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return fmt.Errorf("read Git operation state tar entry: %w", err)
		}
		path := header.Name
		if err := validateArchiveRelativePath(path); err != nil {
			return err
		}
		name, ok := topLevelStateName(path)
		if !ok {
			return fmt.Errorf("Git operation state tar holds '%s', which is not Git operation state", path)
		}
		if slices.Contains(stateDirectories[:], name) {
			if !gitTarIsFile(header) && header.Typeflag != tar.TypeDir {
				return fmt.Errorf("Git operation state '%s' is neither a file nor a directory", path)
			}
		} else if !gitTarIsFile(header) || len(archivePathComponents(path)) != 1 {
			return fmt.Errorf("Git operation state '%s' is not a file", path)
		}
	}
}
