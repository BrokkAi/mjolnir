//go:build windows

package workerstaging

import (
	"context"

	"github.com/BrokkAi/mjolnir/go/internal/workerstore"
)

func collectDormantStore(ctx context.Context, store string) (uint64, error) {
	return workerstore.CollectDormantWindowsStore(ctx, store)
}
