package accounts

import (
	"os"
	"path/filepath"
	"strings"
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

func TestRiverContainerLoginAndProbes(t *testing.T) {
	acpLoginTestLock.Lock()
	defer acpLoginTestLock.Unlock()
	dir := t.TempDir()
	t.Setenv("PATH", dir+":"+os.Getenv("PATH"))
	t.Setenv("TESTROOT", dir)
	acpWriteScript(dir, "podman", `#!/bin/sh
set -eu
case "$*" in
 "volume inspect mj-river-a") echo '[{"Name":"mj-river-a","Driver":"local","Labels":{"dev.mj.river":"pod"}}]'; exit 0;;
 *dont-forward*) exit 2;;
 *mj-river-a:/mnt/mj-river-a:rw*RIVER_PILOT_HOME=/mnt/mj-river-a/home*RIVER_ACP_DAEMON_MODE=private*) ;;
 *) exit 3;;
esac
case "$*" in
 "run --rm -i -t "*"--entrypoint river-acp guest login") touch "$TESTROOT/signed-in";exit 0;;
 "run --rm -i "*"--entrypoint river-acp guest") ;;
 "run --rm --user "*"--entrypoint river-acp guest status --json") test -f "$TESTROOT/signed-in";echo '{"reachable":true,"signedIn":true,"ready":true}';exit 0;;
 "run --rm --user "*"RIVER_ACP_MODEL=local/b "*"guest models --json") echo '{"model":"local/b","models":[{"id":"local/b","efforts":["high"]}]}';exit 0;;
 *) exit 4;;
esac
read -r line
case "$line" in *'"auth":{"terminal":true}'*) ;; *) exit 1;; esac
`+acpBridgeResponses(t, dir, `[{"id":"river-login","type":"terminal","args":["login"],"_meta":{"terminal-auth":{"command":"/guest/river-acp","args":["login"]}}}]`))
	p := core.NewHarnessProfile(core.HarnessKindRiver, filepath.Join(dir, "scaffold"))
	p.Environment = core.EnvironmentFromMap(map[string]string{"MJ_RIVER_TARGET": "pod", "MJ_RIVER_VOLUME": "mj-river-a", "PRIVATE": "dont-forward"})
	sites := []core.SessionSite{{LaunchSite: core.LaunchSite{TargetID: "pod"}, RiverTemplate: core.TargetTemplateLocalPodman{ContainerTemplate: core.ContainerTemplate{Image: "guest"}}}}
	if _, err := Login(t.Context(), "river", &p, nil, LoginOptions{}); err == nil {
		t.Fatal("fallback to controller login")
	}
	if code, err := Login(t.Context(), "river", &p, sites, LoginOptions{}); err != nil || code != 0 {
		t.Fatalf("login: %d %v", code, err)
	}
	executor := core.NewBoundedProcessExecutor(10 * time.Second)
	if _, ok := ProfileLoginStatus("river", &p, sites, executor).(core.LoginStatusSignedIn); !ok {
		t.Fatal("missing login")
	}
	model := "local/b"
	if _, err := RiverModels(&p, &model, executor, sites...); err != nil {
		t.Fatal(err)
	}
	r, _, err := p.RiverContainer()
	if err != nil {
		t.Fatal(err)
	}
	r.Adapter = dir
	host := core.ImageHost{Kind: core.ImageHostLocalPodman}
	if r.CheckStorage(host, executor) == nil {
		t.Fatal("directory bind accepted")
	}
	r.Adapter = filepath.Join(dir, "podman")
	if err := r.CheckStorage(host, executor); err != nil {
		t.Fatal(err)
	}
}

func TestRiverSSHContainerCommand(t *testing.T) {
	p := core.NewHarnessProfile(core.HarnessKindRiver, t.TempDir())
	p.Environment = core.EnvironmentFromMap(map[string]string{"MJ_RIVER_TARGET": "remote", "MJ_RIVER_VOLUME": "mj-river-test", "MJ_RIVER_ACP": "/opt/tools/river-acp", "RIVER_ACP_BINARY": "/opt/tools/pilot", "RIVER_ACP_PROMOTION_ONLY": "1", "PRIVATE": "dont-forward"})
	r, _, err := p.RiverContainer()
	if err != nil {
		t.Fatal(err)
	}
	image := core.ContainerTemplate{Image: "guest", PullPolicy: core.ImagePullPolicyNever}
	ssh := core.SshConnection{Host: "worker.example"}
	for _, template := range []core.TargetTemplate{core.TargetTemplateSshDocker{SSH: ssh, ContainerTemplate: image}, core.TargetTemplateSshPodman{SSH: ssh, ContainerTemplate: image}} {
		sites := []core.SessionSite{{LaunchSite: core.LaunchSite{TargetID: "remote"}, RiverTemplate: template}}
		for _, args := range [][]string{nil, {"login"}, {"models", "--json"}} {
			cmd, err := riverContainerCommand(&p, r, sites, nil, args...)
			if err != nil {
				t.Fatal(err)
			}
			text := strings.Join(cmd.Args, " ")
			login := len(args) == 1
			if cmd.Program != "ssh" || !cmd.SensitiveOutput || strings.Contains(text, "dont-forward") || strings.Contains(text, "-tt") != login {
				t.Fatal(text)
			}
			for _, part := range []string{"worker.example", "--pull=never", "RIVER_ACP_PROMOTION_ONLY=1", "source=/opt/tools/pilot", "RIVER_ACP_BINARY=/mnt/mj-river-test-daemon", "/mnt/mj-river-test-acp", "guest"} {
				if !strings.Contains(text, part) {
					t.Errorf("missing %s in %s", part, text)
				}
			}
		}
	}
}
