// Package telemetry owns the data that may be sent in telemetry reports.
package telemetry

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"runtime"
	"runtime/debug"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/buildid"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// CrashHeader identifies the process and capture policy at crash time.
type CrashHeader struct {
	Schema   int    `json:"schema"`
	Process  string `json:"process"`
	Version  string `json:"version"`
	Revision string `json:"revision"`
	Channel  string `json:"channel"`
	OS       string `json:"os"`
	Arch     string `json:"arch"`
	Launch   string `json:"launch"`
	Capture  string `json:"capture"`
	Consent  string `json:"consent"`
}

// NewCrashHeader identifies this process with capture disabled.
func NewCrashHeader(process, launch string) CrashHeader {
	// core.BuildID is the identity this process installed at start (a fixed
	// one in tests): the package version, `+`, and the commit.
	_, revision, _ := strings.Cut(core.BuildID(), "+")
	channel := "checkout"
	if core.IsDevelopmentBuild() {
		channel = "development"
	} else if buildid.IsReleaseBuild() {
		channel = "release"
	}
	return CrashHeader{Schema: 1, Process: process, Version: core.PackageVersion, Revision: revision, Channel: channel, OS: runtime.GOOS, Arch: runtime.GOARCH, Launch: launch, Capture: "off"}
}

// OpenCrashFile registers a fresh crash file or reopens one after re-exec.
func OpenCrashFile(path string, header CrashHeader, appendOnly bool) error {
	flags := os.O_WRONLY | os.O_CREATE | os.O_EXCL
	if appendOnly {
		flags = os.O_WRONLY | os.O_APPEND
	}
	f, err := os.OpenFile(path, flags, 0600)
	if err != nil {
		return err
	}
	if !appendOnly {
		var data []byte
		data, err = json.Marshal(header)
		if err == nil {
			_, err = fmt.Fprintf(f, "mj-crash %s\n", data)
		}
	}
	if err == nil {
		err = debug.SetCrashOutput(f, debug.CrashOptions{})
	}
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// CrashCategory returns only fixed labels, never text from the crash itself,
// and whether the sample holds a crash: anything after the header line. The
// runtime writes to a crash file only when the process crashes, so any byte
// counts; the Unix take command in workerstaging applies the same rule.
func CrashCategory(sample []byte) (string, bool) {
	if len(sample) > 4096 {
		sample = sample[:4096]
	}
	if bytes.HasPrefix(sample, []byte("mj-crash ")) {
		i := bytes.IndexByte(sample, '\n')
		if i < 0 {
			return "unknown", false
		}
		sample = sample[i+1:]
	}
	if len(sample) == 0 {
		return "unknown", false
	}
	sample = bytes.TrimLeft(sample, " \t\r\n")
	i := bytes.IndexByte(sample, '\n')
	if i < 0 {
		return "unknown", true
	}
	line := string(sample[:i])
	for _, group := range crashCategories {
		if strings.HasPrefix(line, group.prefix) {
			rest := strings.TrimPrefix(line, group.prefix)
			for _, entry := range group.entries {
				if strings.HasPrefix(rest, entry.prefix) {
					return group.category + entry.category, true
				}
			}
			return group.category + group.other, true
		}
	}
	return "unknown", true
}

type categoryEntry struct{ prefix, category string }
type categoryGroup struct {
	prefix, category, other string
	entries                 []categoryEntry
}

var crashCategories = []categoryGroup{
	{"panic: runtime error: ", "runtime_error/", "other", []categoryEntry{
		{"index out of range", "index_out_of_range"},
		{"slice bounds out of range", "slice_bounds_out_of_range"},
		{"invalid memory address or nil pointer dereference", "nil_pointer"},
		{"integer divide by zero", "integer_divide_by_zero"},
		{"hash of unhashable type", "hash_of_unhashable_type"},
		{"makeslice: len out of range", "makeslice_len_out_of_range"},
		{"makeslice: cap out of range", "makeslice_cap_out_of_range"},
		{"makechan: size out of range", "makechan_size_out_of_range"},
		{"negative shift amount", "negative_shift_amount"},
		{"comparing uncomparable type", "comparing_uncomparable_type"},
	}},
	{"panic: ", "panic", "", nil},
	{"fatal error: ", "fatal/", "other", []categoryEntry{
		{"concurrent map writes", "concurrent_map_writes"},
		{"concurrent map read and map write", "concurrent_map_read_and_write"},
		{"all goroutines are asleep", "deadlock"},
		{"out of memory", "out_of_memory"},
		{"stack overflow", "stack_overflow"},
		{"unexpected signal", "unexpected_signal"},
	}},
	{"goroutine ", "fatal/no_heading", "", nil},
	{"SIG", "signal/", "other", []categoryEntry{
		{"QUIT:", "SIGQUIT"},
		{"ABRT:", "SIGABRT"},
		{"SEGV:", "SIGSEGV"},
		{"BUS:", "SIGBUS"},
		{"ILL:", "SIGILL"},
		{"FPE:", "SIGFPE"},
		{"TRAP:", "SIGTRAP"},
		{"SYS:", "SIGSYS"},
	}},
}

// TakeCrashFile returns the first 4 KiB of root's worker-crash.txt and
// retires the file: one that holds a crash replaces worker-crash.previous.txt,
// and one with only its header is deleted, so a later death without a crash
// never overwrites the evidence of an earlier one. A missing file gives an
// empty sample.
func TakeCrashFile(root string) ([]byte, error) {
	path := filepath.Join(root, "worker-crash.txt")
	f, err := os.Open(path)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	sample, err := io.ReadAll(io.LimitReader(f, 4096))
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return nil, err
	}
	if _, crashed := CrashCategory(sample); crashed {
		err = os.Rename(path, filepath.Join(root, "worker-crash.previous.txt"))
	} else {
		err = os.Remove(path)
	}
	if err != nil {
		return nil, fmt.Errorf("retire worker crash file: %w", err)
	}
	return sample, nil
}
