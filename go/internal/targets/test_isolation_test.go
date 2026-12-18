package targets

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

// A selection that matches no test must fail the parent: the child exits 0,
// so its status alone would hide a typo or a renamed test.
func TestIsolatedTestRejectsASelectionThatMatchesNoTest(t *testing.T) {
	const name = "TestIsolatedTestNoSuchTestAnywhere"
	defer func() {
		recovered := fmt.Sprint(recover())
		if !strings.Contains(recovered, "ran no tests") || !strings.Contains(recovered, "^"+name+"$") {
			t.Fatalf("zero-match selection did not fail naming its pattern: %q", recovered)
		}
	}()
	NewIsolatedTest(TestName("targets::test_isolation::tests", name)).Run()
	t.Fatal("Run accepted a child that ran no tests")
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
		Env(isolatedSelectionChild, "skip").Run()
	if !strings.Contains(string(output.Stdout), "--- SKIP") {
		t.Fatalf("skipped child output = %s", output.Stdout)
	}
	output = NewIsolatedTest("TestIsolatedTestAcceptsSubtestsAndSkippedChildren/sub").
		Env(isolatedSelectionChild, "subtest").Run()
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
	func() {
		defer func() {
			recovered := fmt.Sprint(recover())
			if !strings.Contains(recovered, "ran no tests") || !strings.Contains(recovered, "/sbu$") {
				t.Fatalf("misspelled subtest did not fail naming its pattern: %q", recovered)
			}
		}()
		NewIsolatedTest(parent+"/sbu").Env(isolatedSelectionChild, "subtest").Run()
		t.Fatal("Run accepted a child that never ran the selected subtest")
	}()
	// A parent that skips on purpose never starts its subtests: a skip, not
	// a zero match.
	output := NewIsolatedTest(parent+"/sub").Env(isolatedSelectionChild, "skipped-parent").Run()
	if !strings.Contains(string(output.Stdout), "--- SKIP: "+parent) {
		t.Fatalf("skipped parent output = %s", output.Stdout)
	}
}
