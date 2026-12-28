package workerstaging

import (
	"errors"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// DSH applies one flat list in SDK then home order. Stage that list as the
// SDK patch so discovery, grant filtering, the reviewer and the worker all
// read the same rows. The worker still owns the final home policy layer.
func stageDshProfile(source, destination, sdkPath string) error {
	// A configured home may itself be a link. Resolve that trusted root
	// once, then confine every read below it to the opened directory.
	resolved, err := filepath.EvalSymlinks(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	profile, err := core.ConfinedDirOpenRoot(resolved)
	if err != nil || profile == nil {
		return err
	}
	defer profile.Close() //nolint:errcheck // directory handle
	stage, err := core.ConfinedDirOpenRoot(destination)
	if err != nil {
		return err
	}
	if stage == nil {
		return os.ErrNotExist
	}
	defer stage.Close() //nolint:errcheck // directory handle
	sdk := stagedDshSDK{stage, filepath.FromSlash(sdkPath)}

	// As in readiness, YAML files may be links within the profile. Scripts
	// and package trees still use the no-follow directory handles.
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return err
	}
	defer root.Close() //nolint:errcheck // directory handle
	patchFiles := core.DshProfilePatchFiles(resolved)
	sdkSource := filepath.Dir(filepath.FromSlash(patchFiles[0]))
	packages := dshPackages{profile, sdk, dshModuleRoots(sdkSource, sdk.path), make(map[string]bool)}
	combined := yaml.Node{Kind: yaml.SequenceNode}
	var original []byte
	rewrite := false
	for _, file := range patchFiles {
		patch := filepath.FromSlash(file)
		kind, data, err := core.ReadDshPatch(root, patch)
		if err != nil {
			return err
		}
		switch kind {
		case core.RegularFileAbsent:
			continue
		case core.RegularFileNotRegular:
			return fmt.Errorf("DSH patch %s is not a regular file", file)
		case core.RegularFileBytes:
		}
		rows, err := parseDshPatch(data)
		if err != nil {
			return fmt.Errorf("parse DSH patch %s: %w", file, err)
		}
		for entry, inserted := range dshEntries(rows) {
			if !inserted {
				continue
			}
			// DSH indexes the last insert for each id. A duplicate would
			// redirect the worker's policy patch away from its original row.
			if id := dshMember(entry, "id"); id != nil && (id.Value == "agent-instructions" || slices.Contains(core.DshNativeSubagentPluginRows, id.Value)) {
				return fmt.Errorf("DSH patch %s inserts another %q row; give the inserted plugin a unique id", file, id.Value)
			}
			name := dshMember(entry, "name")
			if name == nil || name.ShortTag() != "!!str" {
				continue
			}
			local, err := stageDshPlugin(profile, sdk, source, patch, name.Value)
			if err != nil {
				return fmt.Errorf("stage DSH plugin %q in %s: %w", name.Value, file, err)
			}
			if local == "" {
				if err := packages.stageInsert(name.Value); err != nil {
					return fmt.Errorf("stage DSH package %q in %s: %w", name.Value, file, err)
				}
			} else {
				name.Value = local
				rewrite = true
			}
		}
		rewrite = rewrite || original != nil
		original = data
		combined.Content = append(combined.Content, rows.Content...)
	}
	if err := packages.stageBundles(sdkSource); err != nil {
		return err
	}
	if original == nil {
		return nil
	}
	if rewrite {
		original, err = yaml.Marshal(&combined)
		if err != nil {
			return err
		}
	}
	return sdk.write(core.DshHomePatchFile, original)
}

// Anchor filesystem inserts beside their source patch as DSH does. Only
// transfer the named module, never its siblings. Keep distinct same-named
// modules from the two layers separate and independent of the target home.
func stageDshPlugin(profile *core.ConfinedDir, sdk stagedDshSDK, source, patch, name string) (string, error) {
	switch {
	case strings.HasPrefix(name, "file://"):
		path, ok := core.FileURLPath(name)
		if !ok || !filepath.IsAbs(path) {
			return "", fmt.Errorf("invalid local file URL")
		}
		name = path
	case strings.HasPrefix(name, "./"), strings.HasPrefix(name, "../"):
		name = filepath.Join(filepath.Dir(patch), name)
	case !filepath.IsAbs(name):
		return "", nil // DSH resolves package names on the target.
	}
	if filepath.IsAbs(name) {
		relative, err := filepath.Rel(profile.Path(), name)
		if err != nil || !filepath.IsLocal(relative) {
			relative, err = filepath.Rel(source, name)
		}
		if err != nil {
			return "", err
		}
		name = relative
	}
	if !filepath.IsLocal(name) {
		return "", fmt.Errorf("plugin must be inside the DSH profile")
	}
	for _, part := range strings.Split(filepath.ToSlash(name), "/") {
		if err := core.ValidateWorkerRootFileName(part); err != nil {
			return "", err
		}
	}
	switch strings.ToLower(filepath.Ext(name)) {
	case ".js", ".mjs", ".cjs", ".ts", ".mts", ".cts":
	default:
		return "", fmt.Errorf("expected a JavaScript or TypeScript module")
	}
	data, err := readDshFile(profile, name)
	if err != nil {
		return "", err
	}
	if data == nil {
		return "", os.ErrNotExist
	}
	target := filepath.Join("mj-plugins", name)
	if err := sdk.write(target, data); err != nil {
		return "", err
	}
	return "./" + filepath.ToSlash(target), nil
}

func readDshFile(root *core.ConfinedDir, relative string) ([]byte, error) {
	dir, name := filepath.Split(relative)
	parent, err := root.OpenDir(dir)
	if err != nil || parent == nil {
		return nil, err
	}
	defer parent.Close() //nolint:errcheck // directory handle
	return parent.ReadBytes(name)
}

// Create the SDK directory only when there is a file to stage.
type stagedDshSDK struct {
	stage *core.ConfinedDir
	path  string
}

func (sdk stagedDshSDK) write(relative string, data []byte) error {
	dir, name := filepath.Split(relative)
	parent, err := sdk.stage.CreateDirAll(filepath.Join(sdk.path, dir))
	if err != nil {
		return err
	}
	defer parent.Close() //nolint:errcheck // directory handle
	return parent.WriteAtomically(name, data, core.PublishReplace)
}

func parseDshPatch(data []byte) (*yaml.Node, error) {
	entries, err := core.DshPatchEntries(data)
	if err != nil {
		return nil, err
	}
	written := yaml.Node{Kind: yaml.SequenceNode, Content: entries}
	// Reject cycles before expanding aliases. Anchors belong to one file.
	var values any
	if err := written.Decode(&values); err != nil {
		return nil, err
	}
	return withoutAliases(&written), nil
}

func dshMember(node *yaml.Node, name string) *yaml.Node {
	for index := 0; node != nil && node.Kind == yaml.MappingNode && index+1 < len(node.Content); index += 2 {
		if node.Content[index].Value == name {
			return node.Content[index+1]
		}
	}
	return nil
}

// Only inserted rows and their group children load plugins. A name on a
// patch row is an assertion. An ordinary plugin's config is opaque data.
func dshEntries(rows *yaml.Node) iter.Seq2[*yaml.Node, bool] {
	return func(yield func(*yaml.Node, bool) bool) {
		var visit func(*yaml.Node, bool) bool
		visit = func(entries *yaml.Node, inserted bool) bool {
			if entries == nil || entries.Kind != yaml.SequenceNode {
				return true
			}
			for _, entry := range entries.Content {
				if !yield(entry, inserted) || !visit(dshMember(entry, "insert"), true) {
					return false
				}
				if group := dshMember(entry, "group"); group != nil && strings.EqualFold(group.Value, "true") && !visit(dshMember(entry, "config"), inserted) {
					return false
				}
			}
			return true
		}
		visit(rows, false)
	}
}
