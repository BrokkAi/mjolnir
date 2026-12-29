// Package telemetry owns the data that may be sent in telemetry reports.
package telemetry

import (
	"bytes"
	"encoding/json"
	"fmt"
	"os"
	"runtime"
	"runtime/debug"
	"strings"
	"sync"

	"github.com/BrokkAi/mjolnir/go/internal/buildid"
	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// CrashHeader identifies the process and capture policy at crash time.
type CrashHeader struct {
	Schema     int    `json:"schema"`
	Process    string `json:"process"`
	Version    string `json:"version"`
	Revision   string `json:"revision"`
	Channel    string `json:"channel"`
	OS         string `json:"os"`
	Arch       string `json:"arch"`
	Launch     string `json:"launch"`
	Capture    string `json:"capture"`
	Consent    string `json:"consent"`
	Executable string `json:"executable,omitempty"`
	// InstanceID binds a client's crash to the daemon whose policy it was
	// captured under; empty for daemon and worker crashes.
	InstanceID string `json:"instance_id,omitempty"`
}

// NewCrashHeader identifies this process with capture disabled.
func NewCrashHeader(process, launch string) CrashHeader {
	// core.BuildID is the identity this process installed at start (a fixed
	// one in tests): the package version, `+`, and the commit.
	_, revision, _ := strings.Cut(core.BuildID(), "+")
	return CrashHeader{Schema: 1, Process: process, Version: core.PackageVersion, Revision: revision, Channel: buildChannel(), OS: runtime.GOOS, Arch: runtime.GOARCH, Launch: launch, Capture: "off"}
}

func buildChannel() string {
	channel := "checkout"
	if core.IsDevelopmentBuild() {
		channel = "development"
	} else if buildid.IsReleaseBuild() {
		channel = "release"
	}
	return channel
}

// A revision alone cannot distinguish local changes, build flags or toolchains.
var crashExecutable = sync.OnceValue(func() string {
	digest, _ := core.RunningExecutableDigest()
	return digest
})

// CrashExecutable is the digest crash headers record for this executable,
// computed once per process.
func CrashExecutable() string { return crashExecutable() }

// OpenCrashFile registers a fresh crash file or reopens one after re-exec.
func OpenCrashFile(path string, header CrashHeader, appendOnly bool) error {
	var f *os.File
	var err error
	if appendOnly {
		f, err = os.OpenFile(path, os.O_WRONLY|os.O_APPEND, 0600)
	} else {
		f, err = CreateCrashFile(path, header)
	}
	if err != nil {
		return err
	}
	err = RegisterCrashFile(f)
	closeErr := f.Close()
	if err != nil {
		return err
	}
	return closeErr
}

// CreateCrashFile creates a new crash file holding only its header. The
// caller registers it with RegisterCrashFile and closes it; a file that
// could not be written is removed.
func CreateCrashFile(path string, header CrashHeader) (*os.File, error) {
	f, err := os.OpenFile(path, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return nil, err
	}
	if header.Capture == CaptureLocal || header.Capture == CaptureUpload {
		header.Executable = crashExecutable()
	}
	data, err := json.Marshal(header)
	if err == nil {
		_, err = fmt.Fprintf(f, "mj-crash %s\n", data)
	}
	if err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return nil, err
	}
	return f, nil
}

// RegisterCrashFile makes the runtime also write a fatal crash report to f,
// in place of any earlier file. The runtime keeps its own descriptor, so
// the caller still closes f; once this succeeds, closing cannot undo it.
func RegisterCrashFile(f *os.File) error {
	return debug.SetCrashOutput(f, debug.CrashOptions{})
}

// StopCrashCapture stops writing crash reports to any registered file.
func StopCrashCapture() error {
	return debug.SetCrashOutput(nil, debug.CrashOptions{})
}

const CrashSampleSize = 4096

// CrashCategory returns only fixed labels, never text from the crash itself,
// and whether the sample holds a crash: anything after the header line. The
// runtime writes to a crash file only when the process crashes, so any byte
// counts; the Unix take command in workerstaging applies the same rule.
func CrashCategory(sample []byte) (string, bool) {
	if len(sample) > CrashSampleSize {
		sample = sample[:CrashSampleSize]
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
	// A runtime throw writes its "fatal error:" heading to standard error
	// only, so the file starts at the trace: a goroutine, or the system stack
	// (a stack overflow).
	{"goroutine ", "fatal/no_heading", "", nil},
	{"runtime stack:", "fatal/no_heading", "", nil},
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
