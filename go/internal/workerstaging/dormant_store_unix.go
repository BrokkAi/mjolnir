//go:build !windows

package workerstaging

import (
	"context"
	"errors"
	"fmt"
	"os/exec"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func collectDormantStore(ctx context.Context, store string) (uint64, error) {
	local := core.TargetsTargetLocator{Kind: core.TargetsTargetLocatorLocalBare}
	guard := StoreGateFor(&local, store).TryLock("dormant", "collect unused worker binaries")
	if guard == nil {
		return 0, errors.New("worker store busy")
	}
	defer guard.Release()

	const body = "export LC_ALL=C\nfreed=0\n" + collectScript + "\necho \"$freed\""
	output, err := core.Capture(ctx, exec.Command("sh", "-c", body, "mj-worker-store", store, "", "bytes"))
	if err != nil {
		return 0, err
	}
	if !output.Status.Success() {
		return 0, fmt.Errorf("collect dormant worker store: %s: %s", output.Status, strings.TrimSpace(string(output.Stderr)))
	}
	return strconv.ParseUint(strings.TrimSpace(string(output.Stdout)), 10, 64)
}
