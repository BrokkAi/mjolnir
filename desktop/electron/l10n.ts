// The main process's interface text: menus, dialogs, notifications and the
// messages it hands the window, in the language the window shows.
//
// The window translates with web/src/l10n, which loads its catalogs through
// Vite. This process is bundled by esbuild, so it imports the same catalog
// files directly and looks messages up with the same code
// (web/src/l10n/catalog.ts): t, tc, tf and tn answer here as they do there. A
// call of them in desktop/electron is collected by web/scripts/l10ncheck.mjs
// into the same catalogs, and that check fails when a catalog is missing
// from CATALOGS below.

import { contextKey, countedForm, parseCatalog, translate, type Catalog, type CatalogFile } from '../../web/src/l10n/catalog.ts';
import { formatGo, type FormatArgument } from '../../web/src/l10n/format.ts';
import es from '../../web/src/l10n/catalogs/es.json' with { type: 'json' };
import fr from '../../web/src/l10n/catalogs/fr.json' with { type: 'json' };
import ptBR from '../../web/src/l10n/catalogs/pt-BR.json' with { type: 'json' };

const ENGLISH = 'en';

/** Every catalog of web/src/l10n/catalogs but source.json, which is the checker's. */
const CATALOGS: readonly CatalogFile[] = [es, fr, ptBR];

/** English, then every language with a catalog, in tag order. */
export function languages(): string[] {
  return [ENGLISH, ...CATALOGS.map(candidate => candidate.language).sort()];
}

const parsed = new Map<string, Catalog>();

function catalogFor(language: string): Catalog | null {
  let catalog = parsed.get(language) ?? null;
  if (!catalog) {
    const file = CATALOGS.find(candidate => candidate.language === language);
    if (!file) return null;
    catalog = parseCatalog(file);
    parsed.set(language, catalog);
  }
  return catalog;
}

let shown: { language: string; catalog: Catalog | null } = { language: ENGLISH, catalog: null };

/**
 * Answer in a language from now on: the window's, or the one it showed last.
 * A language this build has no catalog for is English. Returns whether the
 * language changed, so what was drawn in the old one can be drawn again.
 */
export function setLanguage(language: string): boolean {
  const catalog = language === ENGLISH ? null : catalogFor(language);
  const next = catalog ? language : ENGLISH;
  if (next === shown.language) return false;
  shown = { language: next, catalog };
  return true;
}

/** The language t answers in. */
export function activeLanguage(): string {
  return shown.language;
}

/** The message in the active language. */
export function t(message: string): string {
  return translate(shown.catalog, message, message);
}

/** The message as it reads in context: one English word that needs two translations (`tc('menu', 'Edit')`). */
export function tc(context: string, message: string): string {
  return translate(shown.catalog, contextKey(context, message), message);
}

/** `fmt.Sprintf` with the translated format: `%s`, `%d`, `%%`, and `%[2]s` to reorder. */
export function tf(format: string, ...args: FormatArgument[]): string {
  return formatGo(t(format), args);
}

/** The form of a counted message that agrees with n, formatted with args (`tn(count, '%d file', '%d files', count)`). */
export function tn(n: number, one: string, other: string, ...args: FormatArgument[]): string {
  return formatGo(countedForm(shown.catalog, n, one, other), args);
}
