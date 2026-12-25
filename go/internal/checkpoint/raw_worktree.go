package checkpoint

// A checkpoint carries each dirty tracked file as the bytes on disk, not as
// Git stores them. Git reads and writes a working tree through its content
// conversion: core.autocrlf, core.eol, and the text, eol, ident, filter and
// working-tree-encoding attributes, which .git/info/attributes can set where
// no command-line option overrides it. So `git stash create` or `git diff`
// captures a dirty file converted, and `git read-tree -u` or `git apply`
// converts it again on the way back: with core.autocrlf=true (Git for
// Windows' default) an LF file returns with CRLF, and with input a CRLF file
// returns with LF.
//
// Git still decides which paths are dirty, what the index holds, and every
// path's kind and mode. Capture then replaces the blob of each dirty regular
// file with the file's bytes hashed without filters, and restore writes
// those bytes over the file Git placed. A file Git reports unchanged is
// restored by Git's checkout under the destination's configuration, as a
// clone writes it.

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"os"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// rawWorktreeEntry is a regular file of a working-state tree, and the entry
// the index holds at its path.
type rawWorktreeEntry struct {
	mode string
	oid  string
	// indexMode is "000000" when the index has no entry at the path.
	indexMode string
	indexOID  string
	// path is the path as Git emitted it, which need not be UTF-8.
	path []byte
}

// objectQuarantine is a temporary object directory in the Git directory.
// Git started with its env writes new objects there and still reads the
// repository's own as an alternate, as receive-pack's quarantine does, so
// the trees and blobs a capture or restore computes only to read them again
// leave nothing behind in the repository.
type objectQuarantine struct {
	directory string
	env       [][2]string
}

func objectQuarantineCreate(runner GitCommandRunner, repository string) (*objectQuarantine, error) {
	gitDir, err := gitText(runner, repository, []string{"rev-parse", "--absolute-git-dir"})
	if err != nil {
		return nil, err
	}
	objects, err := gitPath(runner, repository, "objects")
	if err != nil {
		return nil, err
	}
	directory, err := os.MkdirTemp(gitDir, "mj-objects-*")
	if err != nil {
		return nil, fmt.Errorf("create a scratch object directory in %s: %w", gitDir, err)
	}
	return &objectQuarantine{directory: directory, env: [][2]string{
		{"GIT_OBJECT_DIRECTORY", directory},
		{"GIT_ALTERNATE_OBJECT_DIRECTORIES", objects},
	}}, nil
}

// close removes the directory and every object written to it.
func (q *objectQuarantine) close() {
	_ = os.RemoveAll(q.directory)
}

// diffRecord is one record of a `--raw -z --no-renames` diff.
type diffRecord struct {
	oldMode, newMode string
	oldOID, newOID   string
	status           string
	// path is the path as Git emitted it, which need not be UTF-8.
	path []byte
}

// submodule is whether every side of the record that exists is a gitlink.
func (r diffRecord) submodule() bool {
	return (r.oldMode == "160000" || r.oldMode == "000000") && (r.newMode == "160000" || r.newMode == "000000")
}

func diffRecords(output []byte) ([]diffRecord, error) {
	var records []diffRecord
	fields := bytes.Split(output, []byte{0})
	for position := 0; position+1 < len(fields); position += 2 {
		// :<old mode> <new mode> <old id> <new id> <status>, then the path.
		meta := strings.Fields(strings.TrimPrefix(string(fields[position]), ":"))
		if len(meta) != 5 {
			return nil, fmt.Errorf("malformed git diff record %q", fields[position])
		}
		records = append(records, diffRecord{meta[0], meta[1], meta[2], meta[3], meta[4], fields[position+1]})
	}
	return records, nil
}

// rawWorktreeEntries lists the regular files work holds differently from
// index or from head: the tracked files Git reports as changed, staged or
// not. A staged file whose working copy matches HEAD again is found only by
// the first comparison, and a file staged as it is on disk only by the
// second. Capture and restore both ask this function, so they agree on
// which files carry their own bytes. env names where the trees' objects
// are, as for every Git command of this file.
func rawWorktreeEntries(runner GitCommandRunner, checkout string, env [][2]string, head string, index string, work string) ([]rawWorktreeEntry, error) {
	var entries []rawWorktreeEntry
	seen := map[string]bool{}
	// Unless submodules are ignored, Git reads .gitmodules here, and fails when
	// it holds the conflict markers of an unfinished merge. No entry is lost:
	// this list holds only regular files.
	for _, from := range []string{index, head} {
		output, err := gitSuccess(runner, checkout, &GitCommand{
			Arguments: []string{"diff-tree", "-r", "-z", "--no-renames", "--ignore-submodules=all", from, work, "--"}, Env: env,
		}, "list the changed tracked files")
		if err != nil {
			return nil, err
		}
		records, err := diffRecords(output)
		if err != nil {
			return nil, err
		}
		for _, record := range records {
			entry := rawWorktreeEntry{mode: record.newMode, oid: record.newOID, indexMode: record.oldMode, indexOID: record.oldOID, path: record.path}
			if entry.mode != "100644" && entry.mode != "100755" || seen[string(entry.path)] {
				continue
			}
			if from == head {
				// The index holds what work holds here.
				entry.indexMode, entry.indexOID = entry.mode, entry.oid
			}
			seen[string(entry.path)] = true
			entries = append(entries, entry)
		}
	}
	return entries, nil
}

// rawWorktreeTree is work with the blob of every file rawWorktreeEntries
// lists replaced by that file's bytes in checkout, stored without Git's
// conversion. It is work itself when no file's bytes differ.
func rawWorktreeTree(runner GitCommandRunner, checkout string, env [][2]string, head string, index string, work string) (string, error) {
	entries, err := rawWorktreeEntries(runner, checkout, env, head, index, work)
	if err != nil || len(entries) == 0 {
		return work, err
	}
	var paths []byte
	for _, entry := range entries {
		paths = append(paths, gitQuoteCStyle(entry.path)...)
		paths = append(paths, '\n')
	}
	output, err := gitSuccess(runner, checkout, &GitCommand{
		Arguments: []string{"hash-object", "-w", "--no-filters", "--stdin-paths"}, Stdin: paths, Env: env,
	}, "store the changed tracked files as they are on disk")
	if err != nil {
		return "", err
	}
	stored := strings.Fields(string(output))
	if len(stored) != len(entries) {
		return "", fmt.Errorf("git hash-object stored %d files of %d", len(stored), len(entries))
	}
	var replaced []byte
	for position, entry := range entries {
		if stored[position] == entry.oid {
			continue
		}
		replaced = append(replaced, entry.mode+" "+stored[position]+"\t"...)
		replaced = append(replaced, entry.path...)
		replaced = append(replaced, 0)
	}
	if len(replaced) == 0 {
		return work, nil
	}
	scratch, err := scratchIndexCreate(runner, checkout)
	if err != nil {
		return "", err
	}
	defer scratch.close()
	run := func(arguments []string, stdin []byte, action string) ([]byte, error) {
		return gitSuccess(runner, checkout, &GitCommand{
			Arguments: arguments, Stdin: stdin, Env: append(scratch.env(), env...),
		}, action)
	}
	if _, err := run([]string{"read-tree", work}, nil, "read the working state into a scratch index"); err != nil {
		return "", err
	}
	if _, err := run([]string{"update-index", "-z", "--index-info"}, replaced,
		"record the changed tracked files as they are on disk"); err != nil {
		return "", err
	}
	output, err = run([]string{"write-tree"}, nil, "write the working state tree")
	if err != nil {
		return "", err
	}
	return trimOutput(output, "decode the working state tree id")
}

// writeRawWorktreeFiles writes the bytes work holds for each file
// rawWorktreeEntries lists over the file Git checked out at that path,
// after Git has restored the index and placed every path.
func writeRawWorktreeFiles(runner GitCommandRunner, checkout string, env [][2]string, head string, index string, work string) error {
	entries, err := rawWorktreeEntries(runner, checkout, env, head, index, work)
	if err != nil || len(entries) == 0 {
		return err
	}
	gitDir, err := gitText(runner, checkout, []string{"rev-parse", "--absolute-git-dir"})
	if err != nil {
		return err
	}
	// The blobs go through a file, not memory: a dirty file can be large.
	blobs, err := os.CreateTemp(gitDir, "mj-restore-blobs-*")
	if err != nil {
		return fmt.Errorf("create a scratch file in %s: %w", gitDir, err)
	}
	defer func() {
		_ = blobs.Close()
		_ = os.Remove(blobs.Name())
	}()
	var request strings.Builder
	for _, entry := range entries {
		request.WriteString(entry.oid + "\n")
	}
	output, err := runToFile(runner, checkout, &GitCommand{
		Arguments: []string{"cat-file", "--batch"}, Stdin: []byte(request.String()), Env: env,
	}, blobs)
	if err != nil {
		return err
	}
	if output.Status != 0 {
		return gitFailure("read the changed tracked files", &output)
	}
	if _, err := blobs.Seek(0, io.SeekStart); err != nil {
		return err
	}
	reader := bufio.NewReader(blobs)
	for _, entry := range entries {
		header, err := reader.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read git cat-file output: %w", err)
		}
		fields := strings.Fields(header)
		if len(fields) != 3 || fields[0] != entry.oid || fields[1] != "blob" {
			return fmt.Errorf("unexpected git cat-file header %q for %s", strings.TrimSpace(header), entry.oid)
		}
		size, err := strconv.ParseInt(fields[2], 10, 64)
		if err != nil {
			return fmt.Errorf("parse git cat-file size %q: %w", fields[2], err)
		}
		if err := writeRawWorktreeFile(checkout, entry.path, io.LimitReader(reader, size), size); err != nil {
			return err
		}
		if terminator, err := reader.ReadByte(); err != nil || terminator != '\n' {
			return errors.New("git cat-file output is not terminated as documented")
		}
	}
	// The index recorded the size of the converted files Git wrote. Git
	// reports a file of another size as modified without reading it, so
	// each entry is recorded again with no file data, which makes Git compare
	// the contents, as it does after read-tree.
	var unknown []byte
	for _, entry := range entries {
		if entry.indexMode == "000000" {
			continue
		}
		unknown = append(unknown, entry.indexMode+" "+entry.indexOID+"\t"...)
		unknown = append(unknown, entry.path...)
		unknown = append(unknown, 0)
	}
	if len(unknown) == 0 {
		return nil
	}
	_, err = gitBytes(runner, checkout, []string{"update-index", "-z", "--index-info"}, unknown,
		"have Git compare the restored tracked files")
	return err
}

// writeRawWorktreeFile replaces the contents of the regular file Git placed
// at path, keeping the file and its mode.
func writeRawWorktreeFile(checkout string, gitPath []byte, contents io.Reader, size int64) error {
	relative, err := core.FromGitBytes(gitPath)
	if err != nil {
		return err
	}
	if err := validateWorktreeRelativePath(relative); err != nil {
		return err
	}
	if err := ensureNoSymlinkAncestors(checkout, relative); err != nil {
		return err
	}
	destination := gitJoin(checkout, relative)
	info, err := os.Lstat(destination)
	if err != nil {
		return fmt.Errorf("restored tracked file %s: %w", destination, err)
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("restored tracked path %s is not a regular file", destination)
	}
	file, err := os.OpenFile(destination, os.O_WRONLY|os.O_TRUNC, 0)
	if err != nil {
		return err
	}
	written, err := io.Copy(file, contents)
	if err == nil && written != size {
		err = fmt.Errorf("git cat-file ended %d bytes into the %d of %s", written, size, destination)
	}
	if closed := file.Close(); err == nil {
		err = closed
	}
	return err
}

// gitQuoteCStyle quotes path as Git's quote_c_style does, which
// `--stdin-paths` reads back. Every path is quoted, so a newline, a leading
// quote or the carriage return Git strips from the end of a line survives.
func gitQuoteCStyle(path []byte) []byte {
	quoted := []byte{'"'}
	for _, character := range path {
		switch {
		case character == '"' || character == '\\':
			quoted = append(quoted, '\\', character)
		case character < 0x20 || character == 0x7f:
			quoted = append(quoted, fmt.Sprintf("\\%03o", character)...)
		default:
			quoted = append(quoted, character)
		}
	}
	return append(quoted, '"')
}
