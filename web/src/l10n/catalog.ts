// A catalog as it is stored and the lookups t, tc and tn make in it, shared
// by this directory's index.ts (the web viewer and the desktop window) and
// the desktop app's main process (desktop/electron/l10n.ts), which bundles
// the same catalog files without Vite and must answer as the window does.
//
// This file has no imports and only erasable type syntax: the main process's
// tests run it under plain Node.

/** Joins a context and a message into one catalog key, as gettext does. */
const CONTEXT_SEPARATOR = '\u0004';

export type PluralCategory = 'zero' | 'one' | 'two' | 'few' | 'many' | 'other';
type Forms = Partial<Record<PluralCategory, string>>;
type Entry = string | Forms;

/** A catalog as it is stored; see go/internal/l10n/catalog.go. */
export interface CatalogFile {
  language: string;
  name: string;
  messages?: Record<string, Entry>;
  contexts?: Record<string, Record<string, Entry>>;
}

export interface Catalog {
  language: string;
  messages: Map<string, string>;
  /** The plural forms of each counted message, by its singular. */
  forms: Map<string, Forms>;
  plural: Intl.PluralRules;
}

export function parseCatalog(file: CatalogFile): Catalog {
  const catalog: Catalog = {
    language: file.language,
    messages: new Map(),
    forms: new Map(),
    plural: new Intl.PluralRules(file.language),
  };
  const add = (key: string, entry: Entry) => {
    if (typeof entry === 'string') catalog.messages.set(key, entry);
    else catalog.forms.set(key, entry);
  };
  for (const [message, entry] of Object.entries(file.messages ?? {})) add(message, entry);
  for (const [context, messages] of Object.entries(file.contexts ?? {})) {
    for (const [message, entry] of Object.entries(messages)) add(contextKey(context, message), entry);
  }
  return catalog;
}

/** The key of a message used in a context. */
export function contextKey(context: string, message: string): string {
  return context + CONTEXT_SEPARATOR + message;
}

/** A message's translation, or the English when the catalog (or English, which has none) lacks it. */
export function translate(catalog: Catalog | null, key: string, english: string): string {
  return catalog?.messages.get(key) || english;
}

/**
 * The form of a counted message that agrees with n: `one` is English's
 * singular and `other` its plural, and another language uses whichever of
 * its plural categories n takes.
 */
export function countedForm(catalog: Catalog | null, n: number, one: string, other: string): string {
  const count = Math.abs(n);
  const english = count === 1 ? one : other;
  if (!catalog) return english;
  const forms = catalog.forms.get(one);
  return forms?.[catalog.plural.select(count) as PluralCategory] || forms?.other || english;
}
