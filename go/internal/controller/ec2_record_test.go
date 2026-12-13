package controller

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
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
	got, ok, err := LoadActiveEc2RecordForTarget(root, "healthy", filepath.Join(root, good.Operation, "id_ed25519"))
	if err != nil || !ok || got.Operation != good.Operation {
		t.Fatalf("selected %+v %v %v", got, ok, err)
	}
}
