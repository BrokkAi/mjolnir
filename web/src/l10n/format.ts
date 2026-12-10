// Go's fmt directives, as the catalogs' format strings write them. The web
// viewer and the terminal share the format and the translators, so a message
// reads `%s`, `%d` and `%[2]s` here as it does in go/internal/l10n.
//
// This file has no imports and only erasable type syntax: the checker
// (web/scripts/l10ncheck.mjs) runs it under plain Node.

/**
 * One directive: an optional explicit argument index, flags, width and
 * precision, then the verb (go/scripts/l10ncheck's pattern).
 */
const DIRECTIVE = /%(\[(\d+)\])?[-+# 0]*(\*|\d+)?(\.(\*|\d+))?(\[(\d+)\])?([a-zA-Z%])/g;

/** The verbs `tf` formats; anything else is reported by the checker. */
const SUPPORTED = /^%(\[\d+\])?[sdv%]$/;

export type FormatArgument = string | number;

/** `fmt.Sprintf` for the directives the catalogs use: `%s`, `%d`, `%v`, `%%` and `%[n]s`. */
export function formatGo(format: string, args: readonly FormatArgument[]): string {
  let next = 0;
  return format.replace(DIRECTIVE, (directive: string, _index: string, explicit: string | undefined, ...rest: unknown[]) => {
    const verb = rest[5] as string;
    if (verb === '%') return '%';
    const position = explicit ? Number(explicit) : next + 1;
    next = position;
    if (position < 1 || position > args.length) return `%!${verb}(MISSING)`;
    const value = args[position - 1];
    if (verb === 'd' && typeof value === 'number') return String(Math.trunc(value));
    if (verb === 's' || verb === 'd' || verb === 'v') return String(value);
    return directive;
  });
}

/** How many arguments a format consumes (go/scripts/l10ncheck's `argumentCount`). */
export function argumentCount(format: string): number {
  let next = 0;
  let highest = 0;
  for (const match of format.matchAll(DIRECTIVE)) {
    if (match[8] === '%') continue;
    let index = next + 1;
    for (const explicit of [match[2], match[7]]) {
      if (explicit) index = Number(explicit);
    }
    if (match[3] === '*' || match[5] === '*') index++;
    next = index;
    highest = Math.max(highest, index);
  }
  return highest;
}

/** The directives of a format that `formatGo` does not handle. */
export function unsupportedDirectives(format: string): string[] {
  return [...format.matchAll(DIRECTIVE)].map(match => match[0]).filter(directive => !SUPPORTED.test(directive));
}

/**
 * The arguments a message formats, as "<position><verb>" sorted, so a
 * translation may reorder them with explicit indexes but may not drop, add or
 * retype one (go/internal/l10n's test `directives`).
 */
export function directives(message: string): string[] {
  const found: string[] = [];
  let next = 1;
  for (const match of message.matchAll(DIRECTIVE)) {
    const verb = match[8];
    if (verb === '%') continue;
    const position = match[2] ? Number(match[2]) : next;
    next = position + 1;
    found.push(`${position}${verb}`);
  }
  return found.sort();
}
