package accounts

import (
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

func TestRiverLoginAndCompanionProbes(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	dir := t.TempDir()
	root := filepath.Join(dir, "rp state")
	t.Setenv("RIVER_PILOT_HOME", filepath.Join(dir, "wrong"))
	t.Setenv("RIVER_ACP_DAEMON_MODE", "shared")
	adapter := acpWriteScript(dir, "river-acp", `#!/bin/sh
set -eu
test "$RIVER_PILOT_HOME" = "$EXPECTED"
test "$RIVER_ACP_DAEMON_MODE" = private
case "${1:-}" in
login)
 test "$#" = 1
 mkdir "$RIVER_PILOT_HOME"
 exit 0;;
status)
 test "$2" = --json
 if test -d "$RIVER_PILOT_HOME"; then
  echo '{"reachable":true,"ready":true,"signedIn":true,"sharing":false}'
 else
  echo '{"reachable":true,"configured":false,"ready":null,"signedIn":null}'
  exit 1
 fi
 exit 0;;
models)
 test "$2" = --json
 test "$RIVER_ACP_MODEL" = local/b
 echo '{"model":"local/b","models":[{"id":"local/a","efforts":[]},{"id":"local/b","efforts":["high"]}]}'
 exit 0;;
esac
read -r line
case "$line" in *'"auth":{"terminal":true}'*) ;; *) exit 1;; esac
`+acpBridgeResponses(t, dir, `[{"id":"river-login","name":"River","type":"terminal","args":["login"]}]`))
	profile := core.NewHarnessProfile(core.HarnessKindRiver, filepath.Join(dir, "scaffold"))
	profile.Environment = core.EnvironmentFromMap(map[string]string{"MJ_RIVER_ACP": adapter, "RIVER_PILOT_HOME": root, "EXPECTED": root})
	executor := core.NewCancellableProcessExecutor(new(atomic.Bool)).WithDeadline(15 * time.Second)
	status := func() core.LoginStatus { return ProfileLoginStatus("river", &profile, nil, executor) }
	if _, ok := status().(core.LoginStatusSignedOut); !ok {
		t.Fatal("missed signed-out daemon")
	}
	if code, err := Login(t.Context(), "river", &profile, nil, LoginOptions{}); err != nil || code != 0 {
		t.Fatalf("login %d %v", code, err)
	}
	if _, ok := status().(core.LoginStatusSignedIn); !ok {
		t.Fatal("declining sharing should not block login")
	}
	if _, err := os.Stat(filepath.Join(dir, "requests")); !os.IsNotExist(err) {
		t.Fatal("unexpected ACP request after initialize")
	}
	model := "local/b"
	c, err := RiverModels(&profile, &model, executor)
	if err != nil || len(c.Models) != 2 || c.Model == nil || *c.Model != model || len(c.Efforts) != 1 || c.Efforts[0].Value != "high" {
		t.Fatalf("model choices %+v, %v", c, err)
	}
	if UsesStoredLogin("river", &profile, core.ProfileOnlySite(core.ThisMachineOS())) || core.LoginSchemeOf(profile.AuthScheme()) != core.LoginSchemeNoFile {
		t.Fatal("daemon login must never be staged")
	}
}
