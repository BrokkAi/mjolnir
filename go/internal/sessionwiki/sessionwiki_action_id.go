package sessionwiki

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
)

// historyActionID is the stable, versioned identity shared by action summaries and details.
type historyActionID struct {
	Version int    `json:"v"`
	Kind    string `json:"k"`
	Session string `json:"s,omitempty"`
	Owner   string `json:"o,omitempty"`
	Child   string `json:"c,omitempty"`
	ID      string `json:"id,omitempty"`
	Index   *int   `json:"i,omitempty"`
	Hash    string `json:"h,omitempty"`
}

func encodeHistoryActionID(id historyActionID) (string, error) {
	id.Version = 1
	data, err := json.Marshal(id)
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(data), nil
}

func decodeHistoryActionID(raw string) (historyActionID, error) {
	var id historyActionID
	data, err := base64.RawURLEncoding.DecodeString(raw)
	if err != nil {
		return id, errors.New("invalid action_id")
	}
	if err = json.Unmarshal(data, &id); err != nil || id.Version != 1 {
		return historyActionID{}, errors.New("invalid action_id")
	}
	switch id.Kind {
	case "m":
		if id.Session == "" || id.ID == "" {
			return historyActionID{}, errors.New("invalid action_id")
		}
	case "n":
		if id.Owner == "" || id.Child == "" || id.ID == "" {
			return historyActionID{}, errors.New("invalid action_id")
		}
	case "w":
		if id.Session == "" || id.Index == nil || *id.Index < 0 || len(id.Hash) != 12 {
			return historyActionID{}, errors.New("invalid action_id")
		}
		if _, err := hex.DecodeString(id.Hash); err != nil {
			return historyActionID{}, errors.New("invalid action_id")
		}
	default:
		return historyActionID{}, errors.New("invalid action_id")
	}
	return id, nil
}

func historyActionHash(tool, preview string) string {
	digest := sha256.Sum256([]byte(tool + "\x00" + preview))
	return hex.EncodeToString(digest[:6])
}
