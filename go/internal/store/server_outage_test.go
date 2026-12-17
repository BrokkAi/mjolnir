package store

import (
	"bytes"
	"errors"
	"io"
	"net"
	"net/url"
	"os"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jackc/pgx/v5"
)

// unreliableServer stands between the store and its PostgreSQL server. It
// passes everything on until it is told to lose a commit.
type unreliableServer struct {
	t        *testing.T
	address  string
	behind   string
	incoming net.Listener

	mu sync.Mutex
	// lose takes the next commit. The store gets no answer to it, and loses
	// the connection when lose returns. forward passes the commit on and waits
	// for the server to answer it.
	lose    func(forward func())
	clients []net.Conn
}

// answers is what a server says to one client. Once silent it goes nowhere.
type answers struct {
	client net.Conn
	silent atomic.Bool
	heard  chan struct{}
}

func (a *answers) Write(data []byte) (int, error) {
	if a.silent.Load() {
		select {
		case a.heard <- struct{}{}:
		default:
		}
		return len(data), nil
	}
	return a.client.Write(data)
}

func startUnreliableServer(t *testing.T) *unreliableServer {
	t.Helper()
	address := os.Getenv(testDatabaseURLEnv)
	config, err := pgx.ParseConfig(address)
	if err != nil {
		t.Fatal("the test server's address is not valid")
	}
	s := &unreliableServer{t: t, behind: net.JoinHostPort(config.Host, strconv.Itoa(int(config.Port)))}
	s.listen("127.0.0.1:0")
	s.address = s.incoming.Addr().String()
	host, port, _ := net.SplitHostPort(s.address)
	through := url.URL{Scheme: "postgres", User: url.UserPassword(config.User, config.Password), Path: "/" + config.Database,
		RawQuery: url.Values{"host": {host}, "port": {port}, "sslmode": {"disable"}}.Encode()}
	t.Setenv(testDatabaseURLEnv, through.String())
	t.Cleanup(s.stop)
	return s
}

func (s *unreliableServer) listen(address string) {
	incoming, err := net.Listen("tcp", address)
	if err != nil {
		s.t.Error(err)
		return
	}
	s.incoming = incoming
	go func() {
		for {
			client, err := incoming.Accept()
			if err != nil {
				return
			}
			go s.serve(client)
		}
	}()
}

// stop ends every connection and refuses new ones.
func (s *unreliableServer) stop() {
	_ = s.incoming.Close()
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, client := range s.clients {
		_ = client.Close()
	}
	s.clients = nil
}

func (s *unreliableServer) serve(client net.Conn) {
	defer client.Close()
	server, err := net.Dial("tcp", s.behind)
	if err != nil {
		return
	}
	defer server.Close()
	s.mu.Lock()
	s.clients = append(s.clients, client)
	s.mu.Unlock()
	back := &answers{client: client, heard: make(chan struct{}, 1)}
	go func() {
		_, _ = io.Copy(back, server)
		_ = client.Close()
	}()
	buffer := make([]byte, 64*1024)
	for {
		count, err := client.Read(buffer)
		if err != nil {
			return
		}
		message := buffer[:count]
		if bytes.Contains(message, []byte("commit\x00")) {
			s.mu.Lock()
			lose := s.lose
			s.lose = nil
			s.mu.Unlock()
			if lose != nil {
				back.silent.Store(true)
				lose(func() {
					_, _ = server.Write(message)
					<-back.heard
				})
				_ = client.Close()
				// The server has not noticed.
				<-s.t.Context().Done()
				return
			}
		}
		if _, err := server.Write(message); err != nil {
			return
		}
	}
}

func (s *unreliableServer) loseNext(lose func(forward func())) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.lose = lose
}

// A commit whose answer is lost is reported as what became of it: the callers
// undo, outside the store, what goes with a change that failed.
func TestACommitWhoseAnswerIsLostIsReportedAsWhatHappened(t *testing.T) {
	server := startUnreliableServer(t)
	owner, err := startDatabaseWriterAt(t.TempDir()+"/mj.sqlite3", false)
	if err != nil {
		t.Fatal(err)
	}
	defer owner.Shutdown() //nolint:errcheck // the test is over
	write := func(number int64) error {
		_, err := DatabaseWriterExecute(owner.Writer(), "test", func(connection *Connection) (struct{}, error) {
			_, err := connection.Exec("UPDATE decision_card_sequence SET seq = $1", number)
			return struct{}{}, err
		})
		return err
	}
	stored := func() (number int64) {
		t.Helper()
		number, err := DatabaseWriterExecute(owner.Writer(), "test", func(connection *Connection) (int64, error) {
			err := connection.QueryRow("SELECT seq FROM decision_card_sequence").Scan(&number)
			return number, err
		})
		if err != nil {
			t.Fatal(err)
		}
		return number
	}
	if err := write(100); err != nil {
		t.Fatal(err)
	}

	server.loseNext(func(forward func()) { forward() })
	if err := write(200); err != nil || stored() != 200 {
		t.Errorf("a commit that arrived: %v, stored %d", err, stored())
	}

	// The server never hears of the end of this one, and goes on with it.
	_ = DrainMailboxReloaded()
	server.loseNext(func(func()) {})
	if err := write(300); err == nil || errors.As(err, new(CommitUnknown)) || stored() != 200 {
		t.Errorf("a commit that did not arrive: %v, stored %d", err, stored())
	}
	if !DrainMailboxReloaded() {
		t.Error("the mailbox was not told to look for messages that nobody announced")
	}

	// The server is restarted: the answer is lost, nothing connects for a
	// while, and the writes that wait go on afterwards.
	server.loseNext(func(forward func()) {
		forward()
		server.stop()
		time.AfterFunc(300*time.Millisecond, func() { server.listen(server.address) })
	})
	if err := errors.Join(write(400), write(500)); err != nil || stored() != 500 {
		t.Errorf("writes during a restart: %v, stored %d", err, stored())
	}
}
