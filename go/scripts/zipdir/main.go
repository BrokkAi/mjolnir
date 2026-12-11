// Command zipdir writes one directory as a zip archive for the Windows
// release: every entry under the directory's own name, with forward slashes,
// and each file's permission bits as the file system reports them, which is
// also what scripts/write-release-manifest.mjs records beside them.
//
// The release script runs under Git Bash on the Windows runner, which has no
// `zip`; what else can write one there (PowerShell, bsdtar, 7-Zip) differs
// between runner images and in the names and permissions it stores. This
// uses the toolchain the build already needs and writes the same archive on
// every host.
//
// Usage: go run ./scripts/zipdir <archive.zip> <parent directory> <name>
package main

import (
	"archive/zip"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
)

func main() {
	if len(os.Args) != 4 {
		fmt.Fprintln(os.Stderr, "usage: zipdir <archive.zip> <parent directory> <name>")
		os.Exit(2)
	}
	if err := run(os.Args[1], os.Args[2], os.Args[3]); err != nil {
		fmt.Fprintln(os.Stderr, "zipdir:", err)
		os.Exit(1)
	}
}

func run(archive, parent, name string) (err error) {
	output, err := os.Create(archive)
	if err != nil {
		return err
	}
	// A failure leaves no archive behind for a later step to take for whole.
	defer func() {
		if closeErr := output.Close(); err == nil {
			err = closeErr
		}
		if err != nil {
			if removeErr := os.Remove(archive); removeErr != nil && !errors.Is(removeErr, fs.ErrNotExist) {
				err = errors.Join(err, fmt.Errorf("a partial archive remains at %s: %w", archive, removeErr))
			}
		}
	}()
	writer := zip.NewWriter(output)
	// WalkDir visits a directory's entries in name order, so the archive
	// lists them the same way on every host.
	err = filepath.WalkDir(filepath.Join(parent, name), func(path string, entry fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		info, err := entry.Info()
		if err != nil {
			return err
		}
		if !info.IsDir() && !info.Mode().IsRegular() {
			return fmt.Errorf("%s is neither a directory nor a regular file", path)
		}
		relative, err := filepath.Rel(parent, path)
		if err != nil {
			return err
		}
		header, err := zip.FileInfoHeader(info)
		if err != nil {
			return err
		}
		header.Name = filepath.ToSlash(relative)
		if info.IsDir() {
			header.Name += "/"
			_, err = writer.CreateHeader(header)
			return err
		}
		header.Method = zip.Deflate
		target, err := writer.CreateHeader(header)
		if err != nil {
			return err
		}
		source, err := os.Open(path)
		if err != nil {
			return err
		}
		defer source.Close() //nolint:errcheck // read-only handle
		_, err = io.Copy(target, source)
		return err
	})
	if err != nil {
		return err
	}
	return writer.Close()
}
