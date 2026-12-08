Fixtures for TestRustTOMLParseMatchesTomlEditInvalidFixtures.

invalid/**/*.toml: the invalid documents of toml-test-data 1.3.1
(assets/toml-test/tests/invalid), the version toml_edit 0.20.2 lists as its
dev-dependency. toml-test is MIT licensed, Copyright (c) 2018 TOML authors.

invalid/**/*.stderr: the expected error text for each document, copied byte for
byte from toml_edit 0.20.2 (tests/fixtures/invalid), MIT or Apache-2.0
licensed. The crate carries four .stderr files that no document of 1.3.1
matches (string/bad-hex-esc, control/control, float/float, integer/integer);
they are left out.
