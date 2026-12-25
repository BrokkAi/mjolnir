import { describe, expect, it } from 'vitest';
import { visiblePath, visibleText } from '../visibleText';

// [input, core.VisiblePath(input), core.VisibleText(input)], printed by
// `go/internal/core/visible_text.go`: the viewer must draw a name exactly as
// the terminal does.
const GO_CASES: [string, string, string][] = [
  ["src/main.go", "src/main.go", "src/main.go"],
  ["notes  draft.txt", "notes  draft.txt", "notes  draft.txt"],
  [" lead", "\" lead\"", " lead"],
  ["trail ", "\"trail \"", "trail "],
  ["\"quoted", "\"\\\"quoted\"", "\"quoted"],
  ["mid\"dle", "mid\"dle", "mid\"dle"],
  ["tab\there", "\"tab\\there\"", "tab\\there"],
  ["line\nbreak", "\"line\\nbreak\"", "line\\nbreak"],
  ["cr\rhere", "\"cr\\rhere\"", "cr\\rhere"],
  ["esc\u001b[31mred", "\"esc\\x1b[31mred\"", "esc\\x1b[31mred"],
  ["abc‮fdp.exe", "\"abc\\u202efdp.exe\"", "abc\\u202efdp.exe"],
  ["nb sp", "\"nb\\u00a0sp\"", "nb\\u00a0sp"],
  ["bell\u0007", "\"bell\\a\"", "bell\\a"],
  ["del", "\"del\\x7f\"", "del\\x7f"],
  ["c1", "\"c1\\u0085\"", "c1\\u0085"],
  ["zw​sp", "\"zw\\u200bsp\"", "zw\\u200bsp"],
  ["emoji😀", "emoji😀", "emoji😀"],
  ["é", "é", "é"],
  ["back\\slash", "back\\slash", "back\\slash"],
  ["󠀁tag", "\"\\U000e0001tag\"", "\\U000e0001tag"],
  ["日本語 ファイル", "日本語 ファイル", "日本語 ファイル"],
  ["", "", ""],
  ["back\\slash\n", "\"back\\\\slash\\n\"", "back\\slash\\n"],
  ["\"q\u0000", "\"\\\"q\\x00\"", "\"q\\x00"],
];

describe('visiblePath and visibleText', () => {
  it.each(GO_CASES)('draw %j as Go does', (input, path, text) => {
    expect(visiblePath(input)).toBe(path);
    expect(visibleText(input)).toBe(text);
  });
});
