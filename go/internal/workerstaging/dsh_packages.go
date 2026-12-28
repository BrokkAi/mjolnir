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
	roots       []dshPaths
	staged      map[string]bool // installed source paths
}

func (p dshPackages) stageBundles(sdkSource string) ([]dshLayer, error) {
	var manifest struct {
		Dsh struct{ Profile struct{ Bundles []string } }
	}
	for _, name := range core.DshSdkMetadataFiles() {
		data, err := readDshFile(p.source, filepath.Join(sdkSource, name))
		if err != nil {
			return nil, err
		}
		if data == nil {
			continue
		}
		if name == "package.json" {
			if err := json.Unmarshal(data, &manifest); err != nil {
				return nil, fmt.Errorf("read DSH sdk package.json: %w", err)
			}
		}
		if err := p.destination.write(name, data); err != nil {
			return nil, err
		}
	}
	var layers []dshLayer
	for _, name := range manifest.Dsh.Profile.Bundles {
		// Installation bundles win over profile copies. Only these optional
		// bundles in the pin introduce groups that can receive inserts.
		if id := dshInstalledGroups[name]; id != "" {
			layers = append(layers, dshLayer{installedGroup: id})
			continue
		}
		if name == "@deepseek-ai/dsh-base" || name == "@deepseek-ai/dsh-sdk-app" || strings.HasPrefix(name, "node:") {
			continue
		}
		pkg, err := p.stage(name, p.roots, false)
		if err != nil {
			return nil, err
		}
		if pkg == nil {
			continue
		}
		bundle, err := p.bundleLayers(*pkg)
		if err != nil {
			return nil, err
		}
		layers = append(layers, bundle...)
	}
	return layers, nil
}

var dshInstalledGroups = map[string]string{
	"@deepseek-ai/dsh-experimental-session-search":  "optional-session-search",
	"@deepseek-ai/dsh-experimental-ralph-bundle":    "optional-ralph",
	"@deepseek-ai/dsh-experimental-terminal-bundle": "optional-persistent-terminals",
}

// A selected bundle may already have been copied as an ordinary dependency.
// Only the SDK's bundle list activates its patches.
func (p dshPackages) bundleLayers(pkg dshPaths) ([]dshLayer, error) {
	file := filepath.Join(pkg.target, "package.json")
	data, err := readDshFile(p.destination.stage, file)
	if err != nil {
		return nil, err
	}
	var manifest struct {
		Dsh struct {
			Bundle struct{ Patch json.RawMessage }
		}
	}
	if err := json.Unmarshal(data, &manifest); err != nil {
		return nil, fmt.Errorf("read %s: %w", file, err)
	}
	raw := manifest.Dsh.Bundle.Patch
	if raw == nil {
		return nil, nil
	}
	var paths []string
	if raw[0] == '"' {
		paths = make([]string, 1)
		err = json.Unmarshal(raw, &paths[0])
	} else {
		err = json.Unmarshal(raw, &paths)
	}
	if err != nil {
		return nil, fmt.Errorf("read %s dsh.bundle.patch: %w", file, err)
	}
	var layers []dshLayer
	for _, path := range paths {
		if err := validateDshPath(path); err != nil {
			return nil, fmt.Errorf("invalid DSH bundle patch %q in %s: %w", path, file, err)
		}
		patch := pkg.child(path)
		data, err := readDshFile(p.destination.stage, patch.target)
		if err != nil {
			return nil, err
		}
		if data == nil {
			return nil, fmt.Errorf("missing DSH bundle patch %s", patch.target)
		}
		rows, err := parseDshProfilePatch(patch.target, data)
		if err != nil {
			return nil, err
		}
		layers = append(layers, dshLayer{dshPaths: patch, rows: rows})
	}
	return layers, nil
}

type dshPaths struct {
	source, target string
}

func (p dshPaths) child(name string) dshPaths {
	return dshPaths{filepath.Join(p.source, name), filepath.Join(p.target, name)}
}

// DSH resolves bare names from one SDK base, even for home inserts. Mirror
// the ancestor hierarchy so each package can find its own dependency versions.
func dshModuleRoots(source, target string) []dshPaths {
	var roots []dshPaths
	for {
		roots = append(roots, dshPaths{source, target}.child("node_modules"))
		if source == "." {
			return roots
		}
		source, target = filepath.Dir(source), filepath.Dir(target)
	}
}

func (p dshPackages) stageInsert(name string) error {
	if strings.HasPrefix(name, "node:") || strings.HasPrefix(name, "cordis:") {
		return nil
	}
	_, err := p.stage(name, p.roots, true)
	return err
}

// Search the declaring package's node_modules first, then each enclosing
// installation. Track paths because nested packages can have different versions.
func (p dshPackages) stage(name string, roots []dshPaths, allowSubpath bool) (*dshPaths, error) {
	parts := strings.Split(name, "/")
	count := 1
	if strings.HasPrefix(name, "@") {
		count++
	}
	if len(parts) < count || (!allowSubpath && len(parts) != count) {
		return nil, fmt.Errorf("invalid DSH dependency %q", name)
	}
	for i, part := range parts {
		if err := core.ValidateWorkerRootFileName(part); err != nil {
			return nil, err
		}
		if i < count && (strings.HasPrefix(part, ".") || strings.EqualFold(part, "node_modules")) {
			return nil, fmt.Errorf("invalid DSH package %q", name)
		}
	}
	name = filepath.Join(parts[:count]...)
	for i, root := range roots {
		pkg := root.child(name)
		path := pkg.source
		if p.staged[path] {
			return &pkg, nil
		}
		dir, err := p.source.OpenDir(path)
		if err != nil {
			return nil, err
		}
		if dir == nil {
			continue
		}
		manifest, err := dir.ReadBytes("package.json")
		if err == nil && manifest != nil {
			err = copyDshPackage(dir, p.destination.stage, pkg.target)
		}
		dir.Close() //nolint:errcheck // read-only handle
		if err != nil {
			return nil, err
		}
		if manifest == nil {
			continue
		}
		var deps struct {
			Dependencies, PeerDependencies, OptionalDependencies map[string]json.RawMessage
		}
		if err := json.Unmarshal(manifest, &deps); err != nil {
			return nil, fmt.Errorf("read %s/package.json: %w", path, err)
		}
		p.staged[path] = true
		nested := pkg.child("node_modules")
		search := append([]dshPaths{nested}, roots[i:]...)
		for _, group := range []map[string]json.RawMessage{deps.Dependencies, deps.PeerDependencies, deps.OptionalDependencies} {
			for dep := range group {
				if _, err := p.stage(dep, search, false); err != nil {
					return nil, err
				}
			}
		}
		return &pkg, nil
	}
	return nil, nil // DSH handles packages that aren't installed locally.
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
