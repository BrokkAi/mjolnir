import { defineRouteMiddleware } from '@astrojs/starlight/route-data';

// The current hash of every English page, keyed by page name (`overview`, `index`). astro.config.mjs
// computes it at build time with scripts/translations.mjs, which owns the hash.
declare const __MJOLNIR_ENGLISH_PAGE_HASHES__: Record<string, string>;

const htmlEscapes: Record<string, string> = { '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;' };
const escapeHtml = (text: string) => text.replace(/[&<>"]/g, (character) => htmlEscapes[character]!);

export const onRequest = defineRouteMiddleware((context) => {
  const route = context.locals.starlightRoute;
  const { t } = context.locals;

  const socialCardAlt = t('mjolnir.socialCard.alt');
  route.head.push(
    { tag: 'meta', attrs: { property: 'og:image:alt', content: socialCardAlt } },
    { tag: 'meta', attrs: { name: 'twitter:image:alt', content: socialCardAlt } },
  );

  // A translated page whose English page has changed since its sourceHash was recorded says so.
  // Untranslated pages fall back to English and carry Starlight's own notice instead.
  const { locale, isFallback, entry } = route;
  if (locale === undefined || isFallback) return;
  const page = /(?:^|\/)src\/content\/docs\/([^/]+)\/(.+)\.mdx?$/.exec(entry.filePath.replaceAll('\\', '/'));
  if (!page || page[1] !== locale) return;
  const name = page[2]!;
  const englishHash = __MJOLNIR_ENGLISH_PAGE_HASHES__[name];
  // A translation without an English page is listed by `node scripts/translations.mjs`.
  if (englishHash === undefined || entry.data.sourceHash === englishHash) return;

  const englishPath = name === 'index' ? '/' : `/${name.replace(/(?:^|\/)index$/, '')}/`;
  const href = `${import.meta.env.BASE_URL.replace(/\/+$/, '')}${englishPath}`;
  const notice = `${escapeHtml(t('mjolnir.staleTranslation.notice'))} <a href="${escapeHtml(href)}" hreflang="en">${escapeHtml(t('mjolnir.staleTranslation.link'))}</a>`;
  const existing = entry.data.banner?.content;
  entry.data.banner = { content: existing ? `${notice}<br />${existing}` : notice };
});
