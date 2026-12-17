// How Go values are sent where PostgreSQL is stricter than the store's
// callers.

package store

import (
	"strings"
	"unicode/utf8"

	"github.com/jackc/pgx/v5/pgtype"
)

// registerStoreTypes teaches one connection's type map the store's rules.
func registerStoreTypes(types *pgtype.Map) {
	types.RegisterType(&pgtype.Type{Name: "text", OID: pgtype.TextOID, Codec: storeTextCodec{}})
	types.RegisterType(&pgtype.Type{Name: "int8", OID: pgtype.Int8OID, Codec: storeInt8Codec{}})
	types.RegisterType(&pgtype.Type{Name: "_text", OID: pgtype.TextArrayOID, Codec: &pgtype.ArrayCodec{
		ElementType: &pgtype.Type{Name: "text", OID: pgtype.TextOID, Codec: storeTextCodec{}},
	}})
}

// storeTextCodec sends text PostgreSQL can hold. It refuses a NUL character
// and bytes that are not UTF-8; both come out of programs whose output the
// store records, and read as U+FFFD here. A JSON document holds neither, as
// it escapes the first and cannot hold the second.
type storeTextCodec struct{ pgtype.TextCodec }

func (c storeTextCodec) PlanEncode(types *pgtype.Map, oid uint32, format int16, value any) pgtype.EncodePlan {
	if _, ok := value.(string); ok {
		return encodeStoreText{}
	}
	return c.TextCodec.PlanEncode(types, oid, format, value)
}

type encodeStoreText struct{}

func (encodeStoreText) Encode(value any, buffer []byte) ([]byte, error) {
	return append(buffer, storableText(value.(string))...), nil
}

// storableText is text with what PostgreSQL cannot hold replaced.
func storableText(text string) string {
	if strings.IndexByte(text, 0) < 0 && utf8.ValidString(text) {
		return text
	}
	return strings.ReplaceAll(strings.ToValidUTF8(text, "�"), "\x00", "�")
}

// storeInt8Codec sends a bool as the 0 or 1 the store keeps flags as.
type storeInt8Codec struct{ pgtype.Int8Codec }

func (c storeInt8Codec) PlanEncode(types *pgtype.Map, oid uint32, format int16, value any) pgtype.EncodePlan {
	if _, ok := value.(bool); ok {
		return encodeStoreFlag{c.Int8Codec.PlanEncode(types, oid, format, int64(0))}
	}
	return c.Int8Codec.PlanEncode(types, oid, format, value)
}

type encodeStoreFlag struct{ number pgtype.EncodePlan }

func (p encodeStoreFlag) Encode(value any, buffer []byte) ([]byte, error) {
	number := int64(0)
	if value.(bool) {
		number = 1
	}
	return p.number.Encode(number, buffer)
}
