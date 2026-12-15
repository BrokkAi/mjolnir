//go:build linux || darwin

package worker

import (
	"bytes"
	"fmt"
	"strconv"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// With +D, lsof can report unmatched files (status 1) alongside actual
// holders. Only a quiet, empty scan establishes that there are none.
func classifyDarwinLsofHolders(checkout string, exitCode int, stdout, stderr []byte) ([]string, error) {
	detail := strings.TrimSpace(core.LossyUTF8(stderr))
	if exitCode == 0 || exitCode == 1 {
		holders, err := parseDarwinLsofHolders(stdout)
		if err != nil {
			return nil, fmt.Errorf("cannot check open files in %s: %w", checkout, err)
		}
		if len(holders) > 0 || detail == "" {
			return holders, nil
		}
	} else if detail == "" {
		detail = fmt.Sprintf("lsof exited with status %d", exitCode)
	}
	return nil, fmt.Errorf("cannot check open files in %s: %s", checkout, detail)
}

func parseDarwinLsofHolders(stdout []byte) ([]string, error) {
	var order []uint64
	commands := make(map[uint64]string)
	var pid uint64
	for line := range bytes.SplitSeq(stdout, []byte("\n")) {
		line = bytes.TrimSuffix(line, []byte("\r"))
		if len(line) == 0 {
			continue
		}
		tag := line[0]
		if tag == 'p' {
			id, err := strconv.ParseUint(string(line[1:]), 10, 32)
			if err != nil || id == 0 {
				return nil, fmt.Errorf("invalid lsof PID %q", line[1:])
			}
			pid = id
			if _, seen := commands[pid]; !seen {
				order = append(order, pid)
				commands[pid] = ""
			}
			continue
		}
		// Apple lsof may include file fields (f) even with -Fpc.
		if pid == 0 || !(tag >= 'a' && tag <= 'z' || tag >= 'A' && tag <= 'Z') {
			return nil, fmt.Errorf("unexpected lsof field %q", tag)
		}
		if tag == 'c' && commands[pid] == "" {
			commands[pid] = core.LossyUTF8(line[1:])
		}
	}
	var holders []string
	for _, id := range order {
		holder := strconv.FormatUint(id, 10)
		if command := commands[id]; command != "" {
			holder += " " + command
		}
		holders = append(holders, holder)
	}
	return holders, nil
}
