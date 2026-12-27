package core

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
)

const WindowsGitMissingDirectoryStatus = 44
const WindowsGitMissingDirectorySentinel = "__mj_missing_dir__"

// WindowsGitRequest carries a Git invocation or a bare-project check across
// cmd.exe without subjecting user-controlled values to shell expansion.
type WindowsGitRequest struct {
	Args            []string          `json:"args,omitempty"`
	Env             map[string]string `json:"env,omitempty"`
	EnvRemove       []string          `json:"env_remove,omitempty"`
	SkipWhenEnvSet  string            `json:"skip_when_env_set,omitempty"`
	ValidateProject string            `json:"validate_project,omitempty"`
}

func EncodeWindowsGitRequest(request WindowsGitRequest) (string, error) {
	data, err := json.Marshal(request)
	if err != nil {
		return "", fmt.Errorf("encode Windows Git request: %w", err)
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func DecodeWindowsGitRequest(encoded string) (WindowsGitRequest, error) {
	var request WindowsGitRequest
	data, err := base64.RawURLEncoding.DecodeString(encoded)
	if err != nil {
		return request, fmt.Errorf("decode Windows Git request: %w", err)
	}
	if err := json.Unmarshal(data, &request); err != nil {
		return request, fmt.Errorf("parse Windows Git request: %w", err)
	}
	return request, nil
}
