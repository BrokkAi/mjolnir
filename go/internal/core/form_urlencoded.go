// Go-only: the url crate's application/x-www-form-urlencoded serializer
// (url::form_urlencoded), which reqwest's `query` uses to write each name
// and value. Shared by the daemon client (mj-client/src/http.rs), `mj api`
// (mj-cli/src/api_commands.rs) and the GitHub watcher's REST client
// (mj-github-watch/src/service.rs).

package core

import (
	"fmt"
	"strings"
)

// FormURLEncode is url::form_urlencoded::byte_serialize: ASCII letters,
// digits and `*-._` as they are, a space as `+`, and every other byte as
// `%XX` in uppercase hex.
func FormURLEncode(text string) string {
	var encoded strings.Builder
	for index := 0; index < len(text); index++ {
		switch b := text[index]; {
		case 'a' <= b && b <= 'z', 'A' <= b && b <= 'Z', '0' <= b && b <= '9', b == '*', b == '-', b == '.', b == '_':
			encoded.WriteByte(b)
		case b == ' ':
			encoded.WriteByte('+')
		default:
			fmt.Fprintf(&encoded, "%%%02X", b)
		}
	}
	return encoded.String()
}

// FormURLEncodePairs is the query url::form_urlencoded::Serializer writes
// for these name and value pairs, in order: each side through
// FormURLEncode, `=` between them, `&` between pairs.
func FormURLEncodePairs(pairs [][2]string) string {
	encoded := make([]string, len(pairs))
	for index, pair := range pairs {
		encoded[index] = FormURLEncode(pair[0]) + "=" + FormURLEncode(pair[1])
	}
	return strings.Join(encoded, "&")
}
