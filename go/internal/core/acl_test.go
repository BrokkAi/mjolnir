package core

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
)

func TestPrivateGrantsRequireCurrentOwnerAndOnlyThatSID(t *testing.T) {
	const user = "S-1-5-21-1-2-3-1001"
	for _, tc := range []struct {
		name, owner string
		grants      []string
		allowed     bool
	}{
		{"owner", user, []string{user}, true},
		{"multiple owner grants", user, []string{user, user}, true},
		{"wrong owner", "S-1-5-21-1-2-3-1002", []string{user}, false},
		{"no grants", user, nil, false},
		{"everyone", user, []string{"S-1-1-0", user}, false},
		{"authenticated users", user, []string{user, "S-1-5-11"}, false},
		{"builtin users", user, []string{user, "S-1-5-32-545"}, false},
		{"administrators", user, []string{user, "S-1-5-32-544"}, false},
		{"system", user, []string{user, "S-1-5-18"}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := checkPrivateGrants(user, tc.owner, tc.grants); (err == nil) != tc.allowed {
				t.Fatalf("allowed = %t, error = %v", tc.allowed, err)
			}
		})
	}
}

// Model a private opener that discovers the volume cannot enforce ACLs
// after creating the empty file. Keep a handle to observe any payload leak.
func TestAtomicWriteRefusesUnavailableACLBeforeWriting(t *testing.T) {
	parent := t.TempDir()
	path := filepath.Join(parent, "token")
	must(t, os.WriteFile(path, []byte("old"), 0o600))
	unavailable := errors.New("no persistent ACLs")
	var witness *os.File
	refuse := func(name string) (*os.File, error) {
		f, err := createOrdinaryFile(name)
		must(t, err)
		must(t, f.Close())
		witness, err = OpenForReading(name)
		must(t, err)
		t.Cleanup(func() { must(t, witness.Close()) })
		return nil, unavailable
	}
	if err := atomicWriteWithParent(path, []byte("private"), false, refuse); !errors.Is(err, unavailable) {
		t.Fatalf("expected a private creation failure, got %v", err)
	}
	info, err := witness.Stat()
	must(t, err)
	if info.Size() != 0 {
		t.Fatalf("private writer leaked %d bytes", info.Size())
	}
	data, err := os.ReadFile(path)
	must(t, err)
	if string(data) != "old" {
		t.Fatalf("changed old file to %q", data)
	}
	marker := filepath.Join(parent, ".mj-checkouts-restored")
	must(t, AtomicWriteOrdinaryExisting(marker, []byte("digest")))
	missing := filepath.Join(parent, "gone")
	if err := AtomicWriteOrdinaryExisting(filepath.Join(missing, "record"), nil); err == nil {
		t.Fatal("recreated missing metadata directory")
	}
}
