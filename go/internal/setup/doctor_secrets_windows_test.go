package setup

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
	"golang.org/x/sys/windows"
)

func TestDoctorReportsSharedSecretsOnWindows(t *testing.T) {
	config := f2StatusOf(core.DefaultConfig())
	path := filepath.Join(t.TempDir(), "config.toml")
	secrets := core.SecretsPathBeside(path)
	if err := core.AtomicWrite(secrets, nil); err != nil {
		t.Fatal(err)
	}
	// A NULL DACL grants everyone access to this empty file.
	if err := windows.SetNamedSecurityInfo(secrets, windows.SE_FILE_OBJECT,
		windows.DACL_SECURITY_INFORMATION|windows.PROTECTED_DACL_SECURITY_INFORMATION,
		nil, nil, nil, nil); err != nil {
		t.Fatal(err)
	}
	check := secretChecks(config, enabledRuntimes(config), path)[0]
	if check.ID != "secrets.file" || check.Status != CheckStatusWarning || check.Remediation == nil ||
		!strings.Contains(*check.Remediation, "disable inheritance") || !strings.Contains(*check.Remediation, secrets) {
		t.Fatalf("%+v", check)
	}
	if err := core.AtomicWrite(secrets, nil); err != nil {
		t.Fatal(err)
	}
	if got := secretChecks(config, enabledRuntimes(config), path)[0]; got.Status != CheckStatusReady {
		t.Fatalf("%+v", got)
	}
}
