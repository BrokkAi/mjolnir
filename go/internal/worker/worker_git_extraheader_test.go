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
		{"global-path", "", nil, nil},
		{"relative-include", "", nil, nil},
		{"gitdir", "", nil, nil},
		{"onbranch", "", nil, nil},
		{"explicit", scoped, []string{"-c", scoped + "=Authorization: explicit"}, []string{"explicit"}},
		{"reset", scoped, []string{"-c", scoped + "=Authorization: explicit", "-c", scoped + "="}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method != http.MethodConnect || r.Host != "github.com:443" {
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
				if got := req.Header.Values("Authorization"); !slices.Equal(got, tc.want) {
					t.Errorf("Authorization = %q, want %q", got, tc.want)
				}
				if _, err := fmt.Fprint(secure, "HTTP/1.1 404 Local fixture\r\nContent-Length: 0\r\nConnection: close\r\n\r\n"); err != nil {
					t.Error(err)
				}
			}))
			defer proxy.Close()
			root := t.TempDir()
			env := map[string]string{
				"HOME": root, "PATH": os.Getenv("PATH"), "GIT_CONFIG_NOSYSTEM": "1", "GIT_SSL_NO_VERIFY": "1", "LC_ALL": "C",
			}
			dir := root
			var directories []string
			switch tc.name {
			case "gitdir", "onbranch":
				dir = t.TempDir()
				directories = []string{dir}
				testSupportGit(dir, "init", "-q", "-b", "main")
				section := fmt.Sprintf(`includeIf "gitdir:%s/"`, filepath.ToSlash(dir))
				if tc.name == "onbranch" {
					directories = []string{root, dir}
					section = `includeIf "onbranch:main"`
				}
				runtimeRelayWriteFile(t, filepath.Join(root, ".gitconfig"), []byte("["+section+"]\npath = included\n"))
				runtimeRelayWriteFile(t, filepath.Join(root, "included"), []byte("[http \""+repo+"\"]\nextraHeader = Authorization: included\n"))
				// Prove the fixture activates before the session resets the header.
				check := exec.Command("git", "config", "--get", scoped)
				check.Dir = dir
				check.Env = workerRuntimeEnvironmentList(env)
				out, err := core.RunWithInput(check, nil)
				if err != nil || !out.Status.Success() || strings.TrimSpace(string(out.Stdout)) != "Authorization: included" {
					t.Fatalf("expected included header, got %q, stderr %q, err %v", out.Stdout, out.Stderr, err)
				}
			case "global-path":
				runtimeRelayWriteFile(t, filepath.Join(root, ".gitconfig"), []byte("[http \""+repo+"\"]\nextraHeader = Authorization: global\n"))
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
			paths := newGithubCliPaths(root)
			if err := configureGitConfigFile(t.Context(), root, env, &paths, nil, nil, directories...); err != nil {
				t.Fatal(err)
			}
			args := append([]string{"-c", "http.proxy=" + proxy.URL}, tc.later...)
			cmd := exec.Command("git", append(args, "ls-remote", repo)...)
			cmd.Dir = dir
			cmd.Env = workerRuntimeEnvironmentList(env)
			out, err := core.RunWithInput(cmd, nil)
			if err != nil {
				t.Fatal(err)
			}
			if !strings.Contains(string(out.Stderr), "not found") {
				t.Fatalf("expected local 404, got %s", out.Stderr)
			}
		})
	}
}
