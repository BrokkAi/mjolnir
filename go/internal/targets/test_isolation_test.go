package targets

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
)

func isolatedChildEnv(test *IsolatedTest, name string) (string, bool) {
	for _, entry := range test.environment() {
		key, value, _ := strings.Cut(entry, "=")
		if key == name {
			return value, true
		}
	}
	return "", false
}

// Hard-won: #2116: an isolated child inherited the host's MJ_CONFIG_DIR and
// loaded the host's real config.toml.
func TestIsolatedTestDoesNotInheritTheHostConfigDir(t *testing.T) {
	host := t.TempDir()
	t.Setenv("MJ_CONFIG_DIR", host)

	test := NewIsolatedTest("TestDoesNotMatter")
	defer test.removeConfigDir()
	if child, _ := isolatedChildEnv(test, IsolatedTestChildEnv); child != "1" {
		t.Fatalf("child marker = %q, want 1", child)
	}
	child, ok := isolatedChildEnv(test, "MJ_CONFIG_DIR")
	if !ok {
		t.Fatal("child has no MJ_CONFIG_DIR")
	}
	if child == host {
		t.Fatalf("child inherited the host configuration directory %s", host)
	}
	entries, err := os.ReadDir(child)
	if err != nil {
		t.Fatalf("child configuration directory: %v", err)
	}
	if len(entries) != 0 {
		t.Fatalf("child configuration directory holds %d entries, want none", len(entries))
	}

	explicit := filepath.Join(t.TempDir(), "explicit")
	test.Env("MJ_CONFIG_DIR", explicit)
	if child, _ := isolatedChildEnv(test, "MJ_CONFIG_DIR"); child != explicit {
		t.Fatalf("explicit MJ_CONFIG_DIR = %s, want %s", child, explicit)
	}

	store := t.TempDir()
	test.IsolatedStore(store)
	want := filepath.Join(store, "config")
	if child, _ := isolatedChildEnv(test, "MJ_CONFIG_DIR"); child != want {
		t.Fatalf("IsolatedStore MJ_CONFIG_DIR = %s, want %s", child, want)
	}
}

// fatalRecorder is a test that Run may fail: it keeps the message and ends its
// goroutine, as a real one does.
type fatalRecorder struct {
	*testing.T
	deadline time.Time
	message  string
}

func (r *fatalRecorder) Deadline() (time.Time, bool) {
	if !r.deadline.IsZero() {
		return r.deadline, true
	}
	return r.T.Deadline()
}

func (r *fatalRecorder) Fatalf(format string, args ...any) {
	r.message = fmt.Sprintf(format, args...)
	runtime.Goexit()
}

// isolatedRunFailure is the message with which Run failed its test, or "".
func isolatedRunFailure(t *testing.T, test *IsolatedTest) string {
	t.Helper()
	return (&fatalRecorder{T: t}).run(test)
}

func (recorder *fatalRecorder) run(test *IsolatedTest) string {
	done := make(chan struct{})
	go func() {
		defer close(done)
		test.Run(recorder)
	}()
	<-done
	return recorder.message
}

// Hard-won: #2299: a failed child panicked in its parent, so the tests after it did not run.
func TestIsolatedTestFailsOnlyTheTestThatRanTheChild(t *testing.T) {
	const child = "MJ_TEST_ISOLATED_FAILING_CHILD"
	if os.Getenv(child) != "" {
		t.Fatal("the child failed on purpose")
	}
	failure := isolatedRunFailure(t, NewIsolatedTest(t.Name()).Env(child, "1"))
	if !strings.Contains(failure, "isolated "+t.Name()+" failed") || !strings.Contains(failure, "the child failed on purpose") {
		t.Fatalf("a failed child did not fail its test with the child's output: %q", failure)
	}
}

// A selection that matches no test must fail the parent: the child exits 0,
// so its status alone would hide a typo or a renamed test.
func TestIsolatedTestRejectsASelectionThatMatchesNoTest(t *testing.T) {
	const name = "TestIsolatedTestNoSuchTestAnywhere"
	failure := isolatedRunFailure(t, NewIsolatedTest(TestName("targets::test_isolation::tests", name)))
	if !strings.Contains(failure, "ran no tests") || !strings.Contains(failure, "^"+name+"$") {
		t.Fatalf("zero-match selection did not fail naming its pattern: %q", failure)
	}
}

const isolatedSelectionChild = "MJ_TEST_ISOLATED_SELECTION_CHILD"

// A child that ran and then skipped keeps its skip semantics, and a
// "Parent/sub" selection (split at the slash by Go's -run) selects the subtest.
func TestIsolatedTestAcceptsSubtestsAndSkippedChildren(t *testing.T) {
	switch os.Getenv(isolatedSelectionChild) {
	case "":
	case "skip":
		t.Skip("the child ran and skipped")
		return
	default:
		t.Run("sub", func(t *testing.T) {
			if os.Getenv(isolatedSelectionChild) != "subtest" {
				t.Fatal("child ran with the wrong selection")
			}
		})
		return
	}
	output := NewIsolatedTest("TestIsolatedTestAcceptsSubtestsAndSkippedChildren").
		Env(isolatedSelectionChild, "skip").Run(t)
	if !strings.Contains(string(output.Stdout), "--- SKIP") {
		t.Fatalf("skipped child output = %s", output.Stdout)
	}
	output = NewIsolatedTest("TestIsolatedTestAcceptsSubtestsAndSkippedChildren/sub").
		Env(isolatedSelectionChild, "subtest").Run(t)
	if !strings.Contains(string(output.Stdout), "=== RUN   TestIsolatedTestAcceptsSubtestsAndSkippedChildren/sub") {
		t.Fatalf("subtest child output = %s", output.Stdout)
	}
}

// Go starts the parent to look for a subtest, so a misspelled subtest under
// a real parent still prints the parent's RUN line and exits 0.
func TestIsolatedTestRejectsAMisspelledSubtestUnderARealParent(t *testing.T) {
	switch os.Getenv(isolatedSelectionChild) {
	case "":
	case "skipped-parent":
		t.Skip("the parent skips before it starts its subtests")
		t.Run("sub", func(t *testing.T) {})
		return
	default:
		t.Run("sub", func(t *testing.T) {})
		return
	}
	const parent = "TestIsolatedTestRejectsAMisspelledSubtestUnderARealParent"
	// A parent that ran without skipping and never started the subtest.
	failure := isolatedRunFailure(t, NewIsolatedTest(parent+"/sbu").Env(isolatedSelectionChild, "subtest"))
	if !strings.Contains(failure, "ran no tests") || !strings.Contains(failure, "/sbu$") {
		t.Fatalf("misspelled subtest did not fail naming its pattern: %q", failure)
	}
	// A parent that skips on purpose never starts its subtests: a skip, not
	// a zero match.
	output := NewIsolatedTest(parent+"/sub").Env(isolatedSelectionChild, "skipped-parent").Run(t)
	if !strings.Contains(string(output.Stdout), "--- SKIP: "+parent) {
		t.Fatalf("skipped parent output = %s", output.Stdout)
	}
}

// #2421: a hung test should print its own stacks before its parent times out.
func TestIsolatedTestReportsChildTimeout(t *testing.T) {
	const child = "MJ_TEST_ISOLATED_HANG"
	if os.Getenv(child) != "" {
		time.Sleep(time.Minute)
		return
	}
	recorder := &fatalRecorder{T: t, deadline: time.Now().Add(1500 * time.Millisecond)}
	failure := recorder.run(NewIsolatedTest(t.Name()).Env(child, "1"))
	if !strings.Contains(failure, "panic: test timed out") || !strings.Contains(failure, "."+t.Name()+"(") {
		t.Fatalf("missing child timeout or stack:\n%s", failure)
	}
}
