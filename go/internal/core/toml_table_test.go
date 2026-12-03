package core

import "testing"

// No Rust counterpart: TOMLTableFromStr and TOMLTableToString stand in for
// toml 0.8.2's from_str::<Table> and to_string, whose tests live in the toml
// crate. The expected bytes are what toml 0.8.2 writes for this document
// after the same edit (a probe built against the crate, 2026-12-03): typed
// datetimes of every kind written unquoted, and inf, -inf, nan and -nan.
func TestTOMLTableRoundTripWritesDatetimesAndFloatSpecialsAsToml(t *testing.T) {
	input := "cache_dir = \"/elsewhere\"\n" +
		"when = 1979-05-27T07:32:00Z\n" +
		"offset = 1979-05-27T00:32:00.999999-07:00\n" +
		"zero = 1979-05-27T07:32:00+00:00\n" +
		"lower = 1979-05-27t07:32:00z\n" +
		"local = 1979-05-27T07:32:00\n" +
		"day = 1979-05-27\n" +
		"clock = 07:32:00.5\n" +
		"big = inf\n" +
		"small = -inf\n" +
		"missing = nan\n" +
		"negative-missing = -nan\n" +
		"[target]\n" +
		"dates = [1979-05-27, 2000-01-01T00:00:00]\n" +
		"mixed = { at = 1979-05-27, n = inf }\n" +
		"[[builds]]\n" +
		"at = 07:32:00\n"
	want := "big = inf\n" +
		"cache_dir = \"/cache\"\n" +
		"clock = 07:32:00.5\n" +
		"day = 1979-05-27\n" +
		"local = 1979-05-27T07:32:00\n" +
		"lower = 1979-05-27T07:32:00Z\n" +
		"missing = nan\n" +
		"negative-missing = -nan\n" +
		"offset = 1979-05-27T00:32:00.999999-07:00\n" +
		"small = -inf\n" +
		"when = 1979-05-27T07:32:00Z\n" +
		"zero = 1979-05-27T07:32:00+00:00\n" +
		"\n" +
		"[[builds]]\n" +
		"at = 07:32:00\n" +
		"\n" +
		"[target]\n" +
		"dates = [1979-05-27, 2000-01-01T00:00:00]\n" +
		"\n" +
		"[target.mixed]\n" +
		"at = 1979-05-27\n" +
		"n = inf\n"
	table, err := TOMLTableFromStr(input)
	if err != nil {
		t.Fatal(err)
	}
	if _, isString := table["day"].(string); isString {
		t.Fatal("a TOML date was read as a string")
	}
	table["cache_dir"] = "/cache"
	got, err := TOMLTableToString(table)
	if err != nil {
		t.Fatal(err)
	}
	if got != want {
		t.Fatalf("got\n%s\nwant\n%s", got, want)
	}
}
