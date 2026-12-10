import { defineCollection } from 'astro:content';
import { z } from 'astro/zod';
import { docsLoader, i18nLoader } from '@astrojs/starlight/loaders';
import { docsSchema, i18nSchema } from '@astrojs/starlight/schema';
import english from './content/i18n/en.json';

// The site's own interface strings (header, hero, translation banner) are the `mjolnir.*` keys of
// src/content/i18n/en.json. Every language file must translate all of them.
const siteStrings = z.object(
  Object.fromEntries(
    Object.keys(english)
      .filter((key) => key.startsWith('mjolnir.'))
      .map((key) => [key, z.string().min(1)]),
  ),
);

export const collections = {
  docs: defineCollection({
    loader: docsLoader(),
    schema: docsSchema({
      extend: z.object({
        // In a translated page: the hash of the English page it was translated from, written by
        // `node scripts/translations.mjs stamp`. src/routeData.ts shows a banner when it differs.
        sourceHash: z.string().regex(/^[0-9a-f]{12}$/).optional(),
      }),
    }),
  }),
  i18n: defineCollection({
    loader: i18nLoader(),
    schema: i18nSchema({ extend: siteStrings }),
  }),
};
