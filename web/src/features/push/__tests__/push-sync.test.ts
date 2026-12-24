import { readFileSync } from 'node:fs';
import { resolve } from 'node:path';
import { expect, it, vi } from 'vitest';

interface Sent { action: string; endpoint: string; language: string | null }

/** The one IndexedDB record push-sync.js keeps, with only the calls it makes. */
function fakeIndexedDB() {
  let saved: unknown;
  return {
    open() {
      const request: Record<string, unknown> = {
        result: {
          close() {},
          transaction() {
            const tx: Record<string, unknown> = {};
            queueMicrotask(() => (tx.oncomplete as () => void)());
            tx.objectStore = () => ({
              get: () => ({ result: structuredClone(saved) }),
              put: (value: unknown) => { saved = structuredClone(value); return {}; },
            });
            return tx;
          },
        },
      };
      queueMicrotask(() => (request.onsuccess as () => void)());
      return request;
    },
  };
}

// A page knows the language it is shown in; the service worker, which renews an
// endpoint with no page open, does not, and must not lose it.
it('sends the language of the last page that named one, from the service worker too', async () => {
  const sent: Sent[] = [];
  let endpoint = 'https://push/1';
  const registration = {
    pushManager: { getSubscription: async () => ({ endpoint, toJSON: () => ({ endpoint }) }) },
  };
  const scope = {
    indexedDB: fakeIndexedDB(),
    navigator: { locks: { request: (_name: string, work: () => unknown) => work() } },
    Notification: { permission: 'granted' },
    fetch: vi.fn(async (_url: string, init: RequestInit) => {
      const body = JSON.parse(String(init.body)) as { action: string; subscription: { endpoint: string } };
      sent.push({ action: body.action, endpoint: body.subscription.endpoint, language: new Headers(init.headers).get('accept-language') });
      return { ok: true };
    }),
  };
  const source = readFileSync(resolve(process.cwd(), 'public/push-sync.js'), 'utf8');
  const globals: { MjPush?: {
    setEnabled: (enabled: boolean, registration: unknown, language: string) => Promise<boolean>;
    reconcile: (registration: unknown, oldEndpoint?: string, language?: string) => Promise<boolean>;
  } } = {};
  // The script is shared with the service worker, so it is not a module.
  new Function('globalThis', ...Object.keys(scope), source)(globals, ...Object.values(scope));
  const push = globals.MjPush!;

  await push.setEnabled(true, registration, 'fr');
  endpoint = 'https://push/2';
  await push.reconcile(registration, 'https://push/1');
  await push.reconcile(registration, undefined, 'es');
  expect(sent).toEqual([
    { action: 'push-subscribe', endpoint: 'https://push/1', language: 'fr' },
    { action: 'push-renew', endpoint: 'https://push/2', language: 'fr' },
    { action: 'push-subscribe', endpoint: 'https://push/2', language: 'fr' },
    { action: 'push-subscribe', endpoint: 'https://push/2', language: 'es' },
  ]);
});
