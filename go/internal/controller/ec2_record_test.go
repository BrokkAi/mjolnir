package controller

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

func TestEc2LockTargetContextHonorsCancellation(t *testing.T) {
	root := t.TempDir()
	lock, err := Ec2LockTargetContext(context.Background(), root, "host")
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Drop()
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := Ec2LockTargetContext(ctx, root, "host"); !errors.Is(err, core.ErrOperationCancelled) {
		t.Fatalf("lock wait returned %v", err)
	}
}

func TestLoadEc2RecordMissingFile(t *testing.T) {
	root := t.TempDir()
	op := strings.Repeat("a", 32)
	if err := os.Mkdir(filepath.Join(root, op), 0700); err != nil {
		t.Fatal(err)
	}
	if record, found, err := LoadEc2Record(root, op); record != nil || found || err != nil {
		t.Fatalf("missing record = %v, %v, %v", record, found, err)
	}
}

func TestLoadEc2RecordMalformed(t *testing.T) {
	root := t.TempDir()
	op := strings.Repeat("b", 32)
	if err := os.Mkdir(filepath.Join(root, op), 0700); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(op, "resources.json")
	if err := os.WriteFile(filepath.Join(root, path), []byte("{no"), 0600); err != nil {
		t.Fatal(err)
	}
	record, found, err := LoadEc2Record(root, op)
	var syntax *json.SyntaxError
	if record != nil || found || !errors.As(err, &syntax) {
		t.Fatalf("malformed record = %v, %v, %v", record, found, err)
	}
	if !strings.Contains(err.Error(), path) || strings.Contains(err.Error(), root) {
		t.Fatalf("want record path %q without private root in %q", path, err)
	}
	worded, ok := err.(l10n.Worded)
	if !ok {
		t.Fatalf("record context was rendered before the reader was known: %v", err)
	}
	for _, language := range l10n.Languages() {
		reader := l10n.For(language)
		want := reader.F("read %s: %s", path, syntax)
		if got := worded.Words().In(reader); got != want || language != l10n.English && got == err.Error() {
			t.Errorf("%s: got %q, want localized record error %q", language, got, want)
		}
	}
}

func TestEc2RecordsTolerantCorruptSibling(t *testing.T) {
	root := t.TempDir()
	missing := filepath.Join(root, "missing")
	records, failures, err := Ec2RecordsTolerant(missing)
	if err != nil || records != nil || failures != nil {
		t.Fatalf("missing root: %v %v %v", records, failures, err)
	}
	fileRoot := filepath.Join(root, "not-a-directory")
	if err := os.WriteFile(fileRoot, []byte("file"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := Ec2RecordsTolerant(fileRoot); err == nil {
		t.Fatal("unreadable root was treated as absent")
	}
	good := Ec2Record{Operation: strings.Repeat("a", 32), Target: "healthy", State: Ec2RecordStateActive}
	if err := good.Save(root); err != nil {
		t.Fatal(err)
	}
	bad := strings.Repeat("b", 32)
	if err := os.MkdirAll(filepath.Join(root, bad), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(root, bad, "resources.json"), []byte("bad json"), 0600); err != nil {
		t.Fatal(err)
	}
	records, failures, err = Ec2RecordsTolerant(root)
	if err != nil || len(records) != 1 || records[0].Operation != good.Operation || len(failures) != 1 || failures[0].Operation != bad {
		t.Fatalf("records %v failures %v error %v", records, failures, err)
	}
	if _, err := Ec2Records(root); err == nil {
		t.Fatal("strict scan accepted corruption")
	}
}

func TestEc2RecordsOwner(t *testing.T) {
	root := filepath.Join(t.TempDir(), "ec2")
	marker := filepath.Join(root, ".owner")
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	checkOwner := func(want string) {
		t.Helper()
		body, err := os.ReadFile(marker)
		must(err)
		if string(body) != want {
			t.Fatalf("owner = %q, want %q", body, want)
		}
	}
	useStore := func(createDB bool) string {
		t.Helper()
		t.Setenv("MJ_DATA_DIR", t.TempDir())
		db := store.DatabasePath()
		if createDB {
			must(os.MkdirAll(filepath.Dir(db), 0700))
			must(os.WriteFile(db, nil, 0600))
		}
		abs, err := filepath.Abs(db)
		must(err)
		return canonicalizeMissingPath(abs)
	}
	// Ownership is recorded even before the EC2 directory or database exists.
	first := useStore(false)
	must(CheckEc2RecordsOwner(root))
	checkOwner(first)
	must(CheckEc2RecordsOwner(root))
	records, err := Ec2Records(root)
	must(err)
	if len(records) != 0 {
		t.Fatalf("unexpected records: %v", records)
	}
	if _, ok := core.Ec2IdentityOperation(marker, root); ok {
		t.Fatal("owner interpreted as operation")
	}
	// A second store before either database exists must warn and preserve first.
	second := useStore(false)
	err = CheckEc2RecordsOwner(root)
	for _, want := range []string{first, second, root, marker, "MJ_CONFIG_DIR", "mj --instance"} {
		if err == nil || !strings.Contains(err.Error(), want) {
			t.Fatalf("warning %v missing %q", err, want)
		}
	}
	if worded, ok := err.(l10n.Worded); !ok || worded.Words().IsZero() {
		t.Fatalf("warning %T did not preserve l10n.Worded message", err)
	}
	if spanish := l10n.For("es").Reason(err); spanish == err.Error() || !strings.Contains(spanish, first) || !strings.Contains(spanish, marker) {
		t.Fatalf("localized warning = %q, want translated text referencing %q and %q", spanish, first, marker)
	}
	checkOwner(first)
	// Creating the second database while the first is still absent must not adopt.
	third := useStore(true)
	if err := CheckEc2RecordsOwner(root); err == nil || !strings.Contains(err.Error(), first) || !strings.Contains(err.Error(), third) {
		t.Fatalf("expected mismatch against pre-DB claim, got %v", err)
	}
	checkOwner(first)
	// Removing the marker after retiring the old store allows clean adoption.
	must(os.Remove(marker))
	must(CheckEc2RecordsOwner(root))
	checkOwner(third)
}
