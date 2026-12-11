//go:build windows

package workerbin

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/worker"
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
	case "link":
		if c.store == "" || c.digest == "" || c.root == "" {
			return errors.New("link requires store, digest and root")
		}
		live, err := sweepNames()
		if err != nil {
			return err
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

	case "probe", "exit-record":
		if c.root == "" {
			return errors.New("record read requires root")
		}
		record := func(name string) ([]byte, error) {
			body, err := workerstaging.WindowsReadFile(filepath.Join(c.root, name))
			if errors.Is(err, os.ErrNotExist) || (err == nil && len(body) == 0) {
				return []byte("null"), nil
			}
			return body, err
		}
		exit, err := record(core.WorkerExitFile)
		if err != nil {
			return err
		}
		if c.operation == "exit-record" {
			_, err = os.Stdout.Write(exit)
			return err
		}
		startup, err := record(core.WorkerStartupFile)
		if err != nil {
			return err
		}
		pid, present, err := worker.Holder(c.root)
		if err != nil {
			return err
		}
		holder := ""
		if present {
			holder = strconv.FormatUint(uint64(pid), 10)
		}
		_, err = fmt.Fprintf(os.Stdout, `{"startup":%s,"exit":%s,"pids":[%s]}`, startup, exit, holder)
		return err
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
