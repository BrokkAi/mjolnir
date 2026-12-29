package worker

import (
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/BrokkAi/mjolnir/go/internal/async"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

const testMiseCheckout = "MJ_TEST_MISE_CHECKOUT"

// Run before testing parses mise's flags. The installed shim is another
// name for this executable, invoked without mise's arguments.
func init() {
	checkout := os.Getenv(testMiseCheckout)
	if checkout == "" {
		return
	}
	if err := runTestMise(checkout); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	os.Exit(0)
}

func runTestMise(checkout string) error {
	if len(os.Args) == 1 && strings.HasPrefix(filepath.Base(os.Args[0]), "sampletool") {
		fmt.Println("sampletool 1")
		return nil
	}
	if len(os.Args) == 2 && os.Args[1] == "descendant" {
		conn, err := net.Dial("tcp", os.Getenv("MJ_TEST_MISE_LISTENER"))
		if err != nil {
			return err
		}
		defer conn.Close()
		time.Sleep(2 * ioTimeout)
		return nil
	}
	if len(os.Args) < 3 || os.Args[1] != "--cd="+checkout {
		return fmt.Errorf("unexpected mise arguments %q", os.Args)
	}
	switch strings.Join(os.Args[2:], " ") {
	case "install --dry-run":
	case "ls --missing --json":
		fmt.Println(`{"sampletool":[{"installed":false,"requested_version":"1"}]}`)
	case "bootstrap packages status --json":
		fmt.Println("{}")
	case "bootstrap packages apply --yes":
		if runtime.GOOS == "windows" {
			return fmt.Errorf("unexpected package install")
		}
	case "install":
		if os.Getenv("MJ_TEST_MISE_LISTENER") != "" {
			child := exec.Command(os.Args[0], "descendant")
			if err := core.SpawnChild(child); err != nil {
				return err
			}
			return child.Wait()
		}
		shims := filepath.Join(os.Getenv("MISE_DATA_DIR"), "shims")
		if err := os.MkdirAll(shims, 0755); err != nil {
			return err
		}
		if err := os.Link(os.Args[0], filepath.Join(shims, "sampletool"+filepath.Ext(os.Args[0]))); err != nil {
			return err
		}
		fmt.Println("created sampletool shim")
		fmt.Fprintln(os.Stderr, "install complete")
	default:
		return fmt.Errorf("unexpected mise command %q", os.Args)
	}
	return nil
}

func TestProjectToolsBackgroundInstall(t *testing.T) {
	root := t.TempDir()
	checkout := filepath.Join(root, "checkout with spaces")
	bin := filepath.Join(root, "mise bin")
	launcher := filepath.Join(root, "launcher")
	data := filepath.Join(root, "data")
	for _, dir := range []string{checkout, bin, launcher} {
		if err := os.Mkdir(dir, 0755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(checkout, "mise.toml"), []byte("[tools]\nsampletool = '1'\n"), 0644); err != nil {
		t.Fatal(err)
	}
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	name, key := "mise", "PATH"
	if runtime.GOOS == "windows" {
		name, key = "mise.exe", "pAtH"
	}
	if err := copyReloadFile(self, filepath.Join(bin, name), 0755); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS == "windows" {
		if err := os.Link(filepath.Join(bin, name), filepath.Join(bin, "mise-shim.exe")); err != nil {
			t.Fatal(err)
		}
	}
	config := launchConfig(root)
	encoded, err := json.Marshal([]string{checkout})
	if err != nil {
		t.Fatal(err)
	}
	config.Environment[core.SessionProjectToolsRoots] = string(encoded)
	config.Environment[testMiseCheckout] = checkout
	config.Environment[key] = bin
	config.Environment["MISE_DATA_DIR"] = data
	config.Environment["MJ_BUILD_TOOL_BIN"] = launcher
	roots, err := projectToolsTakeRoots(config.Environment)
	if err != nil || roots == nil || !slices.Equal(*roots, []string{checkout}) {
		t.Fatalf("roots %v, error %v", roots, err)
	}
	if _, ok := config.Environment[core.SessionProjectToolsRoots]; ok {
		t.Fatal("internal directive leaked")
	}
	relay := preparationTestRelay(t, root)
	status := async.NewWatchCell(preparationSnapshot{})
	base := map[string]string{"PATH": filepath.Join(root, "stale")}
	if runtime.GOOS == "windows" {
		// A staged harness home must not move the account's shims.
		config.Harness = core.HarnessKindOpenCode
		config.Environment["XDG_DATA_HOME"] = filepath.Join(root, "staged")
		delete(config.Environment, "MISE_DATA_DIR")
		base["LocalAppData"] = root
		base["Mise_Trusted_Config_Paths"] = bin
		config.NoGithubCredentials = true
		base["Gh_Enterprise_Token"] = "host"
		data = filepath.Join(root, "mise")
	}
	applied, install, err := prepareProjectTools(t.Context(), root, *roots, &config, base, status, relay, launchPreparationReads())
	if err != nil || !applied || install == nil {
		log, _ := os.ReadFile(filepath.Join(root, projectToolsLogFile))
		t.Fatalf("applied=%v planned=%v err=%v log=%s", applied, install != nil, err, log)
	}
	if len(install.missing) != 1 || !slices.Equal(install.missing[0].tools, []string{"sampletool@1"}) {
		t.Fatalf("missing: %+v", install.missing)
	}
	if runtime.GOOS == "windows" {
		for _, env := range []map[string]string{config.Environment, install.environment} {
			if _, ok := core.LookupEnvironment(env, "GH_ENTERPRISE_TOKEN"); ok {
				t.Fatal("project tools restored a mixed-case GitHub token")
			}
		}
		trusted, _ := core.LookupEnvironment(config.Environment, "MISE_TRUSTED_CONFIG_PATHS")
		if !slices.Equal(filepath.SplitList(trusted), []string{bin, checkout}) {
			t.Fatalf("trusted paths %q", trusted)
		}
	}
	path, _ := core.LookupEnvironment(config.Environment, "PATH")
	if !slices.Equal(filepath.SplitList(path), []string{launcher, filepath.Join(data, "shims"), bin}) {
		t.Fatalf("harness PATH %q", path)
	}
	ctx, cancel := context.WithTimeout(t.Context(), ioTimeout)
	defer cancel()
	bg := backgroundInstallSpawn(install, root, relay)
	defer bg.Release()
	if _, err := bg.task.Join(ctx); err != nil {
		t.Fatal(err)
	}
	log, err := os.ReadFile(filepath.Join(root, projectToolsLogFile))
	if err != nil {
		t.Fatal(err)
	}
	output := string(log)
	if !strings.Contains(output, "created sampletool shim") || !strings.Contains(output, "install complete") || strings.Contains(output, " failed:") {
		t.Fatalf("installation log: %s", output)
	}
	if runtime.GOOS == "windows" && strings.Contains(output, "$ mise bootstrap packages apply") {
		t.Fatalf("unexpected package install: %s", output)
	}
	shim, ok := harnessinstall.FindExecutableOnPath("sampletool", path, true)
	if !ok {
		t.Fatalf("no sampletool on %q", path)
	}
	command := exec.Command(shim)
	command.Env = workerRuntimeEnvironmentList(config.Environment)
	result, err := core.Capture(ctx, command)
	if err != nil || result.Status == nil || !result.Status.Success() || strings.TrimSpace(string(result.Stdout)) != "sampletool 1" {
		t.Fatalf("shim: %+v, %v", result, err)
	}

	t.Run("stop", func(t *testing.T) {
		// Only the grandchild owns the connection. Disconnect proves that stopping
		// the installation also terminated the descendant.
		listener, err := net.ListenTCP("tcp4", &net.TCPAddr{IP: net.IPv4(127, 0, 0, 1)})
		if err != nil {
			t.Fatal(err)
		}
		defer listener.Close()
		deadline := time.Now().Add(ioTimeout)
		if err := listener.SetDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		install.environment["MJ_TEST_MISE_LISTENER"] = listener.Addr().String()
		running := backgroundInstallSpawn(install, root, relay)
		defer running.Release()
		conn, err := listener.Accept()
		if err != nil {
			t.Fatal(err)
		}
		defer conn.Close()
		if p := running.progress(); p.InstallRoot != checkout || len(p.RemainingPids) != 1 {
			t.Fatalf("install progress %+v", p)
		}
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		running.stop(ctx)
		if ctx.Err() != nil || len(running.progress().RemainingPids) != 0 {
			t.Fatal("installation did not stop")
		}
		if err := conn.SetReadDeadline(deadline); err != nil {
			t.Fatal(err)
		}
		// A terminated process may close or reset its socket.
		if _, err := conn.Read(make([]byte, 1)); err == nil || os.IsTimeout(err) {
			t.Fatalf("descendant still connected after stop: %v", err)
		}
	})
}
