package workerstaging

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"

	"github.com/tailscale/hujson"
	yaml "go.yaml.in/yaml/v4"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// OmitProfilePathGrants removes from a session's staged profile the rules that
// give access to paths of this machine, and returns the path of every rule
// left out.
//
// A profile's path grants describe the machine it belongs to, so only a
// session on this machine itself keeps them: on any other target the same
// path is absent or names something else. The target's own setting is
// writable_paths. A rule stays when it only takes access away, when its path is
// relative to the project, and when it is not known to be about a path. A file
// with nothing to leave out is not written.
func OmitProfilePathGrants(harness core.HarnessKind, home string, backend *core.TargetsTargetLocator) ([]string, error) {
	removed, err := omitFromProfile(profileGrantFiles(harness, backend.HostOS()), "path rules", home, backend)
	slices.Sort(removed)
	return slices.Compact(removed), err
}

// OmitProfileFolderTrust removes from a session's staged profile the trust
// given to folders of this machine, and returns how many entries it left out.
//
// A trusted folder's own settings, hooks and MCP servers can take effect, and
// on any other target the same path is a folder nobody trusted. A session on
// this machine itself keeps the trust, as it keeps path grants. A refusal to
// trust a folder stays.
//
// The session's own project needs no entry in return: no harness asks for
// trust over ACP. codex-acp and Muse trust the project themselves. Claude
// ignores the project's own `permissions.allow` rules without trust, and
// Copilot its MCP servers, which is what they do in any folder that is new to
// them (checked with the pinned versions, #2251).
func OmitProfileFolderTrust(harness core.HarnessKind, home string, backend *core.TargetsTargetLocator) (int, error) {
	removed, err := omitFromProfile(profileTrustFiles(harness), "folder trust", home, backend)
	return len(removed), err
}

// omitFromProfile leaves one kind of setting out of the staged files, unless
// the session runs on the machine the profile belongs to.
func omitFromProfile(files []profileGrantFile, setting, home string, backend *core.TargetsTargetLocator) ([]string, error) {
	if backend.Kind == core.TargetsTargetLocatorLocalBare {
		return nil, nil
	}
	var removed []string
	for _, file := range files {
		path := filepath.Join(home, filepath.FromSlash(file.path))
		data, err := os.ReadFile(path)
		if errors.Is(err, os.ErrNotExist) || err == nil && len(bytes.TrimSpace(data)) == 0 {
			continue
		}
		var output []byte
		var omitted []string
		if err == nil {
			output, omitted, err = file.omit(data)
		}
		if err != nil {
			// The harness may read a file Mjolnir cannot, or start without it.
			slog.Warn("could not read a profile's file to leave out settings written for this machine, so the session gets it unchanged", "file", file.path, "setting", setting, "error", err)
			continue
		}
		if len(omitted) == 0 {
			continue
		}
		if err := core.AtomicWrite(path, output); err != nil {
			return nil, fmt.Errorf("write the staged %s: %w", file.path, err)
		}
		removed = append(removed, omitted...)
	}
	return removed, nil
}

// profileGrantFile is one staged file that can grant access to paths or trust
// folders. omit returns its text without those entries, and names each one.
type profileGrantFile struct {
	path string
	omit func(data []byte) (output []byte, omitted []string, err error)
}

// profileGrantFiles lists where each harness documents path grants and how it
// normally writes them. A rule in any other form stays as it is, so that the
// file always keeps its meaning and its denials; #2294 lists the forms known
// not to be read. Add one here when the harness documents it as a normal way
// to allow a path.
func profileGrantFiles(harness core.HarnessKind, hostOS core.SshHostOs) []profileGrantFile {
	switch harness {
	case core.HarnessKindCodex:
		return []profileGrantFile{{"config.toml", editTOML(func(config map[string]any) []string {
			return omitCodexPathGrants(config, hostOS)
		})}}
	case core.HarnessKindClaude:
		return []profileGrantFile{{"settings.json", omitFromJSON([]pathGrants{
			{[]string{"permissions", "allow"}, claudeRulePath},
			{[]string{"permissions", "additionalDirectories"}, plainPath},
			{[]string{"sandbox", "filesystem", "allowRead"}, plainPath},
			{[]string{"sandbox", "filesystem", "allowWrite"}, plainPath},
			{[]string{"sandbox", "filesystem", "allow"}, claudeSandboxPath},
			{[]string{"sandbox", "filesystem", "allow", "*", "path"}, plainPath},
			{[]string{"sandbox", "network", "allowUnixSockets"}, plainPath},
		})}}
	case core.HarnessKindOpenCode:
		return []profileGrantFile{{"opencode.json", omitFromOpencode}, {"opencode.jsonc", omitFromOpencode}}
	case core.HarnessKindAntigravity:
		return []profileGrantFile{
			{"antigravity-cli/settings.json", omitFromJSON([]pathGrants{
				{[]string{"permissions", "allow"}, antigravityRulePath},
			})},
			{"config/projects/default-cli-project.json", omitFromJSON([]pathGrants{
				{[]string{"permissionGrants", "permissionGrants", "allow"}, antigravityRulePath},
			})},
		}
	case core.HarnessKindCopilot:
		// readonlyPaths stays: it also stops writes inside a writable tree.
		return []profileGrantFile{{"settings.json", omitFromJSON([]pathGrants{
			{[]string{"sandbox", "userPolicy", "filesystem", "readwritePaths"}, plainPath},
			{[]string{"sandbox", "userPolicy", "filesystem", "enumeratePaths"}, plainPath},
			{[]string{"sandbox", "userPolicy", "filesystem", "platforms", "*", "readwritePaths"}, plainPath},
			{[]string{"sandbox", "userPolicy", "filesystem", "platforms", "*", "enumeratePaths"}, plainPath},
		})}}
	case core.HarnessKindVibe:
		// An emptied allowlist stays in the file: without one a shell tool
		// goes back to its default commands.
		var grants []pathGrants
		for _, list := range []string{"allowlist", "allowlist_extra"} {
			grants = append(grants, pathGrants{[]string{"tools", "*", list}, vibeEncodedPath})
			for _, tool := range []string{"read_file", "write_file", "edit", "grep"} {
				grants = append(grants, pathGrants{[]string{"tools", tool, list}, plainPath})
			}
		}
		return []profileGrantFile{{"config.toml", omitFromTOML(grants)}}
	case core.HarnessKindKimi:
		return []profileGrantFile{{"config.toml", omitFromTOML([]pathGrants{
			{[]string{"permission"}, kimiSingleRulePath},
			{[]string{"permission", "allow"}, func(_ string, rule any) string { return kimiRulePath(rule) }},
			{[]string{"permission", "rules"}, kimiDecidedRulePath},
		})}}
	case core.HarnessKindGrok:
		return []profileGrantFile{{"config.toml", omitFromTOML([]pathGrants{
			{[]string{"permission", "allow"}, grokRulePath},
			{[]string{"permission", "rules"}, grokRulePath},
		})}}
	case core.HarnessKindDsh:
		return []profileGrantFile{{harness.StagedUserPath(core.DshSdkPatchFile), omitDshWritableRoots}}
	case core.HarnessKindMuse, core.HarnessKindMuseNative, core.HarnessKindMcode:
		// No setting of these is known to grant access to a path.
	}
	return nil
}

// profileTrustFiles lists where each harness keeps the folders a person
// trusted, among the files staging copies. The other harnesses keep trust in
// files it does not copy, or have none.
func profileTrustFiles(harness core.HarnessKind) []profileGrantFile {
	anyPath := func(_ string, entry any) string { return fmt.Sprint(entry) }
	switch harness {
	case core.HarnessKindCodex:
		return []profileGrantFile{{"config.toml", editTOML(omitCodexFolderTrust)}}
	case core.HarnessKindClaude:
		// The rest of a project's entry is not trust: its MCP servers, for
		// example, are the person's own.
		return []profileGrantFile{{".claude.json", omitFromJSON([]pathGrants{
			{[]string{"projects", "*"}, func(key string, value any) string {
				if value == true && (key == "hasTrustDialogAccepted" || key == "hasClaudeMdExternalIncludesApproved") {
					return key
				}
				return ""
			}},
		})}}
	case core.HarnessKindCopilot:
		// Copilot reads both spellings.
		return []profileGrantFile{{"config.json", omitFromJSON([]pathGrants{
			{[]string{"trustedFolders"}, anyPath},
			{[]string{"trusted_folders"}, anyPath},
		})}}
	case core.HarnessKindMuse, core.HarnessKindMuseNative:
		return []profileGrantFile{{"trust.json", omitFromJSON([]pathGrants{
			{[]string{"projects"}, func(path string, entry any) string {
				if project, _ := entry.(map[string]any); project["decision"] == "trusted" {
					return path
				}
				return ""
			}},
		})}}
	case core.HarnessKindAntigravity:
		return []profileGrantFile{{"antigravity-cli/settings.json", omitFromJSON([]pathGrants{
			{[]string{"trustedWorkspaces"}, anyPath},
		})}}
	case core.HarnessKindDsh, core.HarnessKindGrok, core.HarnessKindKimi, core.HarnessKindMcode,
		core.HarnessKindOpenCode, core.HarnessKindVibe:
	}
	return nil
}

// machinePath is whether path names a place on the machine it was written
// for, whichever system that is, rather than one below a project. A path that
// starts with a variable counts: Mjolnir gives a session the values of this
// machine for the variables an OpenCode file names.
func machinePath(path string) bool {
	return path == "~" || strings.HasPrefix(path, "~/") || strings.HasPrefix(path, `~\`) ||
		strings.HasPrefix(path, "$") || strings.HasPrefix(path, "{env:") ||
		core.IsAbsoluteForSSH(core.SshHostOsPosix, path) || core.IsAbsoluteIncludingUNCForSSH(core.SshHostOsWindows, path)
}

// pathGrants is a list or table of rules in a profile. at is its place, where
// "*" stands for every member or element. granted is the machine path one of
// its entries gives access to, and empty for every other entry; key is the
// entry's name in a table.
type pathGrants struct {
	at      []string
	granted func(key string, entry any) string
}

func plainPath(_ string, entry any) string {
	if path, _ := entry.(string); machinePath(path) {
		return path
	}
	return ""
}

// ruleArgument is the argument of a rule written as tool(argument), for one
// of the named tools.
func ruleArgument(entry any, tools ...string) string {
	rule, _ := entry.(string)
	tool, rest, _ := strings.Cut(rule, "(")
	if argument, ok := strings.CutSuffix(rest, ")"); ok && slices.Contains(tools, tool) {
		return argument
	}
	return ""
}

// claudeRulePath reads a permission rule, where a path with one leading slash
// is relative to the settings file and one with two is absolute.
func claudeRulePath(key string, entry any) string {
	path := ruleArgument(entry, "Read", "Edit")
	if strings.HasPrefix(path, "/") && !strings.HasPrefix(path, "//") {
		return ""
	}
	return plainPath(key, path)
}

// claudeSandboxPath reads an entry that is a path, or an object whose path is
// one or several. An object that keeps some of its paths is not left out.
func claudeSandboxPath(key string, entry any) string {
	object, ok := entry.(map[string]any)
	if !ok {
		return plainPath(key, entry)
	}
	paths, ok := object["path"].([]any)
	if !ok {
		return plainPath(key, object["path"])
	}
	granted := make([]string, len(paths))
	for index, path := range paths {
		if granted[index] = plainPath(key, path); granted[index] == "" {
			return ""
		}
	}
	return strings.Join(granted, ", ")
}

// opencodePathActions are the actions whose resource is a path; the last three
// are earlier names for edit.
var opencodePathActions = []string{"read", "edit", "external_directory", "write", "patch", "apply_patch"}

// omitFromOpencode reads a file in which OpenCode replaces every {env:NAME}
// before it reads the JSON. A number stands in for each reference, which is
// valid both as a value and within a string, and the references are put back
// afterwards. A rule whose effect is a reference stays: it may be a denial.
func omitFromOpencode(data []byte) ([]byte, []string, error) {
	var references []string
	// Digits the file does not have, so only a reference is put back.
	marker := "90817263545"
	for bytes.Contains(data, []byte(marker)) {
		marker += "0"
	}
	number := func(index int) string { return fmt.Sprintf("%s%06d", marker, index) }
	data = core.OpenCodeEnvironmentReference.ReplaceAllFunc(data, func(reference []byte) []byte {
		references = append(references, string(reference))
		return []byte(number(len(references) - 1))
	})
	restore := func(text string) string {
		for index, reference := range references {
			text = strings.ReplaceAll(text, number(index), reference)
		}
		return text
	}
	resource := func(resource string, effect any) string { return opencodeResourcePath(restore(resource), effect) }
	rule := func(_ string, entry any) string {
		rule, _ := entry.(map[string]any)
		if action, _ := rule["action"].(string); !slices.Contains(opencodePathActions, action) {
			return ""
		}
		path, _ := rule["resource"].(string)
		return resource(path, rule["effect"])
	}
	var grants []pathGrants
	for _, scope := range [][]string{nil, {"agent", "*"}, {"agents", "*"}, {"mode", "*"}} {
		grants = append(grants, pathGrants{slices.Concat(scope, []string{"permissions"}), rule})
		for _, action := range opencodePathActions {
			grants = append(grants, pathGrants{slices.Concat(scope, []string{"permission", action}), resource})
		}
	}
	output, omitted, err := omitFromJSON(grants)(data)
	return []byte(restore(string(output))), omitted, err
}

// opencodeMachine matches the name of a machine or workspace before a path. Any
// other colon is part of the path itself.
var opencodeMachine = regexp.MustCompile(`^(?:[a-z][a-z0-9-]+|wrk_[^/\\:]*):`)

// opencodeResourcePath reads a member of an action's table: a path, which can
// follow the name of a machine and a colon, and what the rule does.
func opencodeResourcePath(resource string, effect any) string {
	if effect != "allow" || !machinePath(opencodeMachine.ReplaceAllString(resource, "")) {
		return ""
	}
	return resource
}

func antigravityRulePath(key string, entry any) string {
	return plainPath(key, ruleArgument(entry, "read_file", "write_file"))
}

// vibeEncodedPath reads a path grant any tool's list can hold, such as
// vibe-path:exact:/data. Other entries of a shell tool are commands.
func vibeEncodedPath(key string, entry any) string {
	text, _ := entry.(string)
	kind, rest, _ := strings.Cut(text, ":")
	scope, path, _ := strings.Cut(rest, ":")
	if kind != "vibe-path" && kind != "vibe-path-read" || scope != "exact" && scope != "directory_recursive" {
		return ""
	}
	return plainPath(key, path)
}

// kimiRulePath reads a rule that names its tool in tool, or in pattern as
// tool(argument).
func kimiRulePath(entry any) string {
	tools := []string{"Read", "Write", "Edit", "ReadMediaFile"}
	rule, _ := entry.(map[string]any)
	tool, named := rule["tool"].(string)
	if !named {
		return plainPath("", ruleArgument(rule["pattern"], tools...))
	}
	if !slices.Contains(tools, tool) {
		return ""
	}
	if match, ok := rule["match"]; ok {
		return plainPath("", match)
	}
	return plainPath("", rule["pattern"])
}

func kimiDecidedRulePath(_ string, entry any) string {
	if rule, _ := entry.(map[string]any); rule["decision"] != "allow" {
		return ""
	}
	return kimiRulePath(entry)
}

// kimiSingleRulePath reads a rule written as one table where a list can be.
func kimiSingleRulePath(key string, entry any) string {
	switch key {
	case "allow":
		return kimiRulePath(entry)
	case "rules":
		return kimiDecidedRulePath(key, entry)
	}
	return ""
}

func grokRulePath(key string, entry any) string {
	rule, structured := entry.(map[string]any)
	if !structured {
		return plainPath(key, ruleArgument(entry, "Read", "Edit", "Write", "Grep", "Glob"))
	}
	tool, _ := rule["tool"].(string)
	if rule["action"] != "allow" || !slices.Contains([]string{"read", "edit", "write", "grep", "glob"}, tool) {
		return ""
	}
	return plainPath(key, rule["pattern"])
}

// omitFromJSON leaves grants out of a JSON file, which may have comments.
// What it keeps stays as written and in order: OpenCode's last matching rule
// decides.
func omitFromJSON(grants []pathGrants) func([]byte) ([]byte, []string, error) {
	return func(data []byte) ([]byte, []string, error) {
		document, err := hujson.Parse(data)
		if err != nil {
			return nil, nil, err
		}
		var omitted []string
		for _, list := range grants {
			omitJSONEntries(&document, list.at, func(key string, entry hujson.Value) bool {
				entry = entry.Clone()
				entry.Standardize()
				var value any
				if json.Unmarshal(entry.Pack(), &value) != nil {
					return false
				}
				path := list.granted(key, value)
				if path != "" {
					omitted = append(omitted, path)
				}
				return path != ""
			})
		}
		return document.Pack(), omitted, nil
	}
}

func omitJSONEntries(value *hujson.Value, at []string, omit func(key string, entry hujson.Value) bool) {
	switch value := value.Value.(type) {
	case *hujson.Object:
		name := func(member hujson.ObjectMember) string { return member.Name.Value.(hujson.Literal).String() }
		if len(at) == 0 {
			count := len(value.Members)
			value.Members = slices.DeleteFunc(value.Members, func(member hujson.ObjectMember) bool { return omit(name(member), member.Value) })
			if left := len(value.Members); left != 0 && left != count {
				dropTrailingComma(&value.Members[left-1].Value, &value.AfterExtra)
			}
			return
		}
		for index := range value.Members {
			if at[0] == "*" || at[0] == name(value.Members[index]) {
				omitJSONEntries(&value.Members[index].Value, at[1:], omit)
			}
		}
	case *hujson.Array:
		if len(at) == 0 {
			count := len(value.Elements)
			value.Elements = slices.DeleteFunc(value.Elements, func(element hujson.Value) bool { return omit("", element) })
			if left := len(value.Elements); left != 0 && left != count {
				dropTrailingComma(&value.Elements[left-1], &value.AfterExtra)
			}
			return
		}
		for index := range value.Elements {
			if at[0] == "*" {
				omitJSONEntries(&value.Elements[index], at[1:], omit)
			}
		}
	}
}

// dropTrailingComma removes the comma that a last entry has when the entry
// after it was left out, keeping a comment between the two.
func dropTrailingComma(last *hujson.Value, end *hujson.Extra) {
	*end = append(last.AfterExtra, *end...)
	last.AfterExtra = nil
}

func omitFromTOML(grants []pathGrants) func([]byte) ([]byte, []string, error) {
	return editTOML(func(config map[string]any) []string {
		var omitted []string
		for _, list := range grants {
			omitTOMLEntries(config, list.at, func(key string, entry any) bool {
				path := list.granted(key, entry)
				if path != "" {
					omitted = append(omitted, path)
				}
				return path != ""
			})
		}
		return omitted
	})
}

// omitTOMLEntries leaves entries out of the table or list at a place below
// value, and returns value as it is afterwards.
func omitTOMLEntries(value any, at []string, omit func(key string, entry any) bool) any {
	switch value := value.(type) {
	case map[string]any:
		if len(at) == 0 {
			maps.DeleteFunc(value, omit)
			return value
		}
		for name, member := range value {
			if at[0] == "*" || at[0] == name {
				value[name] = omitTOMLEntries(member, at[1:], omit)
			}
		}
	case []any:
		if len(at) == 0 {
			return slices.DeleteFunc(value, func(entry any) bool { return omit("", entry) })
		}
	}
	return value
}

// editTOML leaves out of a TOML file what omit takes out of its table.
func editTOML(omit func(config map[string]any) (omitted []string)) func([]byte) ([]byte, []string, error) {
	return func(data []byte) ([]byte, []string, error) {
		config, err := core.TOMLTableFromStr(string(data))
		if err != nil {
			return nil, nil, err
		}
		omitted := omit(config)
		output, err := core.TOMLTableToString(config)
		return []byte(output), omitted, err
	}
}

// omitDshWritableRoots leaves the literal paths out of the extra writable
// roots of DSH's sandbox policy. A value DSH computes has a tag of its own and
// stays.
func omitDshWritableRoots(data []byte) ([]byte, []string, error) {
	var written yaml.Node
	if err := yaml.Unmarshal(data, &written); err != nil {
		return nil, nil, err
	}
	// Decoding refuses a node that refers to itself, which has no copy.
	var values any
	if err := written.Decode(&values); err != nil {
		return nil, nil, err
	}
	document := withoutAliases(&written)
	member := func(node *yaml.Node, name string) *yaml.Node {
		for index := 0; node != nil && node.Kind == yaml.MappingNode && index+1 < len(node.Content); index += 2 {
			if node.Content[index].Value == name {
				return node.Content[index+1]
			}
		}
		return nil
	}
	var omitted []string
	// The file is a list of plugin entries. An entry can insert more of them,
	// and the settings of one marked as a group are such a list too. The
	// settings of any other entry are data.
	var visit func(entries *yaml.Node)
	visit = func(entries *yaml.Node) {
		if entries == nil || entries.Kind != yaml.SequenceNode {
			return
		}
		for _, entry := range entries.Content {
			config := member(entry, "config")
			roots := member(config, "additionalWritableRoots")
			if id := member(entry, "id"); id != nil && id.Value == "sandbox-policy" && roots != nil && roots.Kind == yaml.SequenceNode {
				roots.Content = slices.DeleteFunc(roots.Content, func(root *yaml.Node) bool {
					literal := root.Kind == yaml.ScalarNode && root.Tag == "!!str" && machinePath(root.Value)
					if literal {
						omitted = append(omitted, root.Value)
					}
					return literal
				})
			}
			visit(member(entry, "insert"))
			if group := member(entry, "group"); group != nil && strings.EqualFold(group.Value, "true") {
				visit(config)
			}
		}
	}
	for _, entries := range document.Content {
		visit(entries)
	}
	output, err := yaml.Marshal(document)
	return output, omitted, err
}

// withoutAliases is a copy of node with every alias written out, so that a
// change to one part of it cannot reach another that shared the text.
func withoutAliases(node *yaml.Node) *yaml.Node {
	if node.Kind == yaml.AliasNode {
		node = node.Alias
	}
	written := *node
	written.Anchor = ""
	written.Content = make([]*yaml.Node, len(node.Content))
	for index, child := range node.Content {
		written.Content[index] = withoutAliases(child)
	}
	return &written
}

// omitCodexPathGrants leaves out every path rule but the denials the target
// can express: Codex refuses a config with a path it cannot, so those are
// among the paths returned.
func omitCodexPathGrants(config map[string]any, hostOS core.SshHostOs) []string {
	table := func(parent map[string]any, key string) map[string]any {
		value, _ := parent[key].(map[string]any)
		return value
	}
	keep := func(path string, denial bool) bool {
		return denial && (path == "~" || strings.HasPrefix(path, "~/") || core.IsAbsoluteIncludingUNCForSSH(hostOS, path))
	}
	denies := func(value any) bool { return value == "deny" || value == "none" }
	var removed []string
	omitUnless := func(paths map[string]any, denies func(any) bool) {
		for path, access := range paths {
			if !keep(path, denies(access)) {
				removed = append(removed, path)
				delete(paths, path)
			}
		}
	}
	omitFilesystem := func(filesystem map[string]any) {
		for path, access := range filesystem {
			// A key such as `:workspace_roots` names a place Codex resolves
			// on the machine it runs on; glob_scan_max_depth is a number.
			if _, setting := access.(int64); setting || strings.HasPrefix(path, ":") {
				continue
			}
			denied := denies(access)
			if scopes, scoped := access.(map[string]any); scoped {
				// A path with rules for patterns below it keeps its denials.
				before := len(scopes)
				maps.DeleteFunc(scopes, func(_ string, access any) bool { return !denies(access) })
				if denied = len(scopes) != 0; denied && len(scopes) != before && keep(path, true) {
					removed = append(removed, path)
				}
			}
			if !keep(path, denied) {
				removed = append(removed, path)
				delete(filesystem, path)
			}
		}
	}
	permissions := table(config, "permissions")
	for name := range permissions {
		profile := table(permissions, name)
		omitFilesystem(table(profile, "filesystem"))
		omitUnless(table(profile, "workspace_roots"), func(value any) bool { return value == false })
		omitUnless(table(table(profile, "network"), "unix_sockets"), denies)
	}
	omitUnless(table(table(table(config, "features"), "network_proxy"), "unix_sockets"), denies)
	sandbox := table(config, "sandbox_workspace_write")
	if roots, _ := sandbox["writable_roots"].([]any); len(roots) != 0 {
		for _, root := range roots {
			removed = append(removed, fmt.Sprint(root))
		}
		delete(sandbox, "writable_roots")
	}
	return removed
}

// omitCodexFolderTrust leaves out the trust of each project, and a project
// that has no other setting. One marked untrusted stays.
func omitCodexFolderTrust(config map[string]any) []string {
	projects, _ := config["projects"].(map[string]any)
	var removed []string
	for path, value := range projects {
		project, _ := value.(map[string]any)
		if project["trust_level"] != "trusted" {
			continue
		}
		removed = append(removed, path)
		delete(project, "trust_level")
		if len(project) == 0 {
			delete(projects, path)
		}
	}
	return removed
}
