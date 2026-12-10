// Translation status of the docs site, and the hash that ties a translated page to the English
// page it was translated from. See .agents/docs/docs-translation.md.
//
//   node scripts/translations.mjs                  list missing and stale pages per language
//   node scripts/translations.mjs hash <page>      print the current hash of an English page
//   node scripts/translations.mjs stamp <page>...  write that hash into translated pages
//
// A page is named by its path under src/content/docs without the extension (`overview`,
// `index`, `fr/overview`) or by its file path. This module also gives astro.config.mjs the
// languages and the hashes, and scripts/check-links.mjs the translated pages.
import { createHash } from 'node:crypto';
import { existsSync, readFileSync, readdirSync, statSync, writeFileSync } from 'node:fs';
import { extname, join, relative, sep } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';
import { generatedPages } from './sync-podman.mjs';

const docsRoot = fileURLToPath(new URL('..', import.meta.url));
const contentRoot = join(docsRoot, 'src', 'content', 'docs');
const pageExtensions = new Set(['.md', '.mdx']);

/**
 * The languages the site is translated into. English is the root locale and is not listed.
 * `locale` is the URL and directory segment, `lang` the BCP 47 tag that keys sidebar label
 * translations and src/content/i18n/<lang>.json, `label` the language's own name.
 */
export const translationLocales = [
  { locale: 'fr', lang: 'fr', label: 'Français' },
  { locale: 'es', lang: 'es', label: 'Español' },
  { locale: 'pt-br', lang: 'pt-BR', label: 'Português (Brasil)' },
];

/** The hash recorded as `sourceHash` in a translated page: SHA-256 of the English page, 12 hex digits. */
export function pageHash(text) {
  return createHash('sha256').update(text.replaceAll('\r\n', '\n')).digest('hex').slice(0, 12);
}

/** Pages under `directory`, keyed by their path relative to it without the extension. */
function pagesUnder(directory, skip = new Set()) {
  const pages = new Map();
  if (!existsSync(directory)) return pages;
  const pending = [directory];
  while (pending.length > 0) {
    const current = pending.pop();
    for (const entry of readdirSync(current)) {
      const path = join(current, entry);
      if (current === directory && skip.has(entry)) continue;
      if (statSync(path).isDirectory()) {
        pending.push(path);
      } else if (pageExtensions.has(extname(entry)) && !entry.startsWith('_')) {
        const key = relative(directory, path).split(sep).join('/').slice(0, -extname(entry).length);
        pages.set(key, path);
      }
    }
  }
  return pages;
}

/**
 * The text of every English page, keyed by page name. A generated page is rendered from its
 * source here, so its hash does not depend on whether sync-podman.mjs has run.
 */
function englishPageTexts() {
  const texts = new Map();
  const localeDirectories = new Set(translationLocales.map(({ locale }) => locale));
  for (const [key, path] of pagesUnder(contentRoot, localeDirectories)) {
    texts.set(key, readFileSync(path, 'utf8'));
  }
  for (const page of generatedPages()) {
    texts.set(page.target.slice(0, -extname(page.target).length), page.text);
  }
  return texts;
}

/** The current hash of every English page, keyed by page name. */
export function englishPageHashes() {
  return Object.fromEntries([...englishPageTexts()].map(([key, text]) => [key, pageHash(text)]));
}

/** The translated pages of one locale, keyed by page name without the locale: key → file path. */
export function translatedPages(locale) {
  return pagesUnder(join(contentRoot, locale));
}

/** The `sourceHash` frontmatter value of a page's text, or undefined. */
function recordedSourceHash(text) {
  const frontmatter = /^---\r?\n([\s\S]*?)\r?\n---\r?\n/.exec(text)?.[1] ?? '';
  return /^sourceHash:\s*["']?([^"'\s]*)["']?\s*$/m.exec(frontmatter)?.[1];
}

/** Write `sourceHash: "<hash>"` into a page's frontmatter, replacing any earlier value. */
function withSourceHash(text, hash) {
  const match = /^---(\r?\n)([\s\S]*?)\r?\n---\r?\n/.exec(text);
  if (!match) throw new Error('the page has no frontmatter');
  const [block, newline, frontmatter] = match;
  const line = `sourceHash: "${hash}"`;
  const lines = frontmatter.split(/\r?\n/).filter((entry) => !/^sourceHash:/.test(entry));
  lines.push(line);
  return `---${newline}${lines.join(newline)}${newline}---${newline}${text.slice(block.length)}`;
}

/** Turn a page argument (`overview`, `fr/overview`, `docs/src/content/docs/fr/overview.md`) into a page name. */
function pageName(argument) {
  const normalized = argument.replaceAll('\\', '/');
  const marker = 'content/docs/';
  const start = normalized.lastIndexOf(marker);
  const name = start === -1 ? normalized : normalized.slice(start + marker.length);
  return name.replace(/^\/+/, '').replace(/\.mdx?$/, '');
}

/** Split a page name into its locale (undefined for English) and the name of the English page. */
function splitLocale(name) {
  for (const { locale } of translationLocales) {
    if (name.startsWith(`${locale}/`)) return { locale, key: name.slice(locale.length + 1) };
  }
  return { locale: undefined, key: name };
}

function status() {
  const hashes = englishPageHashes();
  const englishKeys = Object.keys(hashes).sort();
  for (const { locale, label } of translationLocales) {
    const translated = translatedPages(locale);
    const missing = englishKeys.filter((key) => !translated.has(key));
    const stale = [];
    const orphaned = [];
    for (const [key, path] of [...translated].sort(([a], [b]) => a.localeCompare(b))) {
      const recorded = recordedSourceHash(readFileSync(path, 'utf8'));
      if (!(key in hashes)) orphaned.push(key);
      else if (recorded === undefined) stale.push(`${key} (no sourceHash)`);
      else if (recorded !== hashes[key]) stale.push(`${key} (English changed since ${recorded})`);
    }
    const current = translated.size - stale.length - orphaned.length;
    console.log(
      `${locale} (${label}): ${current} of ${englishKeys.length} pages current, ` +
        `${stale.length} stale, ${missing.length} missing` +
        (orphaned.length > 0 ? `, ${orphaned.length} without an English page` : ''),
    );
    for (const entry of stale) console.log(`  stale: ${locale}/${entry}`);
    for (const key of orphaned) console.log(`  no English page: ${locale}/${key}`);
    for (const key of missing) console.log(`  missing: ${locale}/${key}`);
  }
}

function fail(message) {
  console.error(message);
  process.exit(1);
}

function main(args) {
  const [command = 'status', ...pages] = args;
  if (command === 'status' && pages.length === 0) return status();
  if (command === 'hash' && pages.length === 1) {
    const { key } = splitLocale(pageName(pages[0]));
    const hash = englishPageHashes()[key];
    if (hash === undefined) fail(`There is no English page named ${key}.`);
    return console.log(hash);
  }
  if (command === 'stamp' && pages.length > 0) {
    const hashes = englishPageHashes();
    for (const page of pages) {
      const name = pageName(page);
      const { locale, key } = splitLocale(name);
      if (locale === undefined) fail(`${name} is not a translated page; name it with its language, such as fr/${name}.`);
      if (!(key in hashes)) fail(`There is no English page named ${key} for ${name}.`);
      const path = translatedPages(locale).get(key);
      if (path === undefined) fail(`${name} does not exist; create src/content/docs/${name}.md (or .mdx) first.`);
      try {
        writeFileSync(path, withSourceHash(readFileSync(path, 'utf8'), hashes[key]));
      } catch (error) {
        fail(`${name}: ${error.message}`);
      }
      console.log(`${name}: sourceHash ${hashes[key]}`);
    }
    return;
  }
  fail('Usage: node scripts/translations.mjs [status | hash <page> | stamp <page>...]');
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) main(process.argv.slice(2));
