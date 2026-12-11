import { afterEach, describe, expect, it } from 'vitest';
import {
  LANGUAGE_STORAGE_KEY,
  activeLanguage,
  activeLocale,
  configureLanguage,
  resolveLanguage,
  startLanguage,
  t,
  tn,
} from '..';

function preferLanguages(languages: string[]) {
  Object.defineProperty(navigator, 'languages', { configurable: true, get: () => languages });
}

afterEach(async () => {
  await configureLanguage('en');
  localStorage.clear();
  delete (navigator as { languages?: unknown }).languages;
});

describe('language choice', () => {
  // A fixed choice decides for every browser; `auto`, and no choice at all
  // from a daemon older than the setting, follow the browser, but only to a
  // finished language, so nobody gets a partly translated page unasked.
  it('takes a configured language, and resolves auto or no choice from the browser to a detected language only', () => {
    expect(resolveLanguage('fr', ['es-ES'], [])).toBe('fr');
    expect(resolveLanguage('pt-BR', [], [])).toBe('pt-BR');
    expect(resolveLanguage('tlh', ['fr-FR'], ['fr'])).toBe('en');
    expect(resolveLanguage('auto', ['fr-FR'], [])).toBe('en');

    const detected = ['fr', 'pt-BR'];
    for (const choice of ['auto', undefined, '']) {
      expect(resolveLanguage(choice, ['fr-FR'], detected)).toBe('fr');
      expect(resolveLanguage(choice, ['fr-CA'], detected)).toBe('fr');
      // Another region of a language is served by the catalog there is.
      expect(resolveLanguage(choice, ['pt-PT'], detected)).toBe('pt-BR');
      // A language Mjolnir does not offer is passed over; English stops the search.
      expect(resolveLanguage(choice, ['de-DE', 'not a tag', 'fr'], detected)).toBe('fr');
      expect(resolveLanguage(choice, ['en-US', 'fr'], detected)).toBe('en');
      expect(resolveLanguage(choice, ['es-ES'], detected)).toBe('en');
      expect(resolveLanguage(choice, [], detected)).toBe('en');
    }
  });

  it('draws the first frame in the language shown last, then follows the configuration', async () => {
    preferLanguages(['fr-FR', 'en-GB']);
    localStorage.setItem(LANGUAGE_STORAGE_KEY, 'fr');
    await startLanguage();
    expect(activeLanguage()).toBe('fr');
    expect(activeLocale()).toBe('fr-FR');
    expect(document.documentElement.lang).toBe('fr');
    expect(t('Settings')).toBe('Paramètres');

    await configureLanguage('es');
    expect(t('Settings')).toBe('Configuración');
    expect(localStorage.getItem(LANGUAGE_STORAGE_KEY)).toBe('es');

    // Auto follows the browser: French here, English once the browser prefers
    // a language Mjolnir has no catalog for.
    await configureLanguage(undefined);
    expect(activeLanguage()).toBe('fr');
    expect(t('Settings')).toBe('Paramètres');
    expect(localStorage.getItem(LANGUAGE_STORAGE_KEY)).toBe('fr');

    preferLanguages(['de-DE', 'en-GB']);
    await configureLanguage('auto');
    expect(activeLanguage()).toBe('en');
    expect(activeLocale()).toBe('en-GB');
    expect(t('Settings')).toBe('Settings');
    expect(localStorage.getItem(LANGUAGE_STORAGE_KEY)).toBe('en');

    // A remembered language this build has no catalog for is ignored.
    localStorage.setItem(LANGUAGE_STORAGE_KEY, 'tlh');
    await startLanguage();
    expect(activeLanguage()).toBe('en');
  });

  it('shows the language asked for last, whatever order the catalogs arrive in', async () => {
    const french = configureLanguage('fr');
    await configureLanguage('en');
    await french;
    expect(activeLanguage()).toBe('en');
    expect(t('Settings')).toBe('Settings');
  });
});

describe('plural forms', () => {
  // English's rule (1 is singular) is wrong elsewhere: French counts 0 as
  // singular, and every language here leaves millions to its `many` form,
  // which a catalog may leave to `other`.
  it('chooses the form the active language gives the count', async () => {
    const attention = (n: number) => tn(n, '%d needs attention', '%d need attention', n);
    expect([0, 1, 2].map(attention)).toEqual(['0 need attention', '1 needs attention', '2 need attention']);

    await configureLanguage('fr');
    expect([0, 1, 2, 1_000_000].map(attention)).toEqual([
      '0 demande votre attention',
      '1 demande votre attention',
      '2 demandent votre attention',
      '1000000 demandent votre attention',
    ]);

    await configureLanguage('es');
    expect([0, 1, 2].map(attention)).toEqual(['0 requieren atención', '1 requiere atención', '2 requieren atención']);
  });
});
