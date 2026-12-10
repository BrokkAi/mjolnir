//go:build windows

package workerbin

import (
	"errors"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func windowsWorkerStore(c workerCommandWindowsStore) error {
	switch c.operation {
	case "publish-link":
		if c.store == "" || c.upload == "" || c.digest == "" || c.root == "" {
			return errors.New("publish-link requires store, upload, digest and root")
		}
		return workerstaging.PublishAndLinkWindowsWorker(c.store, c.upload, c.digest, c.root)
	case "link":
		if c.store == "" || c.digest == "" || c.root == "" {
			return errors.New("link requires store, digest and root")
		}
		return workerstaging.LinkWindowsWorker(c.store, c.digest, c.root)
	case "cleanup":
		if c.store == "" || c.upload == "" {
			return errors.New("cleanup requires store and upload")
		}
		return workerstaging.RemoveWindowsUpload(c.store, c.upload)
	case "remove-pin":
		if c.store == "" || c.root == "" {
			return errors.New("remove-pin requires store and root")
		}
		return workerstaging.RemoveWindowsWorkerPin(c.store, c.root)
	case "promote":
		if c.upload == "" || c.root == "" {
			return errors.New("promote requires upload and root")
		}
		return workerstaging.PromoteWindowsWorker(c.upload, c.root)
	case "collect":
		if c.store == "" {
			return errors.New("collect requires store")
		}
		return workerstaging.CollectWindowsWorkers(c.store, time.Now())
	default:
		return errors.New("unknown Windows worker store operation")
	}
}
