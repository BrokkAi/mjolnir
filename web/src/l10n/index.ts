// Interface text in the person's language: the web viewer's and the desktop
// app's side of go/internal/l10n, reading catalogs of the same format.
//
// The English text in the source is the lookup key, and English needs no
// catalog. web/scripts/l10ncheck.mjs collects every call of t, tf, tn, tc and
// tfc, which must name their messages as string literals, into
// catalogs/source.json and keeps each language's catalog in step with it. A
// table that outlives a change of language holds a function that calls t
// (`label: () => t('Settings')`), never the translated string.

import { useSyncExternalStore } from 'react';
import { formatGo, type FormatArgument } from './format';

export type { FormatArgument };

/** A BCP 47 tag: `en`, or the name of a catalog (`fr`, `pt-BR`). */
export type Language = string;

/** The language of the source, and of every message a catalog lacks. */
export const ENGLISH: Language = 'en';

/** The configuration value that follows the browser's languages. */
export const AUTO = 'auto';

/**
 * The languages `auto` may choose. A language joins when its translation
 * covers the interface, as go/internal/l10n's `detected` decides for the
 * terminal; until then only naming it in the configuration selects it, so
 * nobody is handed a partly translated page for having a matching browser.
 */
export const DETECTED: readonly Language[] = [];

/** The last resolved language, so the first frame is drawn in it. */
export const LANGUAGE_STORAGE_KEY = 'mj-language';

/** Joins a context and a message into one catalog key, as gettext does. */
const CONTEXT_SEPARATOR = '\u0004';

type PluralCategory = 'zero' | 'one' | 'two' | 'few' | 'many' | 'other';
type Forms = Partial<Record<PluralCategory, string>>;
type Entry = string | Forms;

/** A catalog as it is stored; see go/internal/l10n/catalog.go. */
interface CatalogFile {
  language: string;
  name: string;
  messages?: Record<string, Entry>;
  contexts?: Record<string, Record<string, Entry>>;
}

interface Catalog {
  language: Language;
  messages: Map<string, string>;
  /** The plural forms of each counted message, by its singular. */
  forms: Map<string, Forms>;
  plural: Intl.PluralRules;
}

// One lazily loaded chunk per language; source.json is the checker's.
const catalogFiles = import.meta.glob<CatalogFile>(['./catalogs/*.json', '!./catalogs/source.json'], {
  import: 'default',
});
const loaders = new Map<Language, () => Promise<CatalogFile>>(
  Object.entries(catalogFiles).map(([path, load]) => [path.slice('./catalogs/'.length, -'.json'.length), load]),
);

/** English, then every language with a catalog, in tag order. */
export function languages(): Language[] {
  return [ENGLISH, ...[...loaders.keys()].sort()];
}

function parseCatalog(file: CatalogFile): Catalog {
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
    for (const [message, entry] of Object.entries(messages)) add(context + CONTEXT_SEPARATOR + message, entry);
  }
  return catalog;
}

/* -------------------------------------------------------------------------- */
/* Translation                                                                */
/* -------------------------------------------------------------------------- */

/** What is shown now. Only `apply` changes it. */
let shown: { language: Language; catalog: Catalog | null; locale: string } = {
  language: ENGLISH,
  catalog: null,
  locale: ENGLISH,
};

function lookup(key: string, english: string): string {
  return shown.catalog?.messages.get(key) || english;
}

/** The message in the active language. */
export function t(message: string): string {
  return lookup(message, message);
}

/** The message in the active language, as it reads in context: one English word that needs two translations. The context is never shown. */
export function tc(context: string, message: string): string {
  return lookup(context + CONTEXT_SEPARATOR + message, message);
}

/** `fmt.Sprintf` with the translated format: `%s`, `%d`, `%%`, and `%[2]s` to reorder. */
export function tf(format: string, ...args: FormatArgument[]): string {
  return formatGo(t(format), args);
}

/** `tf` as the format reads in context. */
export function tfc(context: string, format: string, ...args: FormatArgument[]): string {
  return formatGo(tc(context, format), args);
}

/**
 * The form of a message that agrees with n, formatted with args: `one` is
 * English's singular and `other` its plural, and another language uses
 * whichever of its plural categories n takes. n is not formatted unless it
 * is also in args: `tn(count, '%d file', '%d files', count)`.
 */
export function tn(n: number, one: string, other: string, ...args: FormatArgument[]): string {
  const count = Math.abs(n);
  let form = count === 1 ? one : other;
  const catalog = shown.catalog;
  if (catalog) {
    const forms = catalog.forms.get(one);
    const translated = forms?.[catalog.plural.select(count) as PluralCategory] || forms?.other;
    if (translated) form = translated;
  }
  return formatGo(form, args);
}

/** The language t answers in. */
export function activeLanguage(): Language {
  return shown.language;
}

/**
 * The locale to format dates and numbers with (`toLocaleString(activeLocale())`,
 * `Intl.*`): the browser's own tag for the active language when it prefers
 * one (`en-GB`, `fr-CA`), so regional conventions survive, else the language.
 */
export function activeLocale(): string {
  return shown.locale;
}

/* -------------------------------------------------------------------------- */
/* Choosing the language                                                      */
/* -------------------------------------------------------------------------- */

function locale(tag: string): Intl.Locale | null {
  try {
    return new Intl.Locale(tag).maximize();
  } catch {
    return null;
  }
}

/** Whether two tags name the same language in the same script (`pt-PT` and `pt-BR`, not `zh-TW` and `zh-CN`). */
function sameLanguage(a: Intl.Locale, b: Intl.Locale): boolean {
  return a.language === b.language && a.script === b.script;
}

/**
 * The language to show for a configured choice. A language's tag selects it,
 * and a tag this build has no catalog for shows English. `auto`, or no choice
 * at all (a daemon older than the setting), is the first of the browser's
 * preferred languages that English or a detected language serves: another
 * region of the same language counts, and a language Mjolnir does not offer
 * is passed over. That is go/internal/l10n's `fromEnvironment`.
 */
export function resolveLanguage(
  choice: string | undefined,
  preferred: readonly string[],
  detected: readonly Language[] = DETECTED,
): Language {
  if (choice && choice !== AUTO) return languages().includes(choice) ? choice : ENGLISH;
  const offered = [ENGLISH, ...detected];
  for (const tag of preferred) {
    const wanted = locale(tag);
    if (!wanted) continue;
    const exact = offered.find(language => language.toLowerCase() === tag.toLowerCase());
    if (exact) return exact;
    const near = offered.find(language => {
      const candidate = locale(language);
      return candidate !== null && sameLanguage(candidate, wanted);
    });
    if (near) return near;
  }
  return ENGLISH;
}

function preferredLanguages(): readonly string[] {
  if (typeof navigator === 'undefined') return [];
  return navigator.languages?.length ? navigator.languages : navigator.language ? [navigator.language] : [];
}

function localeFor(language: Language): string {
  const target = locale(language);
  if (!target) return language;
  for (const tag of preferredLanguages()) {
    const candidate = locale(tag);
    if (candidate && sameLanguage(candidate, target)) return tag;
  }
  return language;
}

function readCache(): string | null {
  try {
    return localStorage.getItem(LANGUAGE_STORAGE_KEY);
  } catch {
    return null;
  }
}

function writeCache(language: Language): void {
  try {
    localStorage.setItem(LANGUAGE_STORAGE_KEY, language);
  } catch {
    // Without storage the next visit draws its first frame from the browser's languages.
  }
}

const listeners = new Set<() => void>();

/** The language most recently asked for. A catalog that arrives after another request is not applied. */
let wanted: Language = ENGLISH;

const loading = new Map<Language, Promise<Catalog>>();

function load(language: Language): Promise<Catalog> {
  let pending = loading.get(language);
  if (!pending) {
    const loader = loaders.get(language);
    if (!loader) return Promise.reject(new Error(`no catalog for ${language}`));
    pending = loader().then(parseCatalog);
    // A failed load is retried by the next request instead of failing forever.
    pending.catch(() => loading.delete(language));
    loading.set(language, pending);
  }
  return pending;
}

function apply(language: Language, catalog: Catalog | null): void {
  if (shown.language === language && shown.catalog === catalog) return;
  shown = { language, catalog, locale: localeFor(language) };
  if (typeof document !== 'undefined') document.documentElement.lang = language;
  for (const listener of listeners) listener();
}

/**
 * Show a language once its catalog has loaded. The request made last wins
 * whatever order the catalogs arrive in. A catalog that cannot load leaves
 * the current language and rejects.
 */
async function show(language: Language): Promise<void> {
  wanted = language;
  if (language === ENGLISH || !loaders.has(language)) {
    apply(ENGLISH, null);
    return;
  }
  const catalog = await load(language);
  if (wanted === language) apply(language, catalog);
}

/**
 * Show the language this browser showed last, or the one its preferences
 * choose, before anything is drawn: the snapshot that says which language is
 * configured arrives after the first frame.
 */
export function startLanguage(): Promise<void> {
  const cached = readCache();
  const language = cached !== null && languages().includes(cached) ? cached : resolveLanguage(AUTO, preferredLanguages());
  return show(language);
}

/** Show the configured language: the snapshot's `language`, absent from older daemons. */
export function configureLanguage(choice: string | undefined): Promise<void> {
  const language = resolveLanguage(choice, preferredLanguages());
  writeCache(language);
  return show(language);
}

function subscribe(listener: () => void): () => void {
  listeners.add(listener);
  return () => listeners.delete(listener);
}

/**
 * The active language, for a component that must draw again when it changes.
 * The app keys its tree on it, so every component draws again and no
 * translated string from the previous language survives.
 */
export function useLanguage(): Language {
  return useSyncExternalStore(subscribe, activeLanguage);
}
