//go:build windows

package workerbin

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/workerstaging"
)

func windowsWorkerStore(c workerCommandWindowsStore) error {
	sweepNames := func() ([]string, error) {
		if c.sweepRoot == "" {
			return nil, nil
		}
		var live []string
		if err := json.NewDecoder(os.Stdin).Decode(&live); err != nil {
			return nil, err
		}
		return live, nil
	}

	switch c.operation {
	case "verify", "ensure", "publish":
		if c.digest == "" {
			return errors.New("verify requires expected digest")
		}
		matches, err := workerstaging.WindowsWorkerSelfMatches(c.digest)
		if err != nil {
			return err
		}
		if !matches {
			return errWindowsWorkerDigestMismatch
		}
		if c.operation == "verify" {
			return nil
		}
		if c.operation == "ensure" {
			if c.store == "" {
				return errors.New("ensure requires store")
			}
			return workerstaging.EnsureWindowsStoreEntry(c.store, c.digest)
		}
		if c.store == "" || c.upload == "" || c.digest == "" {
			return errors.New("publish requires store, upload and digest")
		}
		live, err := sweepNames()
		if err != nil {
			return err
		}
		return workerstaging.PublishAndLinkWindowsWorkerWithSweep(c.store, c.upload, c.digest, c.root, c.sweepRoot, live)
	case "link", "try-link":
		if c.store == "" || c.digest == "" || c.root == "" {
			return errors.New("link requires store, digest and root")
		}
		live, err := sweepNames()
		if err != nil {
			return err
		}
		if c.operation == "try-link" {
			return workerstaging.TryLinkWindowsWorkerWithSweep(c.store, c.digest, c.root, c.sweepRoot, live)
		}
		return workerstaging.LinkWindowsWorkerWithSweep(c.store, c.digest, c.root, c.sweepRoot, live)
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

	case "digest":
		if c.root == "" {
			return errors.New("digest requires root")
		}
		digest, err := workerstaging.WindowsFileDigest(c.root)
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(os.Stdout, digest)
		return err
	case "collect":
		if c.store == "" {
			return errors.New("collect requires store")
		}
		return workerstaging.CollectWindowsWorkers(c.store, time.Now())
	default:
		return errors.New("unknown Windows worker store operation")
	}
}
