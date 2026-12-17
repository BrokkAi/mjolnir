// Port of mj-store/src/database/values.rs.

package store

import (
	"database/sql"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"unicode/utf16"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// storedSessionState reads a stored session state. The schema's CHECK
// constraint admits only known session states.
func storedSessionState(value string) core.SessionState {
	state, ok := core.SessionStateFromStored(value)
	if !ok {
		panic("schema CHECK admits only known session states")
	}
	return state
}

// pathToBlob is a path's stored form: its bytes on Unix, its UTF-16LE code
// units on Windows, as Rust stores an OsStr.
func pathToBlob(path string) []byte {
	if runtime.GOOS != "windows" {
		return []byte(path)
	}
	wide := utf16.Encode([]rune(path))
	blob := make([]byte, 0, 2*len(wide))
	for _, unit := range wide {
		blob = binary.LittleEndian.AppendUint16(blob, unit)
	}
	return blob
}

// blobToPath reads a path stored by pathToBlob. On Windows a trailing odd
// byte is ignored, as Rust's as_chunks does.
func blobToPath(bytes []byte) string {
	if runtime.GOOS != "windows" {
		return string(bytes)
	}
	wide := make([]uint16, 0, len(bytes)/2)
	for index := 0; index+1 < len(bytes); index += 2 {
		wide = append(wide, binary.LittleEndian.Uint16(bytes[index:]))
	}
	return string(utf16.Decode(wide))
}

// blobOrNull is Rust's ValueRefExt::blob_or_null on a column value scanned
// into an any: false for SQL NULL, the bytes for a BLOB, and rusqlite's
// invalid-type error for any other storage class.
func blobOrNull(value any) ([]byte, bool, error) {
	switch value := value.(type) {
	case nil:
		return nil, false, nil
	case []byte:
		return value, true, nil
	case int64:
		return nil, false, fmt.Errorf("Invalid column type Integer")
	case float64:
		return nil, false, fmt.Errorf("Invalid column type Real")
	case string:
		return nil, false, fmt.Errorf("Invalid column type Text")
	default:
		return nil, false, fmt.Errorf("Invalid column type %T", value)
	}
}

// valuesQueryMap runs query and decodes every row with scan, collecting the
// results: rusqlite's prepare(..).query_map(..).collect(). The rows are
// closed before it returns, so the caller may write on the same connection.
// storedScalar scans a column holding the JSON text of one value: a string, a
// whole number as int64, and nil for null or no value. Anything else is kept
// as a value of no expected type.
type storedScalar struct{ value any }

// Scan reads the column.
func (s *storedScalar) Scan(source any) error {
	var text []byte
	switch source := source.(type) {
	case nil:
		s.value = nil
		return nil
	case []byte:
		text = source
	case string:
		text = []byte(source)
	default:
		return fmt.Errorf("a JSON value arrived as %T", source)
	}
	if number, err := strconv.ParseInt(string(text), 10, 64); err == nil {
		s.value = number
		return nil
	}
	var decoded any
	if err := json.Unmarshal(text, &decoded); err != nil {
		return err
	}
	switch decoded := decoded.(type) {
	case nil, string:
		s.value = decoded
	default:
		s.value = json.RawMessage(slices.Clone(text))
	}
	return nil
}

// setExcluded is the assignments of an ON CONFLICT DO UPDATE that replaces
// the whole row: columns is the comma-separated list the INSERT names.
func setExcluded(columns string) string {
	var assignments []string
	for column := range strings.SplitSeq(columns, ",") {
		column = strings.TrimSpace(column)
		assignments = append(assignments, column+"=excluded."+column)
	}
	return strings.Join(assignments, ",")
}

func valuesQueryMap[T any](conn Queryer, query string, args []any, scan func(rows *sql.Rows) (T, error)) ([]T, error) {
	rows, err := conn.Query(query, args...)
	if err != nil {
		return nil, err
	}
	return valuesScanRows(rows, scan)
}

func valuesScanRows[T any](rows *sql.Rows, scan func(rows *sql.Rows) (T, error)) ([]T, error) {
	var collected []T
	for rows.Next() {
		value, err := scan(rows)
		if err != nil {
			rows.Close()
			return nil, err
		}
		collected = append(collected, value)
	}
	if err := errors.Join(rows.Err(), rows.Close()); err != nil {
		return nil, err
	}
	return collected, nil
}

// valuesOptional is rusqlite's query_row(..).optional(): false without an
// error when the query returned no row.
func valuesOptional(err error) (bool, error) {
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}
