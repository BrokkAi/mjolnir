// Opening the store with psql, for a person or a script that looks into it.

package store

import (
	"context"
	"net/url"
	"os/exec"
	"strings"

	"github.com/jackc/pgx/v5"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// Psql is psql on this process's store, and what to add to its environment.
// Its transactions only read unless it asks for something else: a daemon does
// not notice what others write, and remembers what it read.
//
// It runs before CloseAll, which can stop the server.
func Psql(ctx context.Context, arguments []string) (_ *exec.Cmd, environment []string, err error) {
	presence, err := PresenceHere()
	if err != nil {
		return nil, nil, err
	}
	if presence != PresenceReady {
		return nil, nil, l10n.Errorf("there is no PostgreSQL store yet; the Mjolnir daemon makes one when it starts")
	}
	location := DatabasePath()
	database, err := databaseAtReporting(ctx, location, false, nil)
	if err != nil {
		return nil, nil, err
	}
	var program, address string
	if database.private != nil {
		program = database.private.Program("psql")
		address, err = database.private.URL()
	} else {
		if program, err = exec.LookPath("psql"); err != nil {
			return nil, nil, l10n.Errorf("psql is not on this computer. Install PostgreSQL's client programs.")
		}
		var chosen server
		chosen, err = serverFor(dataDirFrom(location))
		address = chosen.url
	}
	if err != nil {
		return nil, nil, err
	}
	address, password, err := withoutPassword(address)
	if err != nil {
		return nil, nil, err
	}
	// The other users of this computer can see the arguments.
	if password != "" {
		environment = append(environment, "PGPASSWORD="+password)
	}
	path := pgx.Identifier{database.schema}.Sanitize() + ",public"
	environment = append(environment, "PGOPTIONS=-c default_transaction_read_only=on -c search_path="+
		strings.NewReplacer(`\`, `\\`, " ", `\ `).Replace(path))
	return exec.Command(program, append([]string{"--dbname=" + address}, arguments...)...), environment, nil
}

// withoutPassword takes the password out of a connection URL.
func withoutPassword(address string) (rest, password string, err error) {
	parsed, err := url.Parse(address)
	if err != nil || parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" {
		// Not repeated: it may hold a password.
		return "", "", l10n.Errorf("the address of the database is not a URL such as postgres://user@host:5432/database, which psql needs here")
	}
	query := parsed.Query()
	password = query.Get("password")
	query.Del("password")
	parsed.RawQuery = query.Encode()
	if given, has := parsed.User.Password(); has {
		password = given
		parsed.User = url.User(parsed.User.Username())
	}
	return parsed.String(), password, nil
}
