// Where the daemon's store is: the PostgreSQL database of `[database]`.

package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net/url"
	"os"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/l10n"
)

// DatabaseConfig is the `[database]` table: a PostgreSQL server that someone
// else runs. Without it the daemon runs a private server of its own.
type DatabaseConfig struct {
	// URL is the connection URL, without a password.
	URL string `json:"url" toml:"url"`
	// Password names the password, in secrets.toml or the environment. Nil
	// leaves it to the server's other methods: a client certificate, peer
	// authentication, or ~/.pgpass.
	Password EnvironmentValue `json:"password" toml:"password"`
	// Schema is the PostgreSQL schema to use, where an administrator gives
	// each application one. Empty is the instance's own.
	Schema string `json:"schema" toml:"schema"`
}

// IsDefault reports that no server is configured.
func (d DatabaseConfig) IsDefault() bool { return d == DatabaseConfig{} }

func (d DatabaseConfig) MarshalJSON() ([]byte, error) {
	var object serdeObject
	object.fieldUnless(d.URL == "", "url", d.URL)
	object.fieldUnless(d.Password == nil, "password", d.Password)
	object.fieldUnless(d.Schema == "", "schema", d.Schema)
	return object.finish()
}

func (d *DatabaseConfig) UnmarshalJSON(data []byte) error {
	var stored struct {
		URL      string          `json:"url"`
		Password json.RawMessage `json:"password"`
		Schema   string          `json:"schema"`
	}
	if err := json.Unmarshal(data, &stored); err != nil {
		return err
	}
	value := DatabaseConfig{URL: stored.URL, Schema: stored.Schema}
	if len(stored.Password) > 0 && string(stored.Password) != "null" {
		password, err := UnmarshalEnvironmentValueJSON(stored.Password)
		if err != nil {
			return err
		}
		value.Password = password
	}
	if err := value.validate(); err != nil {
		return err
	}
	*d = value
	return nil
}

func (d DatabaseConfig) validate() error {
	if d.IsDefault() {
		return nil
	}
	if _, literal := d.Password.(EnvironmentValueLiteral); literal {
		return l10n.NewError("database.password holds the password itself; put it in %s and write password = { from_secret = \"NAME\" }", SecretsFile)
	}
	parsed, err := url.Parse(d.URL)
	if err != nil || parsed.Scheme != "postgres" && parsed.Scheme != "postgresql" {
		// The text is not repeated: what does not parse may hold a password.
		return l10n.NewError("database.url is not a PostgreSQL URL such as postgres://user@host:5432/database")
	}
	_, inURL := parsed.User.Password()
	if inURL || parsed.Query().Has("password") {
		return l10n.NewError("database.url holds a password; put it in %s and write password = { from_secret = \"NAME\" }", SecretsFile)
	}
	return nil
}

// ConnectionURL is the URL with its password, read from the secrets file
// beside configPath or from the environment.
func (d DatabaseConfig) ConnectionURL(configPath string) (string, error) {
	parsed, err := url.Parse(d.URL)
	if err != nil {
		return "", errors.New("database.url does not parse")
	}
	if d.Password == nil {
		return parsed.String(), nil
	}
	password, err := SecretResolverBeside(configPath).resolve("database.password", d.Password)
	if err != nil {
		return "", fmt.Errorf("read database.password: %w", err)
	}
	parsed.User = url.UserPassword(parsed.User.Username(), password)
	return parsed.String(), nil
}

// DatabaseConfigLoad reads the `[database]` table alone. The store opens
// before the rest of the configuration loads, and other commands open it too.
func DatabaseConfigLoad(path string) (DatabaseConfig, error) {
	contents, err := os.ReadFile(path)
	if errors.Is(err, fs.ErrNotExist) {
		return DatabaseConfig{}, nil
	}
	if err != nil {
		return DatabaseConfig{}, fmt.Errorf("read [database] in %s: %w", path, err)
	}
	var document map[string]any
	if _, err := DecodeTOML(string(contents), &document); err != nil {
		return DatabaseConfig{}, fmt.Errorf("parse %s: %w", path, TOMLDocumentError(string(contents), err))
	}
	table, ok := document["database"]
	if !ok {
		return DatabaseConfig{}, nil
	}
	if keys, ok := table.(map[string]any); ok {
		var unread []string
		for key := range keys {
			if key != "url" && key != "password" && key != "schema" {
				unread = append(unread, "database."+key)
			}
		}
		if err := refuseUnreadKeys(path, unread); err != nil {
			return DatabaseConfig{}, err
		}
	}
	data, err := tomlToJSON(table)
	var config DatabaseConfig
	if err == nil {
		err = json.Unmarshal(data, &config)
	}
	if err != nil {
		return DatabaseConfig{}, fmt.Errorf("parse [database] in %s: %w", path, err)
	}
	return config, nil
}

// RedactDatabaseURL is a connection URL fit for a log or a screen.
func RedactDatabaseURL(text string) string {
	parsed, err := url.Parse(text)
	if err != nil || parsed.Host == "" && parsed.Path == "" {
		return "[unreadable]"
	}
	query := parsed.Query()
	for key := range query {
		if strings.Contains(strings.ToLower(key), "password") {
			query.Set(key, "xxxxx")
		}
	}
	parsed.RawQuery = query.Encode()
	return parsed.Redacted()
}
