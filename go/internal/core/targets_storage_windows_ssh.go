package core

import (
	"errors"
	"math"
	"slices"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Keep SystemRoot unique and last, even if it is also a requested path.
// Its record distinguishes missing operands from a short stream on exit 123.
func windowsStorageBatch(paths []string, login map[string]string) ([]byte, func(CommandOutput) (HostStorageSample, error), error) {
	home, end := login["USERPROFILE"], login["SYSTEMROOT"]
	valid := func(path string) bool {
		return path != "" && utf8.ValidString(path) && !strings.ContainsAny(path, "\x00\t\r\n")
	}
	if !valid(end) || !valid(home) {
		return nil, nil, errors.New("invalid Windows storage login paths")
	}
	type request struct {
		aliases    []string
		candidates []string
	}
	var requests []request
	seen := map[string]bool{end: true}
	var operands []string
	for _, path := range paths {
		r := request{aliases: []string{path}}
		absolute := windowsStoragePath(path, login)
		if valid(absolute) {
			if absolute != path {
				r.aliases = append(r.aliases, absolute)
			}
			for candidate := absolute; ; {
				r.candidates = append(r.candidates, candidate)
				if !seen[candidate] {
					operands = append(operands, candidate)
					seen[candidate] = true
				}
				parent := ParentForSSH(SshHostOsWindows, candidate)
				if parent == candidate {
					break
				}
				candidate = parent
			}
		}
		requests = append(requests, r)
	}
	operands = append(operands, end)
	parse := func(out CommandOutput) (HostStorageSample, error) {
		rows, err := windowsStorageRows(operands, out)
		if err != nil {
			return HostStorageSample{}, err
		}
		sample := HostStorageSample{Home: &home}
		for _, r := range requests {
			i := slices.IndexFunc(r.candidates, func(path string) bool { _, ok := rows[path]; return ok })
			if i < 0 {
				for _, alias := range r.aliases {
					if !slices.Contains(sample.UnmeasuredPaths, alias) {
						sample.UnmeasuredPaths = append(sample.UnmeasuredPaths, alias)
					}
				}
				continue
			}
			space := rows[r.candidates[i]]
			if space.Mount == "" {
				// A zero ID cannot establish that two paths share a volume.
				space.Mount = r.candidates[0]
			}
			space.Paths = slices.Clone(r.aliases)
			placeMeasuredPath(&sample.Filesystems, space)
		}
		if len(sample.Filesystems) == 0 {
			return HostStorageSample{}, errors.New("no requested Windows storage paths measured")
		}
		return sample, nil
	}
	return []byte(strings.Join(operands, "\x00") + "\x00"), parse, nil
}

// xargs preserves operand order. stat omits failed operands and xargs
// reports 123 when one or more invocations returned a nonzero status.
func windowsStorageRows(operands []string, out CommandOutput) (map[string]FilesystemSpace, error) {
	if out.Status != 0 && out.Status != 123 {
		return nil, errors.New("Windows storage probe failed")
	}
	rows := make(map[string]FilesystemSpace)
	next := 0
	data, terminated := strings.CutSuffix(string(out.Stdout), "\x00")
	invalid := errors.New("invalid Windows storage probe response")
	for record := range strings.SplitSeq(data, "\x00") {
		fields := strings.Split(record, "\t")
		if len(fields) != 6 {
			return nil, invalid
		}
		for next < len(operands) && operands[next] != fields[0] {
			next++
		}
		if next == len(operands) {
			return nil, invalid
		}
		space, ok := windowsStorageSpace(fields)
		if !ok {
			return nil, invalid
		}
		rows[fields[0]] = space
		next++
	}
	if !terminated || next != len(operands) || (out.Status == 123) != (len(rows) < len(operands)) {
		return nil, invalid
	}
	return rows, nil
}

// stat -f reports name, filesystem ID, block size, total, free and
// caller-available blocks. Free can exceed a quota-limited caller's total.
func windowsStorageSpace(fields []string) (FilesystemSpace, bool) {
	id, err := strconv.ParseUint(fields[1], 16, 64)
	if err != nil {
		return FilesystemSpace{}, false
	}
	var counts [4]uint64
	for i, field := range fields[2:] {
		counts[i], err = strconv.ParseUint(field, 10, 64)
		if err != nil {
			return FilesystemSpace{}, false
		}
	}
	size, total, free, available := counts[0], counts[1], counts[2], counts[3]
	if size == 0 || total == 0 || total > math.MaxUint64/size || available > total || available > free {
		return FilesystemSpace{}, false
	}
	space := FilesystemSpace{TotalBytes: size * total, AvailableBytes: size * available, QuotaLimited: available < free}
	if id != 0 {
		space.Mount = "volume " + strconv.FormatUint(id, 16)
		path := WindowsPathWithoutVerbatimPrefix(fields[0])
		if strings.HasPrefix(path, `\\`) {
			share := strings.TrimRight(path[:windowsTargetRootLength(path)], `\`)
			space.Mount = strings.ToLower(share) + " " + space.Mount
		}
	}
	return space, true
}
