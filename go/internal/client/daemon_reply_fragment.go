// Port of mj-client/src/daemon/reply_fragment.rs.

// Binary reply fragments use one base64 string instead of JSON integers.

package client

import (
	"encoding/base64"
	"encoding/json"
)

// replyFragmentSerialize writes bytes as one standard, padded base64 JSON
// string. An empty or nil slice is "".
func replyFragmentSerialize(bytes []byte) ([]byte, error) {
	return daemonMarshalJSON(base64.StdEncoding.EncodeToString(bytes))
}

// replyFragmentDeserialize reads the base64 JSON string replyFragmentSerialize
// writes.
func replyFragmentDeserialize(data []byte) ([]byte, error) {
	var encoded string
	if err := json.Unmarshal(data, &encoded); err != nil {
		return nil, err
	}
	return base64.StdEncoding.DecodeString(encoded)
}
