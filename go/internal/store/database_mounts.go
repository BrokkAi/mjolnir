// Port of mj-store/src/database/mounts.rs.

package store

import (
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// RememberMountSources atomically applies the controller's MRU policy for
// newly used mount sources.
func RememberMountSources(host string, mounts []core.AdditionalMount) error {
	if len(mounts) == 0 {
		return nil
	}
	sources := make([]string, 0, len(mounts))
	for _, mount := range mounts {
		sources = append(sources, mount.Source)
	}
	_, err := submitDatabaseWrite("remember_mount_sources", func(*Connection) (struct{}, error) {
		return struct{}{}, rememberSources(DatabasePath(), host, sources)
	})
	return err
}

func writeMountHistory(tx *Transaction, host string, sources []string) ([]string, error) {
	if _, err := tx.Exec("DELETE FROM mount_history WHERE host = ?1", host); err != nil {
		return nil, err
	}
	written := make([]string, 0, min(len(sources), 20))
	for _, source := range sources {
		if len(written) == 20 {
			break
		}
		if slices.ContainsFunc(written, func(existing string) bool { return core.HostPathEqual(existing, source) }) {
			continue
		}
		if _, err := tx.Exec("INSERT INTO mount_history(host, source, ordinal) VALUES (?1, ?2, ?3)",
			host, pathToBlob(source), int64(len(written))); err != nil {
			return nil, err
		}
		written = append(written, source)
	}
	return written, nil
}

func writeHostContainerSize(tx *Transaction, host string, size core.HostContainerSize) error {
	if strings.TrimSpace(host) == "" {
		return errors.New("container size host is empty")
	}
	if uint64(size.Cpus) > math.MaxInt64 {
		return errors.New("container CPU count exceeds SQLite range: out of range integral type conversion attempted")
	}
	if size.MemoryBytes > math.MaxInt64 {
		return errors.New("container memory exceeds SQLite range: out of range integral type conversion attempted")
	}
	cpus, memory := int64(size.Cpus), int64(size.MemoryBytes)
	if cpus <= 0 || memory <= 0 {
		return errors.New("container size values must be positive")
	}
	_, err := tx.Exec(`INSERT INTO host_container_sizes(host, cpus, memory_bytes)
         VALUES (?1, ?2, ?3)
         ON CONFLICT(host) DO UPDATE SET cpus = excluded.cpus, memory_bytes = excluded.memory_bytes`,
		host, cpus, memory)
	return err
}

func RememberProjectDirectory(host string, directory string) error {
	host = "project:" + host
	_, err := submitDatabaseWrite("remember_project_directory", func(*Connection) (struct{}, error) {
		return struct{}{}, rememberSources(DatabasePath(), host, []string{directory})
	})
	return err
}

func rememberSources(path, host string, newSources []string) error {
	connection, err := open(path)
	if err != nil {
		return err
	}
	defer connection.Close()
	tx, err := connection.BeginWith(TransactionImmediate)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := rememberSourcesIn(tx, host, newSources, nil); err != nil {
		return err
	}
	return tx.Commit()
}

// rememberSourcesIn removes forgotten from the host's current history, then
// moves newSources to its front, within tx, keeping the 20 most recent. It
// returns the list it wrote.
func rememberSourcesIn(tx *Transaction, host string, newSources, forgotten []string) ([]string, error) {
	sources, err := valuesQueryMap(tx, "SELECT source FROM mount_history WHERE host = ?1 ORDER BY ordinal", []any{host},
		func(rows *sql.Rows) (string, error) {
			var blob any
			if err := rows.Scan(&blob); err != nil {
				return "", err
			}
			bytes, ok := blob.([]byte)
			if !ok {
				_, _, err := blobOrNull(blob)
				if err == nil {
					err = errors.New("Invalid column type Null")
				}
				return "", err
			}
			return blobToPath(bytes), nil
		})
	if err != nil {
		return nil, err
	}
	sources = slices.DeleteFunc(sources, func(existing string) bool {
		return slices.ContainsFunc(forgotten, func(source string) bool { return core.HostPathEqual(existing, source) })
	})
	// The writer keeps the first occurrence, so saved mounts win even
	// when the editor also forgot their sources.
	return writeMountHistory(tx, host, slices.Concat(newSources, sources))
}
