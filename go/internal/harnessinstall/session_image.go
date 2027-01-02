// Port of mj-harness-install/src/session_image.rs.

// Deterministic project-image recipes shared by the daemon and CLI output.

package harnessinstall

import (
	"bytes"
	"crypto/sha256"
	_ "embed"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RecipeFiles is the files mise reads at the repository root: the one list
// both the worker's post-clone step (which checkouts have a recipe) and the
// image generator (which files an image is built from) use. `go.mod` is
// deliberately absent: it changes with every dependency update, which would
// rebuild the image. Ordering is fixed by the map.
var RecipeFiles = []string{
	"mise.toml",
	".mise.toml",
	"mise/config.toml",
	".config/mise.toml",
	".tool-versions",
	"mise.lock",
	"rust-toolchain",
	"rust-toolchain.toml",
	".nvmrc",
	".node-version",
	".python-version",
	".ruby-version",
	".go-version",
}

// ImageRecipeDir is where a built image keeps the recipe files it was built
// from. The worker compares a checkout's recipe with this copy to know the
// image ran the recipe's postinstall hook.
const ImageRecipeDir = "/opt/mj-image/recipe"

type ImageBase struct {
	// Reference is a platform-specific, immutable reference
	// (repository@sha256:digest).
	Reference string
	User      string
	Workdir   string
	// BakedNode is the Node.js version the base image already bakes, and
	// BakedHarnesses the install id of each harness it bakes (from its
	// labels).
	BakedNode      *string
	BakedHarnesses map[string]string
}

func RecipeHash(files map[string]string) (string, error) {
	// serde_json writes a BTreeMap with sorted keys and without HTML escapes.
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(files); err != nil {
		return "", err
	}
	digest := sha256.Sum256(bytes.TrimSuffix(body.Bytes(), []byte("\n")))
	return core.LowerHex(digest[:]), nil
}

// imageFallbackBinDir is a directory of `exec` wrappers for every baked
// tool, after the mise shims on PATH. A shim resolves versions from the
// working directory's mise configuration and fails ("No version is set for
// shim") outside a checkout: before the clone, in `/`, `/tmp`, or
// `/workspace/<id>`. Inside a checkout the shims come first, so the
// checkout's own versions win; elsewhere the lookup falls through to these
// wrappers, which run the version baked into the image. The fall-through is
// mise's own: with `not_found_system_fallback = true` (the default in the
// pinned mise 2026.11.9), a shim with no active project `mise.toml` searches
// the remaining PATH entries after `/opt/mise/shims`. It therefore reaches
// `/opt/mj-image/bin` before `/usr/bin`, and exits "No version is set for
// shim" only when no later PATH entry provides the binary.
const imageFallbackBinDir = "/opt/mj-image/bin"

// fallbackWrappersCommand is the shell for the image build's install layer,
// run in the recipe directory right after `mise install`. It writes one
// `exec` wrapper per executable in `mise bin-paths`, earlier directories
// winning. Wrappers rather than symlinks keep `argv[0]` and `$0`-relative
// lookups pointing at the real install directory. It fails when
// `mise bin-paths` or a wrapper write fails.
func fallbackWrappersCommand(binDir string) string {
	return strings.ReplaceAll(`rm -rf '{bin_dir}' && mkdir -p '{bin_dir}' && dirs=$(mise bin-paths) && printf '%s\n' "$dirs" | while IFS= read -r dir; do [ -d "$dir" ] || continue; for bin in "$dir"/*; do [ -f "$bin" ] && [ -x "$bin" ] || continue; name=${bin##*/}; [ -e '{bin_dir}'"/$name" ] && continue; escaped=$(printf '%s' "$bin" | sed "s/'/'\\\\''/g"); printf "#!/bin/sh\nexec '%s' \"\$@\"\n" "$escaped" > '{bin_dir}'"/$name" && chmod 0755 '{bin_dir}'"/$name" || exit 1; done; done`, "{bin_dir}", binDir)
}

// Containerfile is the complete build input: no source checkout or build
// context is required.
func Containerfile(base *ImageBase, platform string, mise *MiseArtifact, files map[string]string, harnesses []core.HarnessKind) (string, error) {
	for _, value := range []string{base.Reference, base.User, base.Workdir, platform, mise.URL, mise.Version} {
		if strings.ContainsAny(value, "\r\n") {
			return "", errors.New("image metadata contains a newline")
		}
	}
	if len(mise.Sha256) != 64 || !isASCIIHexText(mise.Sha256) {
		return "", errors.New("invalid mise SHA256")
	}
	if !strings.Contains(base.Reference, "@sha256:") {
		return "", errors.New("base image must be pinned by digest")
	}
	recipe, err := RecipeHash(files)
	if err != nil {
		return "", err
	}
	stage, copies, labels, err := harnessStage(base, platform, harnesses)
	if err != nil {
		return "", err
	}
	var text strings.Builder
	text.WriteString(stage)
	fmt.Fprintf(&text, "FROM %s\nUSER root\nADD --checksum=sha256:%s %s /usr/local/bin/mise\nRUN chmod 0755 /usr/local/bin/mise\nENV MISE_DATA_DIR=/opt/mise \\\n    RUSTUP_HOME=/opt/rustup \\\n    CARGO_HOME=/opt/cargo \\\n    MISE_TRUSTED_CONFIG_PATHS=%s \\\n    MISE_IDIOMATIC_VERSION_FILE_ENABLE_TOOLS=rust,node,python,ruby,go \\\n    PATH=/opt/mise/shims:/opt/mj-image/bin:$PATH\nWORKDIR %s\n",
		base.Reference, mise.Sha256, mise.URL, ImageRecipeDir, ImageRecipeDir)
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	for _, path := range paths {
		contents := files[path]
		if !slices.Contains(RecipeFiles, path) {
			return "", fmt.Errorf("unsupported recipe file %s", debugString(path))
		}
		emitEmbeddedFile(&text, path, []byte(contents), "0644")
	}
	// Sessions on a non-root base run as that user and install recipe changes
	// into these directories. Chown in the install layer: a later layer would
	// copy every installed file up again.
	user, _, _ := strings.Cut(base.User, ":")
	chown := ""
	if user != "" && user != "root" && user != "0" {
		for _, b := range []byte(base.User) {
			if !isASCIIAlphanumeric(b) && strings.IndexByte("._:-", b) < 0 {
				return "", fmt.Errorf("unsupported base image user %s", debugString(base.User))
			}
		}
		chown = fmt.Sprintf(" && mkdir -p /opt/mise /opt/rustup /opt/cargo && chown -R %s /opt/mise /opt/rustup /opt/cargo", base.User)
	}
	fmt.Fprintf(&text, "RUN mise bootstrap packages apply --yes && mise install && %s%s\n", fallbackWrappersCommand(imageFallbackBinDir), chown)
	text.WriteString(copies)
	text.WriteString(labels)
	fmt.Fprintf(&text, "LABEL dev.mj.image.recipe=\"%s\" \\\n    dev.mj.image.mise=%s \\\n    dev.mj.image.platform=%s\n",
		recipe, harnessJSONString(mise.Version), harnessJSONString(platform))
	userLine := base.User
	if userLine == "" {
		userLine = "root"
	}
	workdir := base.Workdir
	if workdir == "" {
		workdir = "/"
	}
	fmt.Fprintf(&text, "USER %s\nWORKDIR %s\n", userLine, harnessJSONString(workdir))
	return text.String(), nil
}

func ImageTag(containerfile string) string {
	digest := sha256.Sum256([]byte(containerfile))
	return core.LowerHex(digest[:])[:16]
}

// harnessMarshalJSON encodes v as serde_json does: without HTML escapes and
// without a trailing newline.
func harnessMarshalJSON(v any) ([]byte, error) {
	var body bytes.Buffer
	encoder := json.NewEncoder(&body)
	encoder.SetEscapeHTML(false)
	if err := encoder.Encode(v); err != nil {
		return nil, err
	}
	return bytes.TrimSuffix(body.Bytes(), []byte("\n")), nil
}

// harnessJSONString is serde_json::to_string of a string.
func harnessJSONString(value string) string {
	encoded, _ := harnessMarshalJSON(value)
	return string(encoded)
}

func isASCIIHexText(value string) bool {
	for _, b := range []byte(value) {
		if !(b >= '0' && b <= '9' || b >= 'a' && b <= 'f' || b >= 'A' && b <= 'F') {
			return false
		}
	}
	return true
}

const (
	BakedNodeLabel          = "dev.mj.harnesses.node"
	BakedHarnessLabelPrefix = "dev.mj.harnesses."
)

// ParseBakedLabels reads the baked Node.js version and harness install ids
// from an image's labels (a JSON object).
func ParseBakedLabels(labels any) (*string, map[string]string) {
	harnesses := map[string]string{}
	object, _ := labels.(map[string]any)
	for key, value := range object {
		if kind, ok := strings.CutPrefix(key, BakedHarnessLabelPrefix); ok && kind != "node" {
			if text, ok := value.(string); ok {
				harnesses[kind] = text
			}
		}
	}
	var node *string
	if text, ok := object[BakedNodeLabel].(string); ok {
		node = &text
	}
	return node, harnesses
}

// emitEmbeddedFile writes bytes to dest in the image, in chunks rather than
// limiting the file's total size.
func emitEmbeddedFile(text *strings.Builder, dest string, data []byte, mode string) {
	parent := "."
	if index := strings.LastIndex(dest, "/"); index > 0 {
		parent = dest[:index]
	} else if index == 0 {
		parent = "/"
	}
	// BuildKit's Dockerfile line scanner rejects lines longer than 65,535
	// bytes (64 KiB - 1), which is tighter than Linux's MAX_ARG_STRLEN
	// (128 KiB). 36 KiB raw base64-encodes to 48 KiB (49,152 bytes), leaving
	// >16 KiB of headroom for the surrounding RUN command and destination
	// paths.
	const chunkSize = 36 * 1024
	var chunks [][]byte
	for len(data) > 0 {
		n := min(chunkSize, len(data))
		chunks = append(chunks, data[:n])
		data = data[n:]
	}
	if len(chunks) == 0 {
		chunks = [][]byte{{}}
	}
	for index, chunk := range chunks {
		encoded := base64.StdEncoding.EncodeToString(chunk)
		redirect := ">>"
		if index == 0 {
			redirect = ">"
		}
		fmt.Fprintf(text, "RUN mkdir -p '%s' && printf '%%s' '%s' | base64 -d %s '%s' && chmod %s '%s'\n",
			parent, encoded, redirect, dest, mode, dest)
	}
}

// emitInstallRun keeps receipts and permissions in the install layer to
// avoid copying the installed tree into a second overlayfs layer.
func emitInstallRun(text *strings.Builder, command, dir, receipt string, data []byte) {
	fmt.Fprintf(text, "RUN %s\n", installCommandWithReceipt(command, dir, receipt, data))
}

func installCommandWithReceipt(command, dir, receipt string, data []byte) string {
	encoded := base64.StdEncoding.EncodeToString(data)
	return fmt.Sprintf("%s && printf '%%s' '%s' | base64 -d > '%s/%s' && chmod -R a+rX %s", command, encoded, dir, receipt, dir)
}

// installScriptsCheck matches the runtime installer's pendingInstallScripts
// interpretation, including npm versions that return the groups directly
// rather than under allowScripts.
const installScriptsCheck = `const fs = require('fs'); const s = JSON.parse(fs.readFileSync(process.argv[1], 'utf8')); const groups = Array.isArray(s) ? s : (s.allowScripts || []); const pending = []; for (const group of groups) { if (!Array.isArray(group.changes)) continue; for (const change of group.changes) { if (change.change === 'pending' && change.key) pending.push(change.key); } } if (pending.length) { console.error(pending.join(', ')); process.exit(1); }`

// harnessStage emits downloads only in the disposable stage, and copies
// only changed subtrees.
func harnessStage(base *ImageBase, platform string, harnesses []core.HarnessKind) (string, string, string, error) {
	kinds := slices.Clone(harnesses)
	slices.SortFunc(kinds, func(a, b core.HarnessKind) int { return strings.Compare(a.ID(), b.ID()) })
	kinds = slices.Compact(kinds)
	if len(kinds) == 0 {
		return "", "", "", nil
	}
	arch, err := PlatformArch(platform)
	if err != nil {
		return "", "", "", err
	}
	key := "linux-" + arch
	minNode := core.NodeMinimumVersion
	if slices.Contains(kinds, core.HarnessKindDsh) {
		minNode = core.DshACPMinimumNodeVersion
	} else if slices.Contains(kinds, core.HarnessKindMcode) {
		minNode = core.HarnessNodeMinimumVersion(core.HarnessKindMcode)
	}
	needsNode := slices.ContainsFunc(kinds, core.HarnessUsesNodeRuntime)
	missingNode := needsNode && (base.BakedNode == nil || *base.BakedNode != core.NodeVersion)
	var missing []core.HarnessKind
	for _, kind := range kinds {
		if installed, ok := base.BakedHarnesses[kind.ID()]; !ok || installed != core.Pin(kind).InstallID {
			missing = append(missing, kind)
		}
	}
	node, err := runtimeArtifact("node", key)
	if err != nil {
		return "", "", "", err
	}
	nodeDir := fmt.Sprintf("%s/node/node-v%s-%s", core.BakedHarnessRoot, core.NodeVersion, node.Target)
	var pins []string
	if needsNode {
		pins = append(pins, fmt.Sprintf("%s=\"%s\"", BakedNodeLabel, core.NodeVersion))
	}
	for _, kind := range kinds {
		pins = append(pins, fmt.Sprintf("%s%s=\"%s\"", BakedHarnessLabelPrefix, kind.ID(), core.Pin(kind).InstallID))
	}
	labels := "LABEL " + strings.Join(pins, " \\\n    ") + "\n"
	if !missingNode && len(missing) == 0 {
		return "", "", labels, nil
	}
	var stage, copies strings.Builder
	fmt.Fprintf(&stage, "FROM %s AS mj-harnesses\nUSER root\n", base.Reference)
	if missingNode {
		fmt.Fprintf(&stage, "ADD --checksum=sha256:%s %s /tmp/mj-node.tar.gz\nENV PATH=%s/bin:$PATH\n", node.Sha256, node.URL, nodeDir)
		manifest, err := json.Marshal(core.BakedNodeManifestCurrent())
		if err != nil {
			return "", "", "", err
		}
		install := installCommandWithReceipt(fmt.Sprintf("mkdir -p %[1]s/node && tar -xzf /tmp/mj-node.tar.gz -C %[1]s/node && rm /tmp/mj-node.tar.gz && %[2]s/bin/node --version && %[2]s/bin/npm --version && %[2]s/bin/npx --version",
			core.BakedHarnessRoot, nodeDir), nodeDir, core.BakedNodeManifestFile, manifest)
		command := install
		if interpreter := node.Interpreter; interpreter != nil {
			nodeCheck := core.NodeVersionCheckScript(minNode)
			if slices.Contains(kinds, core.HarnessKindMcode) {
				nodeCheck += ` && node -e 'const major = Number(process.versions.node.split(".")[0]); process.exit(major === 23 || major >= 27 ? 1 : 0)'`
			}
			command = fmt.Sprintf("if [ -f '%[1]s' ]; then %[2]s; else rm -f /tmp/mj-node.tar.gz && mkdir -p %[3]s && (command -v node >/dev/null 2>&1 && %[4]s && command -v npm >/dev/null 2>&1 && command -v npx >/dev/null 2>&1 || { echo 'Mjolnir pinned Node.js requires glibc loader %[1]s; install Node.js %[5]s+, npm, and npx in this base image' >&2; exit 1; }); fi",
				*interpreter, install, nodeDir, nodeCheck, minNode)
		}
		fmt.Fprintf(&stage, "RUN %s\n", command)
		fmt.Fprintf(&copies, "COPY --from=mj-harnesses %s %s\n", nodeDir, nodeDir)
	} else if needsNode {
		fmt.Fprintf(&stage, "ENV PATH=%s/bin:$PATH\n", nodeDir)
	}
	for _, kind := range missing {
		selected := core.Pin(kind)
		dir := fmt.Sprintf("%s/harnesses/%s/%s", core.BakedHarnessRoot, kind.ID(), selected.InstallID)
		var command string
		switch kind {
		case core.HarnessKindCodex, core.HarnessKindClaude, core.HarnessKindDsh, core.HarnessKindMcode:
			packageJSON, lock := codexPackageJSON, codexPackageLock
			if kind == core.HarnessKindClaude {
				packageJSON, lock = claudePackageJSON, claudePackageLock
			} else if kind == core.HarnessKindMcode {
				packageJSON, lock = mcodePackageJSON, mcodePackageLock
			} else if kind == core.HarnessKindDsh {
				packageJSON, lock = dshPackageJSON, dshPackageLock
			}
			emitEmbeddedFile(&stage, dir+"/package.json", packageJSON, "0644")
			emitEmbeddedFile(&stage, dir+"/package-lock.json", lock, "0644")
			command = fmt.Sprintf("cd %s && export HOME=/tmp/mj-harness-home && mkdir -p \"$HOME\" && npm ci --omit=dev --no-audit --no-fund --cache /tmp/mj-npm-cache && (if npm install-scripts ls --json > /tmp/mj-scripts.json 2>/tmp/mj-scripts.err; then node -e \"%s\" /tmp/mj-scripts.json; else grep -q 'Unknown command' /tmp/mj-scripts.json /tmp/mj-scripts.err || { cat /tmp/mj-scripts.err >&2; exit 1; }; fi) && ./%s --version && test -x %s && test -x %s && rm -rf /tmp/mj-npm-cache /tmp/mj-scripts.json /tmp/mj-scripts.err \"$HOME\"",
				dir, installScriptsCheck, selected.CLIEntrypoint, selected.Entrypoint, selected.CLIEntrypoint)
		case core.HarnessKindMuse:
			artifact, err := runtimeArtifact("muse", key)
			if err != nil {
				return "", "", "", err
			}
			fmt.Fprintf(&stage, "ADD --checksum=sha256:%s %s %s/bin/muse\n", artifact.Sha256, artifact.URL, dir)
			bridge, ok := core.NpmBridgeFor(kind)
			if !ok {
				panic("Muse adapter")
			}
			command = fmt.Sprintf("chmod 0755 %[1]s/bin/muse && export HOME=/tmp/mj-harness-home && mkdir -p \"$HOME\" && npm install --no-save --omit=dev --no-audit --no-fund --cache /tmp/mj-npm-cache --prefix %[1]s %[2]s@%[3]s && test -x %[1]s/%[4]s && test -x %[1]s/node_modules/.bin/muse-acp && rm -rf /tmp/mj-npm-cache \"$HOME\"",
				dir, bridge.Package, bridge.Version, selected.Entrypoint)
		case core.HarnessKindMuseNative:
			artifact, err := runtimeArtifact("muse", key)
			if err != nil {
				return "", "", "", err
			}
			fmt.Fprintf(&stage, "ADD --checksum=sha256:%s %s %s/bin/muse\n", artifact.Sha256, artifact.URL, dir)
			command = fmt.Sprintf("chmod 0755 %s/bin/muse", dir)
		default:
			artifact, err := runtimeArtifact(kind.ID(), key)
			if err != nil {
				return "", "", "", err
			}
			switch kind {
			case core.HarnessKindKimi:
				fmt.Fprintf(&stage, "ADD --checksum=sha256:%s %s %s/bin/kimi\n", artifact.Sha256, artifact.URL, dir)
				command = fmt.Sprintf("chmod 0755 %s/bin/kimi", dir)
			case core.HarnessKindGrok:
				fmt.Fprintf(&stage, "ADD --checksum=sha256:%s %s /tmp/mj-grok.zst\n", artifact.Sha256, artifact.URL)
				command = fmt.Sprintf("mkdir -p %[1]s/bin && if command -v zstd >/dev/null 2>&1; then zstd -d -f /tmp/mj-grok.zst -o %[1]s/bin/grok; elif [ -x %[2]s/bin/node ]; then %[2]s/bin/node -e \"require('stream/promises').pipeline(require('fs').createReadStream('/tmp/mj-grok.zst'),require('zlib').createZstdDecompress(),require('fs').createWriteStream('%[1]s/bin/grok')).catch(e=>{console.error(e);process.exit(1)})\"; elif command -v apt-get >/dev/null 2>&1; then apt-get update && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends zstd && zstd -d -f /tmp/mj-grok.zst -o %[1]s/bin/grok; elif command -v dnf >/dev/null 2>&1; then dnf install -y zstd && zstd -d -f /tmp/mj-grok.zst -o %[1]s/bin/grok; elif command -v apk >/dev/null 2>&1; then apk add --no-cache zstd && zstd -d -f /tmp/mj-grok.zst -o %[1]s/bin/grok; elif command -v zypper >/dev/null 2>&1; then zypper --non-interactive install zstd && zstd -d -f /tmp/mj-grok.zst -o %[1]s/bin/grok; else echo 'zstd decompressor unavailable' >&2; exit 1; fi && chmod 0755 %[1]s/bin/grok && GROK_AGENT_HOST_RUNTIME_DIR=%[1]s/runtime GROK_HOME=/tmp/mj-grok-home HOME=/tmp/mj-grok-home GROK_DISABLE_AUTOUPDATER=1 %[1]s/bin/grok agent-host unpack && rm -rf /tmp/mj-grok-home /tmp/mj-grok.zst",
					dir, nodeDir)
			case core.HarnessKindVibe:
				fmt.Fprintf(&stage, "ADD --checksum=sha256:%s %s /tmp/mj-vibe.tar.gz\n", artifact.Sha256, artifact.URL)
				// The runtime is a glibc build. Run it, so an unsuitable base image
				// fails here and not when a session starts.
				command = fmt.Sprintf("mkdir -p %[1]s && tar -xzf /tmp/mj-vibe.tar.gz -C %[1]s && rm /tmp/mj-vibe.tar.gz && { %[1]s/%[2]s --version || { echo '%[3]s does not run in this base image; it needs glibc 2.17 or later, so use a base such as Debian, Ubuntu or Fedora instead of Alpine' >&2; exit 1; }; }",
					dir, selected.Entrypoint, selected.DisplayVersion)
			case core.HarnessKindAntigravity, core.HarnessKindOpenCode, core.HarnessKindCopilot:
				member, outputDir := "antigravity", dir+"/bin"
				switch kind {
				case core.HarnessKindOpenCode:
					member, outputDir = "package/bin/opencode", dir
				case core.HarnessKindCopilot:
					member = "copilot"
				default:
				}
				fmt.Fprintf(&stage, "ADD --checksum=sha256:%s %s /tmp/mj-native.tar.gz\n", artifact.Sha256, artifact.URL)
				command = fmt.Sprintf("mkdir -p %s && tar -xzOf /tmp/mj-native.tar.gz %s > %s/%s && chmod 0755 %s/%s && rm /tmp/mj-native.tar.gz",
					outputDir, member, dir, selected.Entrypoint, dir, selected.Entrypoint)
				if kind == core.HarnessKindAntigravity {
					// A glibc build, checked like Vibe's.
					command += fmt.Sprintf(" && { AGY_CLI_DISABLE_AUTO_UPDATE=true %s/%s --version || { echo 'Antigravity %s does not run in this base image; it %s' >&2; exit 1; }; }",
						dir, selected.Entrypoint, selected.DisplayVersion, antigravityLinuxRequirement)
				}
			default:
				panic("unreachable")
			}
		}
		manifest, err := json.Marshal(core.ManagedHarnessManifestForHarness(kind))
		if err != nil {
			return "", "", "", err
		}
		emitInstallRun(&stage, command, dir, core.ManifestFile, manifest)
		fmt.Fprintf(&copies, "COPY --from=mj-harnesses %s %s\n", dir, dir)
	}
	return stage.String(), copies.String(), labels, nil
}

// sessionBasePackages are the tools the default session image installs for
// agent shell commands. Keep this list small: the image is also used for
// targets that need no project toolchain.
var sessionBasePackages = []string{"jq", "ripgrep"}

// sessionBasePackageLayer is the extra package layer for the session base.
// The published base is Debian-based (`buildpack-deps:noble`), so this uses
// apt.
func sessionBasePackageLayer() string {
	return "RUN apt-get update \\\n    && DEBIAN_FRONTEND=noninteractive apt-get install -y --no-install-recommends " +
		strings.Join(sessionBasePackages, " ") + " \\\n    && rm -rf /var/lib/apt/lists/*\n"
}

// SessionBaseContainerfile is a generic base image baking every pinned
// harness, with no project layers. The published session base is
// Debian-based, so the extra package layer uses apt-get.
func SessionBaseContainerfile(base *ImageBase, platform string) (string, error) {
	if !strings.Contains(base.Reference, "@sha256:") || strings.ContainsAny(base.Reference, "\r\n") {
		return "", errors.New("base image must be pinned by digest")
	}
	if strings.ContainsAny(base.User, "\r\n") {
		return "", errors.New("invalid user")
	}
	if strings.ContainsAny(platform, "\r\n") {
		return "", errors.New("invalid platform")
	}
	if strings.ContainsAny(base.Workdir, "\r\n") {
		return "", errors.New("invalid workdir")
	}
	user, _, _ := strings.Cut(base.User, ":")
	if base.User != "" && user != "root" && user != "0" {
		for _, b := range []byte(base.User) {
			if !isASCIIAlphanumeric(b) && strings.IndexByte("._:-", b) < 0 {
				return "", fmt.Errorf("unsupported base image user %s", debugString(base.User))
			}
		}
	}
	stage, copies, labels, err := harnessStage(base, platform, core.HarnessKindAll[:])
	if err != nil {
		return "", err
	}
	userLine := base.User
	if userLine == "" {
		userLine = "root"
	}
	workdir := base.Workdir
	if workdir == "" {
		workdir = "/"
	}
	packages := sessionBasePackageLayer()
	return fmt.Sprintf("%sFROM %s\nUSER root\n%s%s%sUSER %s\nWORKDIR %s\n", stage, base.Reference, copies, packages, labels, userLine, harnessJSONString(workdir)), nil
}
