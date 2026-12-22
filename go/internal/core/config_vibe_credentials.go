package core

import (
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
)

func (h *HarnessProfile) resolveVibeKey(name string) {
	if _, configured := h.Environment.Sources()[name]; configured {
		return
	}
	home, err := ExpandLocal(h.Home)
	if err != nil {
		home = h.Home
	}
	key, err := harnessDotenv(home, name, h.Kind)
	if err != nil {
		slog.Warn("Vibe profile key could not be read; using the process environment if it supplies a key", "home", home, "error", err)
	}
	if key != nil && strings.TrimSpace(*key) != "" {
		h.Environment.supply(name, *key)
		return
	}
	h.Environment.inherit(name)
	if err != nil && !h.SuppliesAPIKey(name) {
		h.Environment.refuse(name, err)
	}
}

// ReadVibeHomeKey reads the key saved in home. For login, it also verifies
// that an existing destination is a regular file before opening the browser.
func ReadVibeHomeKey(home string) (*string, error) {
	path := filepath.Join(home, harnessDotenvFile)
	if err := checkVibeDotenvDestination(path); err != nil {
		return nil, err
	}
	name, _ := HarnessKindVibe.APIKeyVariable()
	return harnessDotenv(home, name, HarnessKindVibe)
}

func checkVibeDotenvDestination(path string) error {
	info, err := os.Lstat(path)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return fmt.Errorf("%s is not a regular file", path)
	}
	return nil
}

// WriteVibeHomeKey updates only Vibe's key in its private dotenv file.
func WriteVibeHomeKey(home, key string) error {
	if strings.TrimSpace(key) == "" || strings.ContainsAny(key, "'\x00\r\n") {
		return errors.New("Vibe did not save a usable API key")
	}
	path := filepath.Join(home, harnessDotenvFile)
	if err := checkVibeDotenvDestination(path); err != nil {
		return err
	}
	data, err := readHarnessDotenv(path, HarnessKindVibe)
	if err != nil {
		return err
	}
	name, _ := HarnessKindVibe.APIKeyVariable()
	text := string(data)
	var updated strings.Builder
	assignment := name + "='" + key + "'"
	last := 0
	dotenvAssignments(text, func(entry dotenvAssignment) {
		if entry.key != name {
			return
		}
		updated.WriteString(text[last:entry.start])
		updated.WriteString(assignment)
		line := text[entry.start:entry.end]
		if strings.HasSuffix(line, "\r\n") {
			updated.WriteString("\r\n")
		} else if strings.HasSuffix(line, "\n") {
			updated.WriteByte('\n')
		}
		last = entry.end
	})
	updated.WriteString(text[last:])
	if last == 0 {
		end := "\n"
		if strings.Contains(text, "\r\n") {
			end = "\r\n"
		}
		if text != "" && !strings.HasSuffix(text, "\n") {
			updated.WriteString(end)
		}
		updated.WriteString(assignment)
		updated.WriteString(end)
	}
	if err := CreateOwnerOnlyDirectory(home); err != nil {
		return err
	}
	temporary, err := stageReplacement(path, []byte(updated.String()), LeftoverSecret)
	if err != nil {
		return err
	}
	if err := replaceFile(temporary, path); err != nil {
		RemoveLeftover(temporary, LeftoverSecret)
		return fmt.Errorf("replace %s: %w", path, err)
	}
	return SyncDirectory(home)
}
