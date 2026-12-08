// Port of the tests of mj-cli/src/image_commands.rs.

package cli

import (
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/client"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

func TestImageBuildPrintGolden(t *testing.T) {
	base := harnessinstall.ImageBase{
		Reference: "ghcr.io/brokkai/mjolnir/session-base@sha256:" + strings.Repeat("a", 64),
		User:      "hel",
		Workdir:   "/workspace",
	}
	mise := harnessinstall.MiseArtifact{
		Version: "2026.11.9",
		URL:     "https://github.com/jdx/mise/releases/download/v2026.11.9/mise-v2026.11.9-linux-x64-musl",
		Sha256:  "e55de2c37a08a9dfdb3ca95490f90f914b5ef362b62761f1bb2110e5d57210f7",
	}
	files := map[string]string{
		".nvmrc":    "24\n",
		"mise.toml": "[tools]\npython = \"3.15\"\n",
	}
	text, err := harnessinstall.Containerfile(&base, "linux/amd64", &mise, files, []core.HarnessKind{})
	if err != nil {
		t.Fatal(err)
	}
	core.AssertGolden(t, "testdata", "image-build-print", text)
}

func TestImageStatusGolden(t *testing.T) {
	status := []client.ImageStatus{
		{
			Platform:  "linux/amd64",
			Image:     "localhost:5000/projects/app:0123456789abcdef",
			Current:   pointer(true),
			NoBuilder: false,
		},
		{
			Platform:  "linux/arm64",
			Image:     "localhost:5000/projects/app:fedcba9876543210",
			Current:   pointer(false),
			NoBuilder: false,
		},
		{
			Platform:  "linux/riscv64",
			Image:     "localhost:5000/projects/app:0011223344556677",
			Current:   nil,
			NoBuilder: false,
		},
	}
	core.AssertGolden(t, "testdata", "image-status", renderImageStatus(status))
}
