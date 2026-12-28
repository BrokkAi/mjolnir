package workerstaging

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func stageDshPackages(profile *core.ConfinedDir, sdkSource string, sdk stagedDshSDK, names []string) error {
	source, err := profile.OpenDir(sdkSource)
	if err != nil || source == nil {
		return err
	}
	defer source.Close() //nolint:errcheck // read-only handle
	data, err := source.ReadBytes("package.json")
	if err != nil {
		return err
	}
	if data != nil {
		var manifest struct {
			Dsh struct{ Profile struct{ Bundles []string } }
		}
		if err := json.Unmarshal(data, &manifest); err != nil {
			return fmt.Errorf("read DSH sdk package.json: %w", err)
		}
		if err := sdk.write("package.json", data); err != nil {
			return err
		}
		names = append(names, manifest.Dsh.Profile.Bundles...)
	}

	packages := dshPackages{source, sdk, make(map[string]bool)}
	for _, name := range names {
		if strings.HasPrefix(name, "node:") {
			continue
		}
		if err := packages.stage(name, []string{"node_modules"}, true); err != nil {
			return err
		}
	}
	return nil
}

type dshPackages struct {
	source      *core.ConfinedDir
	destination stagedDshSDK
	staged      map[string]bool
}

// Search the declaring package's node_modules first, then each enclosing
// installation. Track paths because nested packages can have different versions.
func (p dshPackages) stage(name string, roots []string, allowSubpath bool) error {
	parts := strings.Split(name, "/")
	count := 1
	if strings.HasPrefix(name, "@") {
		count++
	}
	if len(parts) < count || (!allowSubpath && len(parts) != count) {
		return fmt.Errorf("invalid DSH dependency %q", name)
	}
	for i, part := range parts {
		if err := core.ValidateWorkerRootFileName(part); err != nil {
			return err
		}
		if i < count && (strings.HasPrefix(part, ".") || strings.EqualFold(part, "node_modules")) {
			return fmt.Errorf("invalid DSH package %q", name)
		}
	}
	name = filepath.Join(parts[:count]...)
	for i, root := range roots {
		path := filepath.Join(root, name)
		if p.staged[path] {
			return nil
		}
		dir, err := p.source.OpenDir(path)
		if err != nil {
			return err
		}
		if dir == nil {
			continue
		}
		manifest, err := dir.ReadBytes("package.json")
		if err == nil && manifest != nil {
			err = copyDshPackage(dir, p.destination, path, manifest)
		}
		dir.Close() //nolint:errcheck // read-only handle
		if err != nil {
			return err
		}
		if manifest == nil {
			continue
		}
		var pkg struct {
			Dependencies, PeerDependencies, OptionalDependencies map[string]json.RawMessage
		}
		if err := json.Unmarshal(manifest, &pkg); err != nil {
			return fmt.Errorf("read %s/package.json: %w", path, err)
		}
		p.staged[path] = true
		search := append([]string{filepath.Join(path, "node_modules")}, roots[i:]...)
		for _, deps := range []map[string]json.RawMessage{pkg.Dependencies, pkg.PeerDependencies, pkg.OptionalDependencies} {
			for dep := range deps {
				if err := p.stage(dep, search, false); err != nil {
					return err
				}
			}
		}
		return nil
	}
	return nil // DSH handles packages that aren't installed locally.
}

func copyDshPackage(source *core.ConfinedDir, destination stagedDshSDK, path string, manifest []byte) error {
	entries, err := source.Entries()
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if err := core.ValidateWorkerRootFileName(entry.Name); err != nil {
			return err
		}
		switch strings.ToLower(entry.Name) {
		case "node_modules", ".git", ".npmrc", ".env":
			continue
		}
		target := filepath.Join(path, entry.Name)
		switch entry.Kind {
		case core.EntryKindDirectory:
			child, err := source.OpenDir(entry.Name)
			if err != nil {
				return err
			}
			if child == nil {
				return fmt.Errorf("DSH package directory disappeared: %s", target)
			}
			err = copyDshPackage(child, destination, target, nil)
			child.Close() //nolint:errcheck // read-only handle
			if err != nil {
				return err
			}
		case core.EntryKindFile:
			data := manifest
			if entry.Name != "package.json" || data == nil {
				data, err = source.ReadBytes(entry.Name)
			}
			if err != nil {
				return err
			}
			if data == nil {
				return fmt.Errorf("DSH package file disappeared: %s", target)
			}
			if err := destination.write(target, data); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsafe DSH package entry %s", target)
		}
	}
	return nil
}
