package controller

import (
	"context"
	"errors"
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
