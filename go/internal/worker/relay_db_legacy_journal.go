// Port of mj-worker/src/relay/db/legacy_journal.rs.
//
// Strict read-only access to journals written by legacy relay versions.

package worker

import (
	"bufio"
	"compress/gzip"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// relayPathExists is Rust's Path::exists: false on any metadata error.
func relayPathExists(path string) bool {
	_, err := os.Stat(path)
	return err == nil
}

// relayJournalIsGz is Rust's `path.extension() == Some("gz")`. Like Rust, a
// name that is only a leading dot and an extension (".gz") has none.
func relayJournalIsGz(path string) bool {
	name := filepath.Base(path)
	dot := strings.LastIndexByte(name, '.')
	return dot > 0 && name[dot+1:] == "gz"
}

// RelayJournalSpan is the range of ordinals one journal file holds.
type RelayJournalSpan struct {
	// fileFirstOrdinal is the physical first ordinal in the file.
	fileFirstOrdinal uint64
	fileLastOrdinal  uint64
}

func sealedRelayJournalMetadata(path string) (RelayJournalSpan, error) {
	name := filepath.Base(path)
	if !utf8.ValidString(name) {
		return RelayJournalSpan{}, fmt.Errorf("relay segment has a non-UTF-8 name: %s", path)
	}
	rangeText, named := strings.CutPrefix(name, "segment-")
	if named {
		rangeText, named = strings.CutSuffix(rangeText, ".jsonl.gz")
	}
	if !named {
		return RelayJournalSpan{}, fmt.Errorf("invalid sealed relay segment name %s", path)
	}
	firstText, lastText, found := strings.Cut(rangeText, "-")
	if !found {
		return RelayJournalSpan{}, fmt.Errorf("invalid sealed relay segment range %s", path)
	}
	first, err := parseRustU64(firstText)
	if err != nil {
		return RelayJournalSpan{}, fmt.Errorf("parse first ordinal from %s: %w", path, err)
	}
	last, err := parseRustU64(lastText)
	if err != nil {
		return RelayJournalSpan{}, fmt.Errorf("parse last ordinal from %s: %w", path, err)
	}
	if first == 0 || first > last {
		return RelayJournalSpan{}, fmt.Errorf("invalid sealed relay segment range %d-%d", first, last)
	}
	return RelayJournalSpan{
		fileFirstOrdinal: first,
		fileLastOrdinal:  last,
	}, nil
}

// parseRustU64 is Rust's `str::parse::<u64>`: ASCII digits with an optional
// leading '+', with Rust's error texts.
func parseRustU64(text string) (uint64, error) {
	if text == "" {
		return 0, errors.New("cannot parse integer from empty string")
	}
	digits := strings.TrimPrefix(text, "+")
	if digits == "" {
		return 0, errors.New("invalid digit found in string")
	}
	for _, character := range digits {
		if character < '0' || character > '9' {
			return 0, errors.New("invalid digit found in string")
		}
	}
	value, err := strconv.ParseUint(digits, 10, 64)
	if err != nil {
		return 0, errors.New("number too large to fit in target type")
	}
	return value, nil
}

// relayJournalVisitor receives each record of a journal file and its encoded
// length. Returning stop=true ends the scan (Rust's ControlFlow::Break);
// false continues it.
type relayJournalVisitor func(event core.RelayEvent, encodedLen int) (stop bool, err error)

// visitRelayJournalFile reads a legacy journal file strictly and read-only:
// an unparseable terminated record fails the read, and a torn tail (a final
// record with no trailing newline) ends it cleanly without touching the file.
func visitRelayJournalFile(path string, visitor relayJournalVisitor) error {
	if !relayPathExists(path) {
		return nil
	}
	file, err := os.Open(path)
	if err != nil {
		return fmt.Errorf("open %s: %w", path, err)
	}
	defer file.Close() //nolint:errcheck // read-only handle
	var reader *bufio.Reader
	if relayJournalIsGz(path) {
		// flate2's GzDecoder reports a bad header on the first read; Go's
		// reader reports it here, under the same context.
		decoder, err := gzip.NewReader(bufio.NewReader(file))
		if err != nil {
			return fmt.Errorf("read relay journal %s: %w", path, err)
		}
		// flate2's GzDecoder reads a single gzip member.
		decoder.Multistream(false)
		defer decoder.Close() //nolint:errcheck // read-only handle
		reader = bufio.NewReader(decoder)
	} else {
		reader = bufio.NewReader(file)
	}
	var line []byte
	var offset uint64
	for {
		consumed, terminated, err := core.ReadBoundedLine(reader, &line, core.RelayEventByteBudget)
		if err != nil {
			return fmt.Errorf("read relay journal %s: %w", path, err)
		}
		if consumed == 0 || !terminated {
			return nil
		}
		recordOffset := offset
		if offset > math.MaxUint64-uint64(consumed) {
			return errors.New("relay journal length overflow")
		}
		offset += uint64(consumed)
		if len(line) == 0 {
			continue
		}
		var event core.RelayEvent
		if err := json.Unmarshal(line, &event); err != nil {
			return fmt.Errorf("parse relay journal %s at byte offset %d: %w", path, recordOffset, err)
		}
		stop, err := visitor(event, len(line))
		if err != nil {
			return err
		}
		if stop {
			return nil
		}
	}
}
