package workerstaging

import (
	"encoding/json"
	"fmt"
	"path/filepath"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

type dshPackages struct {
	source      *core.ConfinedDir
	destination stagedDshSDK
	roots       []dshModuleRoot
	staged      map[string]bool // installed source paths
}

func (p dshPackages) stageBundles(sdkSource string) error {
	var manifest struct {
		Dsh struct{ Profile struct{ Bundles []string } }
	}
	for _, name := range core.DshSdkMetadataFiles() {
		data, err := readDshFile(p.source, filepath.Join(sdkSource, name))
		if err != nil {
			return err
		}
		if data == nil {
			continue
		}
		if name == "package.json" {
			if err := json.Unmarshal(data, &manifest); err != nil {
				return fmt.Errorf("read DSH sdk package.json: %w", err)
			}
		}
		if err := p.destination.write(name, data); err != nil {
			return err
		}
	}
	for _, name := range manifest.Dsh.Profile.Bundles {
		if err := p.stageInsert(name); err != nil {
			return err
		}
	}
	return nil
}

type dshModuleRoot struct {
	source, target string
}

// DSH resolves bare names from one SDK base, even for home inserts. Mirror
// the ancestor hierarchy so each package can find its own dependency versions.
func dshModuleRoots(source, target string) []dshModuleRoot {
	var roots []dshModuleRoot
	for {
		roots = append(roots, dshModuleRoot{filepath.Join(source, "node_modules"), filepath.Join(target, "node_modules")})
		if source == "." {
			return roots
		}
		source, target = filepath.Dir(source), filepath.Dir(target)
	}
}

func (p dshPackages) stageInsert(name string) error {
	if strings.HasPrefix(name, "node:") {
		return nil
	}
	return p.stage(name, p.roots, true)
}

// Search the declaring package's node_modules first, then each enclosing
// installation. Track paths because nested packages can have different versions.
func (p dshPackages) stage(name string, roots []dshModuleRoot, allowSubpath bool) error {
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
		path := filepath.Join(root.source, name)
		target := filepath.Join(root.target, name)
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
			err = copyDshPackage(dir, p.destination.stage, target)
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
		nested := dshModuleRoot{filepath.Join(path, "node_modules"), filepath.Join(target, "node_modules")}
		search := append([]dshModuleRoot{nested}, roots[i:]...)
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

func copyDshPackage(source, destination *core.ConfinedDir, path string) error {
	entries, err := source.Entries()
	if err != nil {
		return err
	}
	out, err := destination.CreateDirAll(path)
	if err != nil {
		return err
	}
	defer out.Close() //nolint:errcheck // directory handle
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
			err = copyDshPackage(child, destination, target)
			child.Close() //nolint:errcheck // read-only handle
			if err != nil {
				return err
			}
		case core.EntryKindFile:
			if err := source.CopyRegularFileTo(entry.Name, out); err != nil {
				return err
			}
		default:
			return fmt.Errorf("unsafe DSH package entry %s", target)
		}
	}
	return nil
}
