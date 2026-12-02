// Port of mj-import/src/import/antigravity.rs.

package mjimport

import (
	"bufio"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"os"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/BrokkAi/acp-go/jsonvalue"

	"github.com/BrokkAi/mjolnir/go/internal/core"
)

// antigravityIsCLILog is whether path lies in the Antigravity CLI's store,
// not the IDE's.
func antigravityIsCLILog(path string) bool {
	for _, component := range importPathComponents(path) {
		if component.text == "antigravity-cli" {
			return true
		}
	}
	return false
}

// antigravityCandidates lists the Antigravity CLI conversations in home.
func antigravityCandidates(home string, adapter sessionwikiAdapter, cache *NativeScanCache) ([]nativeCandidate, error) {
	store := adapter.Store()
	if store == nil {
		return nil, nil
	}
	if store.HadError {
		return nil, fmt.Errorf("could not read all Antigravity CLI conversations in %s", home)
	}
	root := importJoin(home, "antigravity-cli")
	summaries, err := antigravityReadSummaries(importJoin(root, "conversation_summaries.db"))
	if err != nil {
		return nil, err
	}
	var candidates []nativeCandidate
	for _, key := range store.Keys {
		id, ok := adapter.NativeID(key)
		if !ok {
			continue
		}
		path := key
		conversations := importJoin(root, "conversations")
		database := importJoin(conversations, id+".db")
		legacy := importJoin(conversations, id+".pb")
		var file string
		var issue *string
		switch {
		case importIsFile(database):
			file = database
		case importIsFile(legacy):
			file = legacy
		default:
			missing := "Antigravity conversation database is missing"
			file, issue = path, &missing
		}
		var metadata NativeMetadata
		if summary, ok := summaries[id]; ok {
			metadata = summary
		} else {
			// Older captures may have no summary. Read the opening log
			// record for a workspace without walking the conversation.
			index := slices.IndexFunc(store.Files, func(log string) bool { return importPathStartsWith(log, path) })
			if index < 0 {
				continue
			}
			log := store.Files[index]
			prelude, err := cache.nativeMetadata(log, func() (*NativeMetadata, error) { return antigravityLogPrelude(log) })
			if err != nil {
				return nil, err
			}
			if prelude == nil {
				continue
			}
			metadata = *prelude
		}
		candidate, err := nativeCandidateFromMetadata(adapter, path, file, metadata, issue)
		if err != nil {
			return nil, err
		}
		if candidate != nil {
			candidates = append(candidates, *candidate)
		}
	}
	return candidates, nil
}

// antigravityLogPrelude is the workspace the first record of a log names.
func antigravityLogPrelude(path string) (*NativeMetadata, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, importIOError(err)
	}
	defer file.Close()
	first, err := bufio.NewReader(file).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, importIOError(err)
	}
	if !utf8.ValidString(first) {
		return nil, errors.New("stream did not contain valid UTF-8")
	}
	row, err := jsonvalue.Parse([]byte(first))
	if err != nil {
		return nil, err
	}
	metadata := &NativeMetadata{}
	for _, field := range []string{"workspaceUri", "workspace_uri", "cwd", "workspace"} {
		if text, ok := importJSONIndex(row, field).(string); ok {
			if cwd, ok := antigravityRecordedPath(text); ok {
				metadata.Cwd = &cwd
			}
			break
		}
	}
	return metadata, nil
}

// antigravityRecordedPath is the directory a recorded workspace names: a
// `file://` URI's local path, or the text itself.
func antigravityRecordedPath(value string) (string, bool) {
	if strings.HasPrefix(value, "file://") {
		path, ok := core.FileURLPath(value)
		if !ok || !utf8.ValidString(path) {
			return "", false
		}
		return path, true
	}
	return value, true
}

// antigravityReadSummaries is the summary row of each conversation in the
// summary database at path; none when it does not exist.
func antigravityReadSummaries(path string) (map[string]NativeMetadata, error) {
	if _, err := os.Stat(path); importIsNotFound(err) {
		return map[string]NativeMetadata{}, nil
	} else if err != nil {
		return nil, importIOError(err)
	}
	conn, err := sql.Open("sqlite", importSQLiteReadOnlyURI(path))
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	columns, err := importSQLiteColumns(conn, "conversation_summaries")
	if err != nil {
		return nil, err
	}
	for _, column := range []string{"conversation_id", "title", "workspace_uris"} {
		if !slices.Contains(columns, column) {
			return map[string]NativeMetadata{}, nil
		}
	}
	parent := "NULL"
	if slices.Contains(columns, "parent_conversation_id") {
		parent = "parent_conversation_id"
	}
	rows, err := conn.Query(fmt.Sprintf(
		"SELECT conversation_id, title, workspace_uris, %s FROM conversation_summaries", parent))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	summaries := map[string]NativeMetadata{}
	for rows.Next() {
		var id, title, uris, parentID any
		if err := rows.Scan(&id, &title, &uris, &parentID); err != nil {
			return nil, err
		}
		conversation, err := codexColumnText(id, 0)
		if err != nil {
			return nil, err
		}
		metadata := NativeMetadata{}
		if metadata.Title, err = importColumnOptionalText(title, 1); err != nil {
			return nil, err
		}
		uriList, err := importColumnOptionalText(uris, 2)
		if err != nil {
			return nil, err
		}
		if uriList != nil {
			if list, ok := antigravityWorkspaceURIs(*uriList); ok {
				for _, uri := range list {
					if cwd, ok := antigravityRecordedPath(uri); ok {
						metadata.Cwd = &cwd
						break
					}
				}
			}
		}
		if metadata.ParentSessionID, err = importColumnOptionalText(parentID, 3); err != nil {
			return nil, err
		}
		summaries[conversation] = metadata
	}
	return summaries, rows.Err()
}

// antigravityWorkspaceURIs is the JSON list of strings a summary's
// workspace_uris holds; false when it holds anything else.
func antigravityWorkspaceURIs(text string) ([]string, bool) {
	value, err := jsonvalue.Parse([]byte(text))
	if err != nil {
		return nil, false
	}
	items, ok := value.([]any)
	if !ok {
		return nil, false
	}
	list := make([]string, 0, len(items))
	for _, item := range items {
		uri, ok := item.(string)
		if !ok {
			return nil, false
		}
		list = append(list, uri)
	}
	return list, true
}

// importColumnOptionalText is rusqlite's `row.get::<_, Option<String>>`:
// NULL is absent, and only a TEXT value converts otherwise.
func importColumnOptionalText(value any, index int) (*string, error) {
	if value == nil {
		return nil, nil
	}
	text, err := codexColumnText(value, index)
	if err != nil {
		return nil, err
	}
	return &text, nil
}
