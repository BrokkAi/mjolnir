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
	staged      map[string]string // destination package to source package
}

func (p dshPackages) stageBundles(sdkSource string) error {
	data, err := readDshFile(p.source, filepath.Join(sdkSource, "package.json"))
	if err != nil || data == nil {
		return err
	}
	var manifest struct {
		Dsh struct{ Profile struct{ Bundles []string } }
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("read DSH sdk package.json: %w", err)
	}
	if err := p.destination.write("package.json", data); err != nil {
		return err
	}
	for _, name := range manifest.Dsh.Profile.Bundles {
		if err := p.stageInsert(name, sdkSource); err != nil {
			return err
		}
	}
	return nil
}

type dshModuleRoot struct {
	source, target string
}

// Search from the originating patch up to the profile boundary. The two
// patches share one SDK module directory after composition.
func (p dshPackages) stageInsert(name, dir string) error {
	if strings.HasPrefix(name, "node:") {
		return nil
	}
	var roots []dshModuleRoot
	for {
		roots = append(roots, dshModuleRoot{filepath.Join(dir, "node_modules"), "node_modules"})
		if dir == "." {
			break
		}
		dir = filepath.Dir(dir)
	}
	return p.stage(name, roots, true)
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
		if p.staged[target] == path {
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
			if previous := p.staged[target]; previous != "" {
				err = fmt.Errorf("DSH packages %s and %s both require %s in the staged SDK", previous, path, target)
			} else {
				err = copyDshPackage(dir, p.destination, target)
			}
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
		p.staged[target] = path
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

func copyDshPackage(source *core.ConfinedDir, destination stagedDshSDK, path string) error {
	entries, err := source.Entries()
	if err != nil {
		return err
	}
	out, err := destination.stage.CreateDirAll(filepath.Join(destination.path, path))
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
