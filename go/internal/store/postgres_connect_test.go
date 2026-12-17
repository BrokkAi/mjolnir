package store

import (
	"context"
	"database/sql/driver"
	"errors"
	"testing"

	"github.com/jackc/pgx/v5/pgconn"
)

// fullServer refuses as many connections as it is told to, as a PostgreSQL
// server does whose max_connections are all in use.
type fullServer struct {
	refusals int
	asked    int
}

func (s *fullServer) Driver() driver.Driver { return nil }

func (s *fullServer) Connect(context.Context) (driver.Conn, error) {
	s.asked++
	if s.asked <= s.refusals {
		return nil, &pgconn.PgError{Code: "53300", Message: "sorry, too many clients already"}
	}
	return nil, nil
}

func TestAConnectionWaitsWhileTheServerHasNoneLeft(t *testing.T) {
	server := &fullServer{refusals: 2}
	if _, err := (waitingConnector{server}).Connect(context.Background()); err != nil || server.asked != 3 {
		t.Fatalf("asked %d times: %v", server.asked, err)
	}

	// Whoever gives up waiting learns what the server said.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	server = &fullServer{refusals: 1000}
	_, err := (waitingConnector{server}).Connect(ctx)
	var refused *pgconn.PgError
	if !errors.As(err, &refused) || server.asked != 1 {
		t.Fatalf("asked %d times: %v", server.asked, err)
	}
}
