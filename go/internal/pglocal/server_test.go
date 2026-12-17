package pglocal

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"

	"github.com/jackc/pgx/v5"

	"github.com/BrokkAi/mjolnir/go/internal/harnessinstall"
)

// openForTest opens the private server of dataDir with the PostgreSQL this
// computer has installed, or with the pinned one when
// MJ_TEST_PINNED_POSTGRES is set.
func openForTest(t *testing.T, dataDir string) *Server {
	t.Helper()
	server, err := open(t.Context(), dataDir, nil, func(major int) (*harnessinstall.PostgresPrograms, error) {
		if os.Getenv("MJ_TEST_PINNED_POSTGRES") != "" {
			return harnessinstall.EnsurePostgresPrograms(t.Context(), installEnvironment(), major, nil)
		}
		installed := harnessinstall.SystemPostgresPrograms(t.Context(), installEnvironment(), major)
		if installed == nil {
			t.Skip("no PostgreSQL server programs are installed")
		}
		return installed, nil
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		if err := server.Close(); err != nil {
			t.Error(err)
		}
	})
	return server
}

func query(t *testing.T, server *Server, statement string) string {
	t.Helper()
	address, err := server.URL()
	if err != nil {
		t.Fatal(err)
	}
	connection, err := pgx.Connect(t.Context(), address)
	if err != nil {
		t.Fatal(err)
	}
	defer connection.Close(context.Background()) //nolint:errcheck // the test is done with it
	var answer string
	if err := connection.QueryRow(t.Context(), statement).Scan(&answer); err != nil {
		t.Fatal(err)
	}
	return answer
}

// The daemon that is replaced and the one that replaces it use one server,
// and it stops with the last of them, however the server itself fared.
func TestThePrivateServerRunsWhileAnyProcessUsesItAndSurvivesACrash(t *testing.T) {
	for name, directory := range map[string]string{
		"a short path": "data",
		// A socket's path holds about a hundred bytes.
		"a path too long for a socket": strings.Repeat("long name with 'quotes' ", 5) + "end",
	} {
		t.Run(name, func(t *testing.T) {
			dataDir := filepath.Join(t.TempDir(), directory)
			first := openForTest(t, dataDir)
			if got := query(t, first, "SELECT 'ready'"); got != "ready" {
				t.Fatalf("got %q", got)
			}
			second := openForTest(t, dataDir)
			if err := first.Close(); err != nil {
				t.Fatal(err)
			}
			started := query(t, second, "SELECT pg_postmaster_start_time()::text")

			contents, err := os.ReadFile(filepath.Join(second.cluster(), "postmaster.pid"))
			if err != nil {
				t.Fatal(err)
			}
			line, _, _ := strings.Cut(string(contents), "\n")
			pid, err := strconv.Atoi(strings.TrimSpace(line))
			if err != nil {
				t.Fatal(err)
			}
			if err := second.Ensure(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := query(t, second, "SELECT pg_postmaster_start_time()::text"); got != started {
				t.Fatal("a running server was started again")
			}
			process, err := os.FindProcess(pid)
			if err != nil {
				t.Fatal(err)
			}
			if err := process.Kill(); err != nil {
				t.Fatal(err)
			}
			for second.answers(t.Context()) {
			}
			if err := second.Ensure(t.Context()); err != nil {
				t.Fatal(err)
			}
			if got := query(t, second, "SELECT pg_postmaster_start_time()::text"); got == started {
				t.Fatal("the crashed server was not started again")
			}
			// Whoever comes while it stops waits for that, and it stops for
			// good once nobody comes.
			if err := second.Leave(); err != nil {
				t.Fatal(err)
			}
			third := openForTest(t, dataDir)
			if got := query(t, third, "SELECT 'ready'"); got != "ready" {
				t.Fatalf("got %q", got)
			}
			if err := third.Close(); err != nil {
				t.Fatal(err)
			}
			if second.answers(t.Context()) {
				t.Fatal("the server still runs after its last user left")
			}
		})
	}
}

// A container that starts again gives the server's old process number to
// another program, and PostgreSQL alone would refuse to start.
func TestAServerKilledWithItsMachineStartsAgain(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PostgreSQL on Windows does not read the number of a process that ended")
	}
	dataDir := t.TempDir()
	server := openForTest(t, dataDir)
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(server.cluster(), "postmaster.pid")
	if err := server.user.writeFile(path, strconv.Itoa(os.Getpid())+"\n"+server.cluster()+"\n"); err != nil {
		t.Fatal(err)
	}
	if got := query(t, openForTest(t, dataDir), "SELECT 'ready'"); got != "ready" {
		t.Fatalf("got %q", got)
	}
}
