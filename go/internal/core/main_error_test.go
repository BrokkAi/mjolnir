package core

import (
	"errors"
	"fmt"
	"io/fs"
	"reflect"
	"testing"
)

func TestCleanupClassificationPreservesErrorFormatting(t *testing.T) {
	primary := fmt.Errorf("restore: %w", &fs.PathError{Op: "open", Path: "/fixture", Err: fs.ErrPermission})
	for _, err := range []error{
		RetryScheduled(primary),
		&CleanupError{Message: primary.Error(), Wrapped: primary, Primary: primary, Cleanup: errors.New("cleanup failed")},
	} {
		if err.Error() != primary.Error() || !reflect.DeepEqual(ErrorChain(err), ErrorChain(primary)) {
			t.Errorf("classification changed error formatting: %q, %v; want %q, %v", err, ErrorChain(err), primary, ErrorChain(primary))
		}
	}
}
