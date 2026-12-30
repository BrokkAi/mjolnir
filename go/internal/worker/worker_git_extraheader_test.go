package worker

import (
	"bufio"
	"crypto/tls"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// A loopback proxy terminates CONNECT itself so real Git matches the exact
// GitHub URL and we see every header that reaches the wire (#2812).
func TestSessionGitHubExtraHeaders(t *testing.T) {
	cert := httptest.NewTLSServer(nil)
	defer cert.Close()
	const repo = "https://github.com/org/repo"
	const scoped = "http." + repo + ".extraheader"
	for _, tc := range []struct {
		name, key   string
		later, want []string
	}{
		{"generic", "http.extraheader", nil, nil},
		{"host", "http.https://github.com/.extraheader", nil, nil},
		{"path", scoped, nil, nil},
		{"include", "include.path", nil, nil},
		{"global-host", "https://github.com/", nil, nil},
		{"global-path", repo, nil, nil},
		{"relative-include", "", nil, nil},
		{"gitdir", "", nil, nil},
		{"onbranch", "", nil, nil},
		{"hasconfig", "", nil, nil},
		{"explicit", scoped, []string{"-c", scoped + "=Authorization: explicit"}, []string{"explicit"}},
		{"reset", scoped, []string{"-c", scoped + "=Authorization: explicit", "-c", scoped + "="}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			env := map[string]string{
				"HOME": root, "PATH": os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM": "1", "GIT_SSL_NO_VERIFY": "1", "LC_ALL": "C",
			}
			dir := root
			check := func(program, host string, want []string, later ...string) {
				t.Helper()
				mode := env[core.BranchPushGithubCredentialEnv]
				proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.Method != http.MethodConnect || r.Host != host+":443" {
						t.Errorf("unexpected proxy request %s %s", r.Method, r.Host)
						return
					}
					conn, _, err := w.(http.Hijacker).Hijack()
					if err != nil {
						t.Error(err)
						return
					}
					defer conn.Close()
					if _, err := fmt.Fprint(conn, "HTTP/1.1 200 Connection established\r\n\r\n"); err != nil {
						t.Error(err)
						return
					}
					secure := tls.Server(conn, cert.TLS)
					defer secure.Close()
					req, err := http.ReadRequest(bufio.NewReader(secure))
					if err != nil {
						t.Error(err)
						return
					}
					defer req.Body.Close()
					if got := req.Header.Values("Authorization"); !slices.Equal(got, want) {
						t.Errorf("%s branch credential %q: Authorization = %q, want %q", program, mode, got, want)
					}
					if _, err := fmt.Fprint(secure, "HTTP/1.1 404 Local fixture\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"); err != nil {
						t.Error(err)
					}
				}))
				defer proxy.Close()

				args := append([]string{"-C", dir, "-c", "http.proxy=" + proxy.URL}, later...)
				cmd := exec.Command(program, append(args, "ls-remote", "https://"+host+"/org/repo")...)
				cmd.Dir = root
				cmd.Env = workerRuntimeEnvironmentList(env)
				out, err := core.RunWithInput(cmd, nil)
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(out.Stderr), "not found") {
					t.Fatalf("%s: expected local 404, got %s", program, out.Stderr)
				}
			}
			paths := newGithubCliPaths(root)
			switch tc.name {
			case "gitdir", "onbranch", "hasconfig":
				dir = t.TempDir()
				testSupportGit(dir, "init", "-q", "-b", "main")
				included := filepath.Join(root, "included")
				runtimeRelayWriteFile(t, included, []byte(`[http "https://github.com/org/repo"]
extraHeader = Authorization: included
[http "https://git.example.test/org/repo"]
extraHeader = Authorization: unrelated
`))
				if tc.name == "hasconfig" {
					env["GIT_CONFIG_COUNT"] = "1"
					env["GIT_CONFIG_KEY_0"] = "includeIf.hasconfig:remote.*.url:" + repo + ".path"
					env["GIT_CONFIG_VALUE_0"] = filepath.ToSlash(included)
				} else {
					physicalDir, err := filepath.EvalSymlinks(dir)
					if err != nil {
						t.Fatal(err)
					}
					condition := "gitdir/i:" + filepath.ToSlash(physicalDir) + "/"
					if tc.name == "onbranch" {
						condition = "onbranch:feature"
					}
					runtimeRelayWriteFile(t, filepath.Join(root, ".gitconfig"), []byte(fmt.Sprintf("[includeIf %q]\npath = included\n", condition)))
				}
			case "global-host", "global-path":
				runtimeRelayWriteFile(t, filepath.Join(root, ".gitconfig"), []byte("[http \""+tc.key+"\"]\nextraHeader = Authorization: global\n"))
			case "include", "relative-include":
				file := filepath.Join(root, "included")
				runtimeRelayWriteFile(t, file, []byte("[http \""+repo+"\"]\nextraHeader = Authorization: included\n"))
				if tc.name == "relative-include" {
					file = filepath.Base(file)
				}
				env["GIT_CONFIG_PARAMETERS"] = core.PosixQuote("include.path=" + filepath.ToSlash(file))
			default:
				env["GIT_CONFIG_COUNT"] = "1"
				env["GIT_CONFIG_KEY_0"] = tc.key
				env["GIT_CONFIG_VALUE_0"] = "Authorization: count"
				env["GIT_CONFIG_PARAMETERS"] = "'" + tc.key + "'='Authorization: parameters'"
			}
			token := filepath.Join(root, "github-token")
			runtimeRelayWriteFile(t, token, []byte("session-token"))
			runtimeRelayMust(t, ConfigureGithubCLI(root, env, &root, nil, false))
			launcher := launcherPath(paths.bin, launcherGit)
			switch tc.name {
			case "gitdir", "onbranch", "hasconfig":
				switch tc.name {
				case "onbranch":
					testSupportGit(dir, "switch", "-q", "-c", "feature")
				case "hasconfig":
					testSupportGit(dir, "remote", "add", "origin", repo)
				}
				check("git", "github.com", []string{"included"})
				check(launcher, "github.com", nil)
				check(launcher, "github.com", []string{"explicit"}, "-c", scoped+"=Authorization: explicit")
				check(launcher, "git.example.test", []string{"unrelated"})
			case "global-host", "global-path":
				// Changes to credentials must take effect without rebuilding the launcher.
				inherited := []string{"global"}
				check(launcher, "github.com", nil)
				env[core.BranchPushGithubCredentialEnv] = string(core.BranchPushGithubTargetLogin)
				check(launcher, "github.com", inherited)
				delete(env, core.BranchPushGithubCredentialEnv)

				runtimeRelayMust(t, core.RemoveGithubToken(token))
				check(launcher, "github.com", inherited)
				for _, mode := range []core.BranchPushGithubCredential{core.BranchPushGithubToken, core.BranchPushGithubNone} {
					env[core.BranchPushGithubCredentialEnv] = string(mode)
					check(launcher, "github.com", nil)
				}
				delete(env, core.BranchPushGithubCredentialEnv)
				runtimeRelayWriteFile(t, token, []byte("replacement-token"))
				check(launcher, "github.com", nil)
			default:
				check(launcher, "github.com", tc.want, tc.later...)
			}
		})
	}
}
