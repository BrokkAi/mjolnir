import { existsSync, readFileSync, readdirSync, statSync } from 'node:fs';
import { extname, join, relative, sep } from 'node:path';
import { fileURLToPath } from 'node:url';
import { normalizeBase } from '../rehype-base-path-links.mjs';
import { translatedPages, translationLocales } from './translations.mjs';

const docsRoot = fileURLToPath(new URL('..', import.meta.url));
const distRoot = join(docsRoot, 'dist');
const base = normalizeBase(process.env.PUBLIC_DOCS_BASE ?? '/');
const origin = 'https://docs.invalid';

// A page written in a language links to pages in that language: an English page to English
// pages, /fr/install/ to /fr/... A page with no translation is built from the English one under
// /fr/ and keeps its English links, so it is not checked. A link that names its target's
// language with hreflang (the stale-translation banner's link to the English page) may cross.
const locales = new Set(translationLocales.map(({ locale }) => locale));
const translatedHtml = new Set(
  translationLocales.flatMap(({ locale }) =>
    [...translatedPages(locale).keys()].map((key) => {
      const slug = key.replace(/(?:^|\/)index$/, '');
      return slug === '' ? `${locale}/index.html` : `${locale}/${slug}/index.html`;
    }),
  ),
);

/** The locale of a built file from its path under dist (undefined for English). */
function localeOf(distPath) {
  const first = distPath.split('/')[0];
  return locales.has(first) ? first : undefined;
}

// A heading's id is made from its text, so a translated page has its own anchors: a link in a
// translated page to /fr/security/#... must name the French heading once that page is
// translated, and the English one until then. Links in English pages are not checked this way.
const idsByFile = new Map();
function idsIn(file) {
  let ids = idsByFile.get(file);
  if (!ids) {
    ids = new Set([...readFileSync(file, 'utf8').matchAll(/\bid="([^"]*)"/g)].map((match) => match[1]));
    idsByFile.set(file, ids);
  }
  return ids;
}

/** The HTML tag around position `index`. */
function tagAround(html, index) {
  return html.slice(html.lastIndexOf('<', index), html.indexOf('>', index) + 1);
}

function walkFiles(directory) {
  const pending = [directory];
  const files = [];
  while (pending.length > 0) {
    const current = pending.pop();
    for (const entry of readdirSync(current)) {
      const path = join(current, entry);
      if (statSync(path).isDirectory()) pending.push(path);
      else files.push(path);
    }
  }
  return files;
}

function publicPathFor(file) {
  const path = relative(distRoot, file).split(sep).join('/');
  const prefix = base === '/' ? '' : base;
  if (path === 'index.html') return `${prefix}/`;
  if (path.endsWith('/index.html')) return `${prefix}/${path.slice(0, -'index.html'.length)}`;
  return `${prefix}/${path}`;
}

function targetFileFor(pathname) {
  if (base !== '/' && pathname !== base && !pathname.startsWith(`${base}/`)) return null;
  const sitePath = decodeURIComponent(base === '/' ? pathname : pathname.slice(base.length));
  const relativePath = sitePath.replace(/^\/+/, '');
  const candidates = [];
  if (relativePath === '' || sitePath.endsWith('/')) {
    candidates.push(join(distRoot, relativePath, 'index.html'));
  } else {
    candidates.push(join(distRoot, relativePath));
    if (!extname(relativePath)) {
      candidates.push(join(distRoot, `${relativePath}.html`));
      candidates.push(join(distRoot, relativePath, 'index.html'));
    }
  }
  return candidates.find(existsSync) ?? null;
}

if (!existsSync(distRoot)) {
  console.error('docs/dist does not exist; run the docs build first.');
  process.exit(1);
}

const htmlFiles = walkFiles(distRoot).filter((file) => file.endsWith('.html'));
const failures = new Set();
let checked = 0;

for (const sourceFile of htmlFiles) {
  const html = readFileSync(sourceFile, 'utf8');
  const source = relative(distRoot, sourceFile).split(sep).join('/');
  const pageUrl = new URL(publicPathFor(sourceFile), origin);
  const pageLocale = localeOf(source);
  const translated = translatedHtml.has(source);
  const checkLanguage = pageLocale === undefined || translated;

  for (const match of html.matchAll(/\b(?:href|src)="([^"]*)"/g)) {
    const value = match[1].replaceAll('&amp;', '&');
    if (value === '' || value.startsWith('//') || /^[a-z][a-z\d+.-]*:/i.test(value)) continue;
    checked += 1;

    if (base !== '/' && value.startsWith('/') && value !== base && !value.startsWith(`${base}/`)) {
      failures.add(`${source}: ${value} omits deployment base ${base}`);
      continue;
    }

    const targetUrl = new URL(value, pageUrl);
    const target = targetFileFor(targetUrl.pathname);
    if (!target) {
      failures.add(`${source}: ${value} does not resolve to a built file`);
      continue;
    }

    const targetPath = relative(distRoot, target).split(sep).join('/');
    const fragment = decodeURIComponent(targetUrl.hash.slice(1));
    if (translated && fragment !== '' && targetPath.endsWith('.html') && !idsIn(target).has(fragment)) {
      failures.add(`${source}: ${value} names no element of ${targetPath}`);
    }
    if (
      checkLanguage &&
      targetPath.endsWith('.html') &&
      localeOf(targetPath) !== pageLocale &&
      !/\bhreflang="/.test(tagAround(html, match.index))
    ) {
      const language = pageLocale === undefined ? 'English' : `/${pageLocale}/`;
      failures.add(`${source}: ${value} leaves this page's language; link to the ${language} page instead`);
    }
  }
}

if (failures.size > 0) {
  console.error(`Found ${failures.size} broken internal docs link(s):`);
  for (const failure of [...failures].sort()) console.error(`- ${failure}`);
  process.exit(1);
}

console.log(
  `Checked ${checked} internal docs links across ${htmlFiles.length} HTML files, ` +
    `${translatedHtml.size} of them translated pages (base: ${base}).`,
);
