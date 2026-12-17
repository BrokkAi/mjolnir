// `mj database`: which PostgreSQL database the sessions are in, and moving
// them to another one.

package cli

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"strings"

	"github.com/charmbracelet/x/term"
	"github.com/spf13/cobra"

	"github.com/BrokkAi/mjolnir/go/internal/controller"
	"github.com/BrokkAi/mjolnir/go/internal/core"
	"github.com/BrokkAi/mjolnir/go/internal/l10n"
	"github.com/BrokkAi/mjolnir/go/internal/store"
)

// databaseArgs are the arguments of `mj database`.
type databaseArgs struct{ command databaseCommand }

func (args *databaseArgs) bind(cmd *cobra.Command, run func() error) {
	meta := clapOf(cmd)

	var status databaseCommandStatus
	statusCmd := subcommand("status", "Show which PostgreSQL database holds the sessions, and the daemon that uses it")
	meta.subcommand(statusCmd)
	clapOf(statusCmd).flag(&status.json, "json", "Emit one JSON object")
	leaf(statusCmd, func() error {
		args.command = status
		return run()
	})

	var psql databaseCommandPsql
	psqlCmd := subcommand("psql", "Open the sessions' database with psql, which can read it and not change it")
	meta.subcommand(psqlCmd)
	clapOf(psqlCmd).positional("args", "Arguments for psql, such as `-c 'SELECT count(*) FROM sessions'`", appendString(&psql.arguments), multiple(), trailingHyphenValues())
	leaf(psqlCmd, func() error {
		args.command = psql
		return run()
	})

	var move databaseCommandMove
	moveCmd := subcommand("move", "Copy the sessions to another PostgreSQL database and use that one from then on. Stops the daemon meanwhile, and leaves the old database as it is, marked as moved")
	meta.subcommand(moveCmd)
	moveClap := clapOf(moveCmd)
	moveClap.positional("to", "The database, as postgres://user@host:5432/database, or `private` for the server that Mjolnir runs itself", storeString(&move.to), required())
	moveClap.option("schema", "The PostgreSQL schema to use there, when an administrator set one aside", storeString(&move.schema), withValueName("NAME"))
	moveClap.flag(&move.passwordStdin, "password-stdin", "Read the database password from standard input. It is kept in secrets.toml")
	leaf(moveCmd, func() error {
		args.command = move
		return run()
	})
	group(cmd, true, nil)
}

// databaseCommand is a `mj database` subcommand.
//
//sumtype:decl
type databaseCommand interface{ isDatabaseCommand() }

type databaseCommandStatus struct{ json bool }

type databaseCommandPsql struct{ arguments []string }

type databaseCommandMove struct {
	to, schema    string
	passwordStdin bool
}

func (databaseCommandStatus) isDatabaseCommand() {}
func (databaseCommandPsql) isDatabaseCommand()   {}
func (databaseCommandMove) isDatabaseCommand()   {}

func runDatabaseCommand(ctx context.Context, args databaseArgs) error {
	move, moving := args.command.(databaseCommandMove)
	// Inside the container, stopping the daemon would end this command too.
	if moving && daemonConfiguredForContainer(ctx) {
		return l10n.Errorf("this instance runs its daemon in a container, so its store is in the container's volume " +
			"and `mj database move` cannot reach it")
	}
	// A password may be asked for at the terminal, and psql is used there.
	_, shell := args.command.(databaseCommandPsql)
	forwarded, err := runWhereDaemonLives(ctx, daemonForwardedArgs(), shell || moving && !move.passwordStdin)
	if err != nil || forwarded {
		return err
	}
	switch command := args.command.(type) {
	case databaseCommandStatus:
		return databaseStatus(ctx, command)
	case databaseCommandPsql:
		return runPsql(ctx, command)
	case databaseCommandMove:
		return moveDatabase(ctx, command)
	default:
		panic("unreachable")
	}
}

func databaseStatus(ctx context.Context, command databaseCommandStatus) error {
	status, err := store.ReadDatabaseStatus(ctx)
	if err != nil {
		return err
	}
	if command.json {
		return json.NewEncoder(os.Stdout).Encode(struct {
			Address  string `json:"address"`
			Setting  string `json:"setting,omitempty"`
			Private  bool   `json:"private"`
			Schema   string `json:"schema"`
			Version  string `json:"server_version"`
			Revision int64  `json:"revision"`
			StoreID  string `json:"store_id"`
			Bytes    int64  `json:"bytes"`
			Open     int64  `json:"connections"`
			Allowed  int64  `json:"max_connections"`
			Daemon   string `json:"daemon,omitempty"`
			Fenced   bool   `json:"fenced"`
		}{status.Address, status.Setting, status.Private, status.Schema, status.Version, status.Revision,
			status.StoreID, status.Bytes, status.Connections, status.MaxConnections, status.Leader, status.Fence != nil})
	}
	for _, line := range status.Lines() {
		fmt.Println(line)
	}
	return nil
}

func runPsql(ctx context.Context, arguments databaseCommandPsql) error {
	command, environment, err := store.Psql(ctx, arguments.arguments)
	if err != nil {
		return err
	}
	command.Env = append(os.Environ(), environment...)
	command.Stdin, command.Stdout, command.Stderr = os.Stdin, os.Stdout, os.Stderr
	// An interrupt at the terminal is for psql, which cancels a query with it.
	// This process stays, since it may keep the server running.
	interrupts := make(chan os.Signal, 1)
	signal.Notify(interrupts, os.Interrupt)
	defer signal.Stop(interrupts)
	if err := core.SpawnChild(command); err != nil {
		return l10n.Errorf("run psql: %w", err)
	}
	var failed *exec.ExitError
	if err := command.Wait(); errors.As(err, &failed) {
		return &exitStatus{code: max(failed.ExitCode(), 1)}
	} else if err != nil {
		return l10n.Errorf("run psql: %w", err)
	}
	return nil
}

// databasePasswordSecrets are the entries of secrets.toml for the password.
// The new one takes the name that the configuration does not use, so that the
// configuration always finds the password of the database it names.
var databasePasswordSecrets = [2]string{"MJ_DATABASE_PASSWORD", "MJ_DATABASE_PASSWORD_2"}

// databaseDestination is where `mj database move` goes, and how the
// configuration says so.
type databaseDestination struct {
	target   store.MoveTarget
	config   core.DatabaseConfig
	password string
}

func newDatabaseDestination(command databaseCommandMove, password string) (databaseDestination, error) {
	if command.to == "private" {
		if command.schema != "" || command.passwordStdin {
			return databaseDestination{}, l10n.Errorf("Mjolnir's own server takes no --schema and no --password-stdin")
		}
		return databaseDestination{}, nil
	}
	parsed, err := url.Parse(command.to)
	if err != nil || parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" {
		// Not repeated: what does not parse may hold a password.
		return databaseDestination{}, l10n.Errorf("the destination is neither `private` nor a PostgreSQL URL such as postgres://user@host:5432/database")
	}
	query := parsed.Query()
	if password == "" {
		if password, _ = parsed.User.Password(); password == "" {
			password = query.Get("password")
		}
	}
	if query.Has("password") {
		query.Del("password")
		parsed.RawQuery = query.Encode()
	}
	if parsed.User != nil {
		parsed.User = url.User(parsed.User.Username())
	}
	destination := databaseDestination{password: password,
		config: core.DatabaseConfig{URL: parsed.String(), Schema: command.schema}}
	if password != "" {
		parsed.User = url.UserPassword(parsed.User.Username(), password)
	}
	destination.target = store.MoveTarget{URL: parsed.String(), Schema: command.schema}
	return destination, nil
}

// configure makes the destination the configured database.
func (d databaseDestination) configure() error {
	if d.password != "" {
		current, err := core.DatabaseConfigLoad(core.ConfigPath())
		if err != nil {
			return err
		}
		name := databasePasswordSecrets[0]
		if current.Password == (core.EnvironmentValueFromSecret{Value: name}) {
			name = databasePasswordSecrets[1]
		}
		if err := core.SaveSecrets(core.SecretsPathBeside(core.ConfigPath()), map[string]string{name: d.password}); err != nil {
			return err
		}
		d.config.Password = core.EnvironmentValueFromSecret{Value: name}
	}
	_, _, err := core.ConfigUpdate(func(config *core.Config) (struct{}, error) {
		config.Database = d.config
		return struct{}{}, nil
	})
	return err
}

// askDatabasePassword asks at the terminal.
func askDatabasePassword() (string, error) {
	fmt.Fprint(os.Stderr, l10n.T("Database password: "))
	typed, err := term.ReadPassword(os.Stdin.Fd())
	fmt.Fprintln(os.Stderr)
	return string(typed), err
}

// moveDatabase copies the store and then switches to the copy. What switches
// is one write of config.toml; before it the old database is the store and
// after it the new one, whatever else is left undone.
func moveDatabase(ctx context.Context, command databaseCommandMove) (err error) {
	if err := core.EnsureMayControlStore(core.CurrentDataLayout().Root(), "move the Mjolnir store"); err != nil {
		return err
	}
	var password string
	if command.passwordStdin {
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		if err != nil && !errors.Is(err, io.EOF) {
			return l10n.Errorf("read the password: %w", err)
		}
		password = strings.TrimRight(line, "\r\n")
	}
	destination, err := newDatabaseDestination(command, password)
	if err != nil {
		return err
	}
	// The daemon is stopped only for a destination that answers.
	if destination.target.URL != "" {
		err := store.CheckMoveTarget(ctx, destination.target)
		if store.NeedsPassword(err) && destination.password == "" && term.IsTerminal(os.Stdin.Fd()) {
			if password, err = askDatabasePassword(); err != nil {
				return l10n.Errorf("read the password: %w", err)
			}
			if destination, err = newDatabaseDestination(command, password); err != nil {
				return err
			}
			err = store.CheckMoveTarget(ctx, destination.target)
		}
		if err != nil {
			return err
		}
	}
	startup, err := acquireStartGuard(ctx, core.CurrentDataLayout().DaemonStartLock())
	if err != nil {
		return err
	}
	stopped, err := stopInstanceHolding(ctx, startup, false)
	if err == nil {
		err = moveStoppedStore(ctx, destination)
	}
	// The next daemon reads the configuration again, and so does this client.
	err = errors.Join(err, store.CloseAll(true))
	startup.release()
	if !stopped || err == nil && store.DatabaseVariable() != "" {
		return err
	}
	// The daemon was running, so it runs again, also when the move failed.
	if _, startErr := ConnectOrStart(ctx); startErr != nil {
		return errors.Join(err, l10n.Errorf("start the Mjolnir daemon again: %w", startErr))
	}
	return err
}

func moveStoppedStore(ctx context.Context, destination databaseDestination) error {
	guard, err := controller.ControllerStoreGuardAcquire()
	if err != nil {
		return err
	}
	defer guard.Drop()
	variable := store.DatabaseVariable()
	presence, err := store.PresenceHere()
	if err != nil {
		return err
	}
	if presence == store.PresenceNone && variable == "" && destination.target.URL != "" {
		// There is nothing to copy. The first daemon makes the store there,
		// or takes over the one it finds.
		if err := destination.configure(); err != nil {
			return err
		}
		fmt.Println(l10n.F("Mjolnir keeps its sessions in %s from now on.", core.RedactDatabaseURL(destination.config.URL)))
		return nil
	}
	say := func(words l10n.Message) { fmt.Fprintln(os.Stderr, words.In(l10n.Current())) }
	owned, err := store.TakeStore(ctx, say)
	if err != nil {
		return err
	}
	defer owned.Release()
	move, err := owned.CopyTo(ctx, destination.target, say)
	if err != nil {
		return err
	}
	defer move.Release()
	if err := move.Finish(func() error {
		if variable != "" {
			return nil
		}
		return destination.configure()
	}); err != nil {
		return err
	}
	switch {
	case move.Already:
		fmt.Println(l10n.F("The sessions are in %s already.", move.Address))
	case variable == "":
		fmt.Println(l10n.F("The sessions are now in %s. The old database is left as it was, and no daemon will start on it.", move.Address))
	default:
		fmt.Println(l10n.F("The sessions are now in %s, and no daemon will start on the old database. Set %s to the new one before you start Mjolnir again.",
			move.Address, variable))
	}
	return nil
}
