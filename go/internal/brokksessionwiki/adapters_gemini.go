// Port of the project_root half of brokk-sessionwiki 0.34.30
// src/adapters/gemini.rs. The Gemini adapter itself is not ported (Mjolnir
// drops the adapters of harnesses it does not run); `open` still repairs
// the project of Gemini rows an older index holds, which needs only this.

package brokksessionwiki

import (
	"path/filepath"
	"strings"
)

// geminiChatsDir is the `chats` directory a chat file belongs to: its parent
// or its grandparent, when named `chats`.
func geminiChatsDir(path string) (string, bool) {
	parent, ok := rustParentPath(path)
	if !ok {
		return "", false
	}
	candidates := []string{parent}
	if grandparent, ok := rustParentPath(parent); ok {
		candidates = append(candidates, grandparent)
	}
	for _, candidate := range candidates {
		if name, ok := fileNameOf(candidate); ok && name == "chats" {
			return candidate, true
		}
	}
	return "", false
}

// geminiProjectRoot is the directory Gemini recorded for a chat's store.
//
// The store dir is named by a slug (older versions: a hash of the path), not
// the path itself; newer versions record the real directory in
// `.project_root` beside `chats/`. That path is what other tools' projects,
// `--project` and the recall hook compare against.
func geminiProjectRoot(chat string) (string, bool) {
	chats, ok := geminiChatsDir(chat)
	if !ok {
		return "", false
	}
	store, ok := rustParentPath(chats)
	if !ok {
		return "", false
	}
	root, err := ReadToStringCapped(rustJoinPath(store, ".project_root"))
	if err != nil {
		return "", false
	}
	root = strings.TrimSpace(root)
	if !filepath.IsAbs(root) {
		return "", false
	}
	return root, true
}
