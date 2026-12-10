// A language for tests that is not a language: every message of the source,
// marked so none can be mistaken for English, accented, and about 30% longer.
// It is go/internal/l10n's `Pseudo` (pseudo.go) for the web viewer: a screen
// drawn in it shows text that bypassed the catalogs as plain English among
// marked words.

import source from '../catalogs/source.json';
import type { CatalogFile } from '../catalog';

export const PSEUDO_LANGUAGE = 'en-XA';

const DIRECTIVE = /%(\[\d+\])?[-+# 0]*(\*|\d+)?(\.(\*|\d+))?(\[\d+\])?[a-zA-Z%]/g;

// Each letter and its look-alike with a mark (letters without one stay).
const PAIRS =
  'aá bƀ cç dð eé fƒ gĝ hĥ ií jĵ kķ lĺ nñ oó pþ rŕ sš tţ uú wŵ yý zž AÁ BƁ CÇ DÐ EÉ GĜ HĤ IÍ JĴ KĶ LĹ NÑ OÓ PÞ RŔ SŠ TŢ UÚ WŴ YÝ ZŽ';
const ACCENTS = new Map(PAIRS.split(' ').map(pair => [pair[0], pair[1]] as const));

/** A message marked: accented words, a tail of tildes, brackets, and the edge spaces and format directives as they were. */
export function pseudoText(message: string): string {
  const body = message.trim();
  if (body === '') return message;
  const lead = message.slice(0, message.indexOf(body));
  const trail = message.slice(message.indexOf(body) + body.length);
  const accent = (text: string) => text.replace(/[a-zA-Z]/g, letter => ACCENTS.get(letter) ?? letter);
  let marked = '';
  let last = 0;
  for (const match of body.matchAll(DIRECTIVE)) {
    marked += accent(body.slice(last, match.index)) + match[0];
    last = match.index + match[0].length;
  }
  marked += accent(body.slice(last));
  const letters = (body.match(/[a-zA-Z]/g) ?? []).length;
  const padding = Math.floor((letters * 3 + 9) / 10);
  return `${lead}[${marked}${padding > 0 ? ` ${'~'.repeat(padding)}` : ''}]${trail}`;
}

interface SourceEntry {
  other?: string;
}

/** The pseudo-language's catalog, built from the web viewer's source.json. */
export function pseudoCatalog(): CatalogFile {
  const messages: NonNullable<CatalogFile['messages']> = {};
  const contexts: NonNullable<CatalogFile['contexts']> = {};
  const entry = (message: string, counted: SourceEntry) =>
    counted.other === undefined ? pseudoText(message) : { one: pseudoText(message), other: pseudoText(counted.other) };
  for (const [message, counted] of Object.entries(source.messages as Record<string, SourceEntry>)) {
    messages[message] = entry(message, counted);
  }
  for (const [context, group] of Object.entries((source.contexts ?? {}) as Record<string, Record<string, SourceEntry>>)) {
    contexts[context] = Object.fromEntries(Object.entries(group).map(([message, counted]) => [message, entry(message, counted)]));
  }
  return { language: PSEUDO_LANGUAGE, name: 'Pseudo', messages, contexts };
}
