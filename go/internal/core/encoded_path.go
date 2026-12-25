package core

import (
	"errors"
	"net/url"
	"strings"
	"unicode/utf8"
)

// A path is bytes, and on Linux they need not be UTF-8. JSON text, a
// container engine's exec request and a terminal can carry only text, so a
// path that crosses one of them travels percent-encoded beside the lossy
// text a person reads.

var encodedPathText = strings.NewReplacer("+", "%20", "%2F", "/")

// EncodePath is path with every byte but unreserved ASCII and `/` as `%XX`.
// The result can stand as it is in a URL query, a JSON string or a shell word.
func EncodePath(path string) string { return encodedPathText.Replace(url.QueryEscape(path)) }

// EncodedPathOf is EncodePath for a path that text would change, or empty.
func EncodedPathOf(path string) string {
	if utf8.ValidString(path) {
		return ""
	}
	return EncodePath(path)
}

// DecodePath is the path EncodePath encoded.
func DecodePath(encoded string) (string, error) {
	path, err := url.PathUnescape(encoded)
	if err != nil {
		return "", err
	}
	if strings.ContainsRune(path, 0) {
		return "", errors.New("a path cannot contain a NUL byte")
	}
	return path, nil
}
