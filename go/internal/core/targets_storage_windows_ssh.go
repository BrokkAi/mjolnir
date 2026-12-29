package core

import (
	"bytes"
	"encoding/binary"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"
)

// Only cmd /u's environment lines are UTF-16LE. fsutil writes localized
// labels in the console code page, so read its byte counts by position.
func parseWindowsStorage(output []byte) (*string, []FilesystemSpace) {
	data, ok := bytes.CutPrefix(output, []byte("mj-windows-storage\r\n"))
	if !ok {
		return nil, nil
	}
	wide, data, ok := bytes.Cut(data, []byte("mj-drives="))
	if !ok || len(wide)%2 != 0 {
		return nil, nil
	}
	units := make([]uint16, len(wide)/2)
	if _, err := binary.Decode(wide, binary.LittleEndian, units); err != nil {
		return nil, nil
	}
	runes := utf16.Decode(units)
	env := string(runes)
	if !strings.HasSuffix(env, "\r\n") || !slices.Equal(utf16.Encode(runes), units) {
		return nil, nil
	}
	environment := make(map[string]string)
	for _, line := range targetsLines(env) {
		key, value, ok := strings.Cut(line, "=")
		if !ok || key == "" || strings.ContainsAny(line, "\x00\r") {
			return nil, nil
		}
		environment[key] = value
	}

	drives, data, ok := bytes.Cut(data, []byte("\r\n"))
	if !ok || len(drives)%2 != 0 {
		return nil, nil
	}
	aliases := make(map[string][]string)
	for len(drives) > 0 {
		if drives[0] < 'A' || drives[0] > 'Z' || drives[1] != ':' {
			return nil, nil
		}
		aliases[string(drives[:2])] = nil
		drives = drives[2:]
	}
	var home string
	for _, name := range []string{"USERPROFILE", "LOCALAPPDATA", "TEMP"} {
		path, ok := LookupEnvironmentForTarget(environment, name, SshHostOsWindows)
		drive := WindowsStorageDrive(path)
		if !ok || drive == "" {
			return nil, nil
		}
		if name == "USERPROFILE" {
			home = path
			aliases[drive] = nil
		} else {
			aliases[drive] = append(aliases[drive], "%"+name+"%")
		}
	}

	data, ok = bytes.CutSuffix(data, []byte("mj-end\r\n"))
	if !ok || !bytes.HasSuffix(data, []byte("\r\n")) {
		return nil, nil
	}
	var filesystems []FilesystemSpace
	lines := targetsLines(string(data))
	for len(lines) > 0 {
		raw, ok := strings.CutPrefix(lines[0], "mj-volume=")
		drive := WindowsStorageDrive(raw + `\`)
		paths, expected := aliases[drive]
		if !ok || len(raw) != 2 || !expected || len(lines) < 4 {
			return nil, nil
		}
		lines = lines[1:]
		var counts [3]uint64
		for i := range counts {
			_, value, found := strings.Cut(lines[i], ":")
			exact, _, _ := strings.Cut(value, "(")
			digits := windowsByteGrouping.Replace(exact)
			count, err := strconv.ParseUint(digits, 10, 64)
			if !found || err != nil {
				return nil, nil
			}
			counts[i] = count
		}
		free, total, available := counts[0], counts[1], counts[2]
		if total == 0 || free > total || available > free {
			return nil, nil
		}
		mount := drive + `\`
		placeMeasuredPath(&filesystems, FilesystemSpace{
			Mount: mount, Paths: append([]string{mount}, paths...), TotalBytes: total,
			AvailableBytes: available, QuotaLimited: available < free,
		})
		lines = lines[3:]
		for len(lines) > 0 && !strings.HasPrefix(lines[0], "mj-") {
			lines = lines[1:]
		}
	}
	// A partial probe must not release a hold on a missing drive.
	if len(filesystems) != len(aliases) {
		return nil, nil
	}
	return &home, filesystems
}

var windowsByteGrouping = strings.NewReplacer(",", "", ".", "", "'", "", " ", "", "\t", "", "\u00a0", "", "\u202f", "", "\xa0", "", "\xff", "")
