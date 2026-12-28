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
		// DSH always loads its base bundle from the pinned installation.
		if name == "@deepseek-ai/dsh-base" || strings.HasPrefix(name, "node:") {
			continue
		}
		target, err := p.stage(name, p.roots, false)
		if err != nil {
			return err
		}
		if target == "" {
			continue
		}
		if err := p.validateBundle(target); err != nil {
			return err
		}
	}
	return nil
}

// A selected bundle may already have been copied as an ordinary dependency.
// Only the SDK's bundle list activates its patches.
func (p dshPackages) validateBundle(target string) error {
	file := filepath.Join(target, "package.json")
	data, err := readDshFile(p.destination.stage, file)
	if err != nil {
		return err
	}
	var manifest struct {
		Dsh struct {
			Bundle struct{ Patch json.RawMessage }
		}
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return fmt.Errorf("read %s: %w", file, err)
	}
	raw := manifest.Dsh.Bundle.Patch
	if raw == nil {
		return nil
	}
	var paths []string
	if raw[0] == '"' {
		paths = make([]string, 1)
		err = json.Unmarshal(raw, &paths[0])
	} else {
		err = json.Unmarshal(raw, &paths)
	}
	if err != nil {
		return fmt.Errorf("read %s dsh.bundle.patch: %w", file, err)
	}
	for _, path := range paths {
		if err := validateDshPath(path); err != nil {
			return fmt.Errorf("invalid DSH bundle patch %q in %s: %w", path, file, err)
		}
		patch := filepath.Join(target, path)
		data, err := readDshFile(p.destination.stage, patch)
		if err != nil {
			return err
		}
		if data == nil {
			return fmt.Errorf("missing DSH bundle patch %s", patch)
		}
		if _, err := parseDshProfilePatch(patch, data); err != nil {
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
	_, err := p.stage(name, p.roots, true)
	return err
}

// Search the declaring package's node_modules first, then each enclosing
// installation. Track paths because nested packages can have different versions.
func (p dshPackages) stage(name string, roots []dshModuleRoot, allowSubpath bool) (string, error) {
	parts := strings.Split(name, "/")
	count := 1
	if strings.HasPrefix(name, "@") {
		count++
	}
	if len(parts) < count || (!allowSubpath && len(parts) != count) {
		return "", fmt.Errorf("invalid DSH dependency %q", name)
	}
	for i, part := range parts {
		if err := core.ValidateWorkerRootFileName(part); err != nil {
			return "", err
		}
		if i < count && (strings.HasPrefix(part, ".") || strings.EqualFold(part, "node_modules")) {
			return "", fmt.Errorf("invalid DSH package %q", name)
		}
	}
	name = filepath.Join(parts[:count]...)
	for i, root := range roots {
		path := filepath.Join(root.source, name)
		target := filepath.Join(root.target, name)
		if p.staged[path] {
			return target, nil
		}
		dir, err := p.source.OpenDir(path)
		if err != nil {
			return "", err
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
			return "", err
		}
		if manifest == nil {
			continue
		}
		var pkg struct {
			Dependencies, PeerDependencies, OptionalDependencies map[string]json.RawMessage
		}
		if err := json.Unmarshal(manifest, &pkg); err != nil {
			return "", fmt.Errorf("read %s/package.json: %w", path, err)
		}
		p.staged[path] = true
		nested := dshModuleRoot{filepath.Join(path, "node_modules"), filepath.Join(target, "node_modules")}
		search := append([]dshModuleRoot{nested}, roots[i:]...)
		for _, deps := range []map[string]json.RawMessage{pkg.Dependencies, pkg.PeerDependencies, pkg.OptionalDependencies} {
			for dep := range deps {
				if _, err := p.stage(dep, search, false); err != nil {
					return "", err
				}
			}
		}
		return target, nil
	}
	return "", nil // DSH handles packages that aren't installed locally.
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
