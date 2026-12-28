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

// Bundle layers stay at their staged paths. Only the two user layers
// (no target path) are combined into the staged SDK patch.
type dshLayer struct {
	dshPaths
	rows           *yaml.Node
	installedGroup string
}

// DSH applies one flat list in SDK then home order. Stage that list as the
// SDK patch so discovery, grant filtering, the reviewer and the worker all
// read the same rows. The worker still owns the final home policy layer.
func stageDshProfile(source, destination, sdkPath string) ([]profileGrantFile, error) {
	// A configured home may itself be a link. Resolve that trusted root
	// once, then confine every read below it to the opened directory.
	resolved, err := filepath.EvalSymlinks(source)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	profile, err := core.ConfinedDirOpenRoot(resolved)
	if err != nil || profile == nil {
		return nil, err
	}
	defer profile.Close() //nolint:errcheck // directory handle
	stage, err := core.ConfinedDirOpenRoot(destination)
	if err != nil {
		return nil, err
	}
	if stage == nil {
		return nil, os.ErrNotExist
	}
	defer stage.Close() //nolint:errcheck // directory handle
	sdk := stagedDshSDK{stage, filepath.FromSlash(sdkPath)}

	// As in readiness, YAML files may be links within the profile. Scripts
	// and package trees still use the no-follow directory handles.
	root, err := os.OpenRoot(resolved)
	if err != nil {
		return nil, err
	}
	defer root.Close() //nolint:errcheck // directory handle
	patchFiles := core.DshProfilePatchFiles(resolved)
	sdkSource := filepath.Dir(filepath.FromSlash(patchFiles[0]))
	packages := dshPackages{profile, sdk, dshModuleRoots(sdkSource, sdk.path), make(map[string]bool)}
	layers, err := packages.stageBundles(sdkSource)
	if err != nil {
		return nil, err
	}
	var original []byte
	rewrite := false
	for _, file := range patchFiles {
		patch := filepath.FromSlash(file)
		kind, data, err := core.ReadDshPatch(root, patch)
		if err != nil {
			return nil, err
		}
		switch kind {
		case core.RegularFileAbsent:
			continue
		case core.RegularFileNotRegular:
			return nil, fmt.Errorf("DSH patch %s is not a regular file", file)
		case core.RegularFileBytes:
		}
		rows, err := parseDshProfilePatch(file, data)
		if err != nil {
			return nil, err
		}
		layers = append(layers, dshLayer{dshPaths: dshPaths{source: patch}, rows: rows})
		rewrite = original != nil
		original = data
	}

	inserts := make(dshInserts)
	combined := yaml.Node{Kind: yaml.SequenceNode}
	var grants []profileGrantFile
	for _, layer := range layers {
		if layer.installedGroup != "" {
			inserts[layer.installedGroup] = dshInsert{name: "cordis:group", group: true}
			continue
		}
		changed, err := inserts.apply(layer, source, packages)
		if err != nil {
			return nil, err
		}
		if layer.target != "" {
			grants = append(grants, profileGrantFile{layer.target, omitDshWritableRoots})
			continue
		}
		rewrite = rewrite || changed
		combined.Content = append(combined.Content, layer.rows.Content...)
	}
	if original == nil {
		return grants, nil
	}
	if rewrite {
		original, err = yaml.Marshal(&combined)
		if err != nil {
			return nil, err
		}
	}
	return grants, sdk.write(core.DshHomePatchFile, original)
}

// DSH indexes the last row with each id, in bundle, SDK and home order.
type dshInsert struct {
	name        string
	group, file bool
}

type dshInserts map[string]dshInsert

// Process only top-level patches. A failed insert contributes neither
// assets nor ids. Children of a successful group are indexed in place.
func (inserts dshInserts) apply(layer dshLayer, source string, packages dshPackages) (bool, error) {
	rewrite := false
	for _, patch := range layer.rows.Content {
		id := dshString(patch, "id")
		target, known := inserts[id]
		insert := dshMember(patch, "insert")
		if insert == nil {
			assertion := dshString(patch, "name")
			if !known || (assertion != "" && assertion != target.name) {
				continue
			}
			// DSH anchors inserted paths but compares assertions literally.
			// Clear only a proven match before its URL changes on transfer.
			if layer.target == "" && assertion != "" && target.file {
				dshMember(patch, "name").SetString("")
				rewrite = true
			}
			if dshMember(patch, "group") != nil {
				target.group = dshGroup(patch)
				inserts[id] = target
			}
			continue
		}
		if id != "" && !target.group {
			continue
		}
		for entry := range dshGroupRows(insert) {
			name := dshString(entry, "name")
			row := dshInsert{name: name, group: dshGroup(entry)}
			if dshFileName(name) {
				row.name = dshInsertURL(source, layer.source, name)
				row.file = true
			}
			if child := dshString(entry, "id"); child != "" {
				inserts[child] = row
			}
			// Bundles travel with their files and declared dependencies.
			if layer.target != "" || name == "" {
				continue
			}
			if row.file {
				local, err := stageDshPlugin(packages.source, packages.destination, source, layer.source, name)
				if err != nil {
					return false, fmt.Errorf("stage DSH plugin %q in %s: %w", name, layer.source, err)
				}
				dshMember(entry, "name").Value = local
				rewrite = true
			} else if err := packages.stageInsert(name); err != nil {
				return false, fmt.Errorf("stage DSH package %q in %s: %w", name, layer.source, err)
			}
		}
	}
	return rewrite, nil
}

func dshFileName(name string) bool {
	return strings.HasPrefix(name, "file://") || filepath.IsAbs(name) ||
		strings.HasPrefix(name, "./") || strings.HasPrefix(name, "../")
}

// Match Node's pathToFileURL(resolve(dirname(patch), name)).href. A file
// URL supplied verbatim is already a specifier and DSH leaves it alone.
func dshInsertURL(source, patch, name string) string {
	if strings.HasPrefix(name, "file://") {
		return name
	}
	if !filepath.IsAbs(name) {
		name = filepath.Join(source, filepath.Dir(patch), name)
	}
	path := filepath.ToSlash(filepath.Clean(name))
	var url strings.Builder
	url.WriteString("file:")
	if !strings.HasPrefix(path, "//") {
		url.WriteString("//")
		if !strings.HasPrefix(path, "/") {
			url.WriteByte('/')
		}
	}
	for i := 0; i < len(path); i++ {
		c := path[i]
		if c <= ' ' || c >= '~' || strings.IndexByte("\"#%<>?[\\]^`{|}", c) >= 0 {
			fmt.Fprintf(&url, "%%%02X", c)
		} else {
			url.WriteByte(c)
		}
	}
	return url.String()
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
	case !filepath.IsAbs(name):
		name = filepath.Join(filepath.Dir(patch), name)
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
	if err := validateDshPath(name); err != nil {
		return "", err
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

func validateDshPath(name string) error {
	if !filepath.IsLocal(name) {
		return fmt.Errorf("expected a local DSH path, got %q", name)
	}
	for _, part := range strings.Split(filepath.ToSlash(name), "/") {
		if part != "." {
			if err := core.ValidateWorkerRootFileName(part); err != nil {
				return err
			}
		}
	}
	return nil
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

// DSH indexes the last insert for each id. A duplicate in any profile
// layer would redirect the worker's policy away from its original row.
func parseDshProfilePatch(file string, data []byte) (*yaml.Node, error) {
	rows, err := parseDshPatch(data)
	if err != nil {
		return nil, fmt.Errorf("parse DSH patch %s: %w", file, err)
	}
	for entry, inserted := range dshEntries(rows) {
		if id := dshString(entry, "id"); inserted && (id == "agent-instructions" || slices.Contains(core.DshNativeSubagentPluginRows, id)) {
			return nil, fmt.Errorf("DSH patch %s inserts another %q row; give the inserted plugin a unique id", file, id)
		}
	}
	return rows, nil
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

func dshString(entry *yaml.Node, key string) string {
	if value := dshMember(entry, key); value != nil && value.ShortTag() == "!!str" {
		return value.Value
	}
	return ""
}

func dshGroup(entry *yaml.Node) bool {
	group := dshMember(entry, "group")
	return group != nil && strings.EqualFold(group.Value, "true")
}

// The pinned loader indexes inserted rows and their group children.
// A plugin's other configuration is opaque.
func dshGroupRows(rows *yaml.Node) iter.Seq[*yaml.Node] {
	return func(yield func(*yaml.Node) bool) {
		var visit func(*yaml.Node) bool
		visit = func(entries *yaml.Node) bool {
			if entries == nil || entries.Kind != yaml.SequenceNode {
				return true
			}
			for _, entry := range entries.Content {
				if !yield(entry) || dshGroup(entry) && !visit(dshMember(entry, "config")) {
					return false
				}
			}
			return true
		}
		visit(rows)
	}
}

// Policy checks and grant filtering inspect every declared insert, even
// when the target runtime could skip a layer or a particular patch.
func dshEntries(rows *yaml.Node) iter.Seq2[*yaml.Node, bool] {
	return func(yield func(*yaml.Node, bool) bool) {
		var visit func(*yaml.Node, bool) bool
		visit = func(entries *yaml.Node, inserted bool) bool {
			for entry := range dshGroupRows(entries) {
				if !yield(entry, inserted) || !visit(dshMember(entry, "insert"), true) {
					return false
				}
			}
			return true
		}
		visit(rows, false)
	}
}
