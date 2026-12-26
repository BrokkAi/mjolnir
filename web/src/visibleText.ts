// Drawing names and free text so that every character is visible and none
// reorders the text around it. The rule is `go/internal/core/visible_text.go`'s:
// a printable rune is a letter, mark, number, punctuation, symbol or the ASCII
// space (Go's `strconv.IsPrint`). Draw the result in an element that keeps
// spaces (`whitespace-pre-wrap`), because HTML joins repeated spaces.

const NOT_PRINTABLE = /[^\p{L}\p{M}\p{N}\p{P}\p{S} ]/u;

/** Go's `strconv.Quote` escape for one rune that is not printable. */
function escapeRune(char: string): string {
  switch (char) {
    case '\x07': return '\\a';
    case '\b': return '\\b';
    case '\f': return '\\f';
    case '\n': return '\\n';
    case '\r': return '\\r';
    case '\t': return '\\t';
    case '\v': return '\\v';
  }
  const code = char.codePointAt(0)!;
  if (code < 0x20 || code === 0x7f) return `\\x${code.toString(16).padStart(2, '0')}`;
  if (code < 0x10000) return `\\u${code.toString(16).padStart(4, '0')}`;
  return `\\U${code.toString(16).padStart(8, '0')}`;
}

/** Escapes each rune that is not printable; `for…of` walks code points, as Go walks runes. */
function escapeNonPrintable(text: string): string {
  let out = '';
  for (const char of text) out += NOT_PRINTABLE.test(char) ? escapeRune(char) : char;
  return out;
}

/**
 * A name unchanged unless it holds a rune that is not printable, has a space
 * at either edge, or starts with a double quote; then Go's `strconv.Quote` of
 * it. An unquoted name never starts with a double quote, so each name shown
 * reads back as exactly one name.
 */
export function visiblePath(name: string): string {
  if (!name.startsWith('"') && !name.startsWith(' ') && !name.endsWith(' ') && !NOT_PRINTABLE.test(name)) return name;
  return `"${escapeNonPrintable(name.replace(/[\\"]/g, '\\$&'))}"`;
}

/** Prose unchanged, except that each rune that is not printable is escaped in place. */
export function visibleText(text: string): string {
  return NOT_PRINTABLE.test(text) ? escapeNonPrintable(text) : text;
}

// Go's `drawControl`: a Unicode control (Cc) or a bidirectional control acts on
// the text around it when drawn raw. Line feed and tab are left to the caller.
const DRAW_CONTROL = /[^\P{Cc}\n\t]|\p{Bidi_Control}/gu;

/**
 * Prose with every draw control except line feed and tab removed, as Go's
 * `SanitizeTerminalText` drops them (it also removes whole escape sequences,
 * which the daemon has done before text reaches the viewer).
 */
export function withoutDrawControls(text: string): string {
  return text.replace(DRAW_CONTROL, '');
}
