package pglocal

import (
	"context"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"testing"
	"time"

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
// another program, and PostgreSQL alone would refuse to start. That program
// can be another server, which goes on undisturbed.
func TestAServerKilledWithItsMachineStartsAgain(t *testing.T) {
	neighbour := openForTest(t, t.TempDir())
	before := query(t, neighbour, "SELECT pg_postmaster_start_time()::text")
	contents, err := os.ReadFile(filepath.Join(neighbour.cluster(), "postmaster.pid"))
	if err != nil {
		t.Fatal(err)
	}
	theirs, _, _ := strings.Cut(string(contents), "\n")
	for name, number := range map[string]string{"this process": strconv.Itoa(os.Getpid()), "another server": theirs} {
		for _, stopping := range []bool{false, true} {
			t.Run(name+", told to stop "+strconv.FormatBool(stopping), func(t *testing.T) {
				dataDir := t.TempDir()
				server := openForTest(t, dataDir)
				if err := server.Close(); err != nil {
					t.Fatal(err)
				}
				mark := filepath.Join(server.directory, stoppingMark)
				if err := os.Remove(mark); err != nil {
					t.Fatal(err)
				}
				if stopping {
					if err := os.WriteFile(mark, nil, 0o600); err != nil {
						t.Fatal(err)
					}
				}
				path := filepath.Join(server.cluster(), "postmaster.pid")
				if err := server.user.writeFile(path, number+"\n"+server.cluster()+"\n"); err != nil {
					t.Fatal(err)
				}
				if got := query(t, openForTest(t, dataDir), "SELECT 'ready'"); got != "ready" {
					t.Fatalf("got %q", got)
				}
			})
		}
	}
	if after := query(t, neighbour, "SELECT pg_postmaster_start_time()::text"); after != before {
		t.Fatal("the neighbouring server was started again")
	}
}

// Whatever ends while a server runs or starts, nothing goes on without a user.
func TestNoServerIsLeftWithoutAUser(t *testing.T) {
	dataDir := t.TempDir()
	server := openForTest(t, dataDir)
	programs := server.programs
	if err := server.Close(); err != nil {
		t.Fatal(err)
	}

	t.Run("a start that is cancelled", func(t *testing.T) {
		for _, after := range []time.Duration{0, 5 * time.Millisecond, 20 * time.Millisecond, 60 * time.Millisecond} {
			ctx, cancel := context.WithTimeout(t.Context(), after)
			started, err := open(ctx, dataDir, nil, func(int) (*harnessinstall.PostgresPrograms, error) { return programs, nil })
			cancel()
			if err == nil {
				if err := started.Close(); err != nil {
					t.Fatal(err)
				}
			}
			if server.runs(context.Background()) {
				t.Fatalf("cancelled after %s, it left a server: %v", after, err)
			}
		}
	})

	// The process that makes an upgrade ends without a word, and leaves the
	// server it was filling.
	t.Run("an upgrade that is cut short", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows does not rename the directory of a running server")
		}
		abandoned := openForTest(t, dataDir)
		abandoned.inUse.Drop()
		unfinishedOne := &Server{root: server.root, directory: server.directory + unfinished, user: server.user}
		if err := os.Rename(server.directory, unfinishedOne.directory); err != nil {
			t.Fatal(err)
		}
		next := openForTest(t, dataDir)
		if unfinishedOne.runs(t.Context()) {
			t.Error("the unfinished server still runs")
		}
		if got := query(t, next, "SELECT 'ready'"); got != "ready" {
			t.Fatalf("got %q", got)
		}
	})
}
