// End to end: the packaged main process and renderer against a real `mj` and
// a real daemon in its own configuration and data directories:
//
//     MJ_BIN=/path/to/mj npm run test:e2e        (under xvfb-run on Linux, or
//                                                with MJ_DESKTOP_HEADLESS=1)
//
// Without MJ_BIN the test is skipped, because it needs a built Mjolnir.

import assert from 'node:assert/strict';
import { execFile } from 'node:child_process';
import { mkdtemp, mkdir, rm, writeFile } from 'node:fs/promises';
import { createServer, type AddressInfo } from 'node:net';
import { tmpdir } from 'node:os';
import { dirname, join } from 'node:path';
import { test } from 'node:test';
import { fileURLToPath } from 'node:url';
import { promisify } from 'node:util';
import { _electron as electron } from 'playwright';

const run = promisify(execFile);
const appRoot = join(dirname(fileURLToPath(import.meta.url)), '..', '..');
const bin = process.env.MJ_BIN;

test('the app signs in to the local daemon and follows it across a restart', { skip: bin ? false : 'set MJ_BIN to a built mj' }, async () => {
  const root = await mkdtemp(join(tmpdir(), 'mj-desktop-e2e-'));
  const config = join(root, 'config');
  const data = join(root, 'data');
  await mkdir(config, { recursive: true });
  // The Web UI on a loopback port of its own: the default port may belong to
  // the person's own daemon, and a test daemon has no business on a tailnet.
  const port = await new Promise<number>((resolve, reject) => {
    const probe = createServer();
    probe.once('error', reject);
    probe.listen(0, '127.0.0.1', () => {
      const { port: free } = probe.address() as AddressInfo;
      probe.close(() => resolve(free));
    });
  });
  // The standard container targets exist whether or not the file names them,
  // and a daemon refreshes their image when it starts: on a machine with an
  // engine that is a registry pull. This test runs no container, so it names
  // them only to say never to pull.
  const never = (engine: string) => `[targets.${engine}]\nkind = "${engine}"\nimage = "ghcr.io/brokkai/mjolnir/session-base:latest"\npull_policy = "never"\n`;
  // The test reads English text from the window and from `mj`. Left on `auto`,
  // both follow the computer's language and nothing here matches on a French one.
  await writeFile(
    join(config, 'config.toml'),
    `version = 23\nlanguage = "en"\n\n[phone]\nbind = "127.0.0.1:${port}"\ntailscale_detect = false\n\n[targets.localhost]\nkind = "bare"\n\n${never('podman')}\n${never('docker')}`,
  );
  const env: Record<string, string> = {};
  for (const [key, value] of Object.entries(process.env)) if (value !== undefined) env[key] = value;
  // An isolated store: never the session's or the person's own instance.
  Object.assign(env, { MJ_BIN: bin!, MJ_CONFIG_DIR: config, MJ_DATA_DIR: data });
  delete env.MJ_SESSION_ID;
  delete env.MJ_INSTANCE;
  const mj = async (...args: string[]) => (await run(bin!, args, { env })).stdout;
  const daemonPid = async () => /Mjolnir daemon (\d+)/.exec(await mj('daemon', 'status'))?.[1];

  // MJ_DESKTOP_EXECUTABLE runs an installed or unpacked build (the executable
  // electron-builder produced) in place of the checkout.
  const packaged = process.env.MJ_DESKTOP_EXECUTABLE;
  const app = await electron.launch({
    executablePath: packaged,
    // MJ_DESKTOP_HEADLESS=1 runs without a display, where there is no xvfb.
    args: ['--no-sandbox', ...(process.env.MJ_DESKTOP_HEADLESS ? ['--ozone-platform=headless'] : []), ...(packaged ? [] : [appRoot]), `--user-data-dir=${join(root, 'electron')}`],
    env,
  });
  try {
    const page = await app.firstWindow();
    const failures: string[] = [];
    page.on('pageerror', error => failures.push(String(error)));

    // No `mj` command was run by this test: the app started the daemon itself.
    const status = page.getByTitle(/^Mjolnir this window shows/);
    await status.getByText(/mj \d+\.\d+/).waitFor({ timeout: 120_000 });
    assert.match((await status.textContent()) ?? '', /This computer/);
    await page.getByText('No sessions yet', { exact: true }).waitFor();
    assert.equal(page.url().startsWith('mj://app/'), true);

    // Find searches the window, can walk multiple matches in either direction,
    // and returns keyboard focus to the control that opened it.
    const newSession = page.getByRole('button', { name: /^New session/ });
    await newSession.focus();
    await page.keyboard.press('ControlOrMeta+f');
    const find = page.getByRole('searchbox', { name: 'Find in page' });
    const findStatus = page.getByRole('search', { name: 'Find in page' }).getByRole('status');
    await find.waitFor();
    await page.waitForFunction(() => document.activeElement === document.querySelector('[role="search"] input'));
    await page.keyboard.type('s');
    await page.waitForFunction(() => {
      const label = document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') ?? '';
      const count = /^(\d+) of (\d+)$/.exec(label);
      return count !== null && Number(count[2]) > 0;
    });
    assert.equal(await find.evaluate(element => element === document.activeElement), true);
    await page.keyboard.type('ession');
    assert.equal(await find.inputValue(), 'session');
    await page.waitForFunction(() => {
      const label = document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') ?? '';
      const count = /^(\d+) of (\d+)$/.exec(label);
      return count !== null && Number(count[2]) > 1;
    });
    const firstMatch = await findStatus.getAttribute('aria-label');
    const initialCount = Number(firstMatch?.split(' of ')[1]);
    await page.waitForFunction(() => (CSS.highlights.get('mj-find-active')?.size ?? 0) > 0);
    const anchor = await page.evaluateHandle(() => {
      const range = Array.from(CSS.highlights.get('mj-find-active') ?? [])[0];
      return { node: range.startContainer, offset: range.startOffset };
    });
    // Search follows visible page changes without including screen-reader-only
    // text or ignored timestamps, or moving the selected match when an earlier match appears.
    await page.evaluate(() => {
      const fixture = document.createElement('div');
      fixture.id = 'e2e-find-fixture';
      fixture.innerHTML = '<span>session</span><span class="sr-only">session</span><time data-find-ignore>session</time>' +
        '<details><summary>Details</summary><span>session</span></details>';
      document.body.prepend(fixture);
    });
    const waitForMatches = (count: number) => page.waitForFunction(expected => {
      const label = document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') ?? '';
      return Number(/ of (\d+)$/.exec(label)?.[1]) === expected;
    }, count);
    await waitForMatches(initialCount + 1);
    await page.waitForFunction(previous => {
      const range = Array.from(CSS.highlights.get('mj-find-active') ?? [])[0];
      return range?.startContainer === previous.node && range.startOffset === previous.offset;
    }, anchor);
    const summary = page.locator('#e2e-find-fixture summary');
    await summary.click();
    await waitForMatches(initialCount + 2);
    await summary.click();
    await waitForMatches(initialCount + 1);
    await page.locator('#e2e-find-fixture span').first().evaluate(element => { element.textContent = 'session session'; });
    await waitForMatches(initialCount + 2);
    await page.locator('#e2e-find-fixture span').first().evaluate(element => { element.textContent = 'other'; });
    await waitForMatches(initialCount);
    await page.locator('#e2e-find-fixture').evaluate(element => element.remove());
    await waitForMatches(initialCount);
    await anchor.dispose();
    await find.focus();
    await page.keyboard.press('Enter');
    await page.waitForFunction(previous => {
      const current = document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label');
      return Boolean(current && current !== previous);
    }, firstMatch);
    await page.keyboard.press('Shift+Enter');
    await page.waitForFunction(first => document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === first, firstMatch);
    await page.keyboard.press('Escape');
    await find.waitFor({ state: 'detached' });
    assert.equal(await newSession.evaluate(element => element === document.activeElement), true);

    // These are the DOM shapes rendered by MarkdownContent, a highlighted
    // code block and a collapsed transcript summary. Keep the long summary's
    // match beyond its clipped edge so finding it must reveal the match.
    await page.evaluate(() => {
      const fixture = document.createElement('section');
      fixture.id = 'e2e-find-rendered';
      fixture.style.cssText = 'position:fixed;left:20px;bottom:20px;z-index:20;background:var(--mj-bg)';
      fixture.innerHTML = '<p>silver\n<strong>otter</strong></p>' +
        '<pre><code><span class="hljs-keyword">const</span>  <span class="hljs-title">raven</span> = 1;\nnext line</code></pre>' +
        '<details><summary class="block truncate">' +
        'A long transcript summary with many words before the hidden needleinellipsis</summary></details>' +
        '<div id="find-scroll"><p>jknword</p><p>jknword</p></div>' +
        '<div id="find-hidden-row"><span>Leading chips</span><span>quartzchipneedle</span></div>' +
        '<div id="find-hidden-preview"><pre>' + 'preview line\n'.repeat(20) + 'quartzpreviewneedle</pre></div>';
      fixture.querySelector('summary')!.style.width = '140px';
      const scroller = fixture.querySelector<HTMLElement>('#find-scroll')!;
      scroller.style.cssText = 'height:64px;overflow:auto';
      scroller.querySelector<HTMLElement>('p:last-child')!.style.cssText = 'margin-top:200px;overflow:hidden';
      const row = fixture.querySelector<HTMLElement>('#find-hidden-row')!;
      row.style.cssText = 'width:180px;overflow:hidden;white-space:nowrap';
      row.querySelector<HTMLElement>('span')!.style.cssText = 'display:inline-block;width:400px';
      const preview = fixture.querySelector<HTMLElement>('#find-hidden-preview')!;
      preview.style.cssText = 'width:360px;max-height:48px;overflow:hidden';
      preview.querySelector<HTMLElement>('pre')!.style.margin = '0';
      document.body.append(fixture);
    });
    const clipped = await page.locator('#e2e-find-rendered summary').evaluate(element => {
      const text = element.firstChild!;
      const range = document.createRange();
      range.setStart(text, text.textContent!.indexOf('needleinellipsis'));
      range.setEnd(text, text.textContent!.length);
      return range.getBoundingClientRect().right > element.getBoundingClientRect().right;
    });
    assert.equal(clipped, true);
    await page.keyboard.press('ControlOrMeta+f');
    await find.waitFor();
    await page.waitForFunction(() => document.activeElement === document.querySelector('[role="search"] input'));
    const searchFor = async (query: string, raw: string) => {
      await find.fill(query);
      await page.waitForFunction(expected => {
        const range = Array.from(CSS.highlights.get('mj-find-active') ?? [])[0];
        return range?.toString() === expected && document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '1 of 1';
      }, raw);
    };
    await searchFor('silver otter', 'silver\notter');
    await searchFor('const  raven', 'const  raven');
    await find.fill('const raven');
    await page.waitForFunction(() => document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === 'No results');
    await searchFor('needleinellipsis', 'needleinellipsis');
    await page.waitForFunction(() => {
      const range = Array.from(CSS.highlights.get('mj-find-active') ?? [])[0];
      const summary = document.querySelector('#e2e-find-rendered summary');
      if (!(range instanceof Range) || !summary) return false;
      const match = range.getBoundingClientRect();
      const box = summary.getBoundingClientRect();
      const unclipped = getComputedStyle(summary).overflowX === 'visible' ||
        (match.left >= box.left - 1 && match.right <= box.right + 1);
      return unclipped && match.width > 0 && match.left >= 0 && match.right <= innerWidth &&
        match.top >= 0 && match.bottom <= innerHeight;
    });
    const summaryOffset = await page.locator('#e2e-find-rendered summary').evaluate(element => element.scrollLeft);
    // A match beyond an overflow-hidden chip row or a clipped preview must be
    // brought inside that element's visible bounds as well.
    const clipOffsets: number[] = [];
    for (const [query, selector, axis] of [
      ['quartzchipneedle', '#find-hidden-row', 'x'],
      ['quartzpreviewneedle', '#find-hidden-preview', 'y'],
    ] as const) {
      await searchFor(query, query);
      await page.waitForFunction(({ selector, axis }) => {
        const range = Array.from(CSS.highlights.get('mj-find-active') ?? [])[0];
        const clip = document.querySelector(selector);
        if (!(range instanceof Range) || !clip) return false;
        const hit = range.getBoundingClientRect();
        const box = clip.getBoundingClientRect();
        return axis === 'x'
          ? hit.left >= box.left - 1 && hit.right <= box.right + 1
          : hit.top >= box.top - 1 && hit.bottom <= box.bottom + 1;
      }, { selector, axis });
      const offset = await page.locator(selector).evaluate((element, direction) => direction === 'x' ? element.scrollLeft : element.scrollTop, axis);
      assert.ok(offset > 0);
      clipOffsets.push(offset);
    }
    assert.equal(await page.locator('#find-hidden-row').evaluate(element => element.scrollLeft), clipOffsets[0]);
    assert.equal(await page.locator('#e2e-find-rendered summary').evaluate(element => element.scrollLeft), summaryOffset);
    // First move the live range and rescan; a later nodeValue replacement
    // resets the live range but must retain the same shifted occurrence.
    const selectedPreview = await page.evaluateHandle(() => {
      const range = Array.from(CSS.highlights.get('mj-find-active') ?? [])[0];
      return { node: range.startContainer, offset: range.startOffset };
    });
    await page.locator('#find-hidden-preview').evaluate(element => {
      const pre = element.querySelector('pre')!;
      const earlier = document.createElement('span');
      earlier.id = 'find-earlier-preview';
      earlier.style.position = 'absolute';
      earlier.textContent = 'quartzpreviewneedle';
      element.insertBefore(earlier, pre);
      (pre.firstChild as Text).insertData(0, 'prefix ');
    });
    await page.waitForFunction(previous => {
      const range = Array.from(CSS.highlights.get('mj-find-active') ?? [])[0];
      return document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '2 of 2' &&
        range?.startContainer === previous.node && range.startOffset === previous.offset + 'prefix '.length;
    }, selectedPreview);
    await page.locator('#find-hidden-preview').evaluate(element => {
      element.querySelector('pre')!.firstChild!.nodeValue += ' suffix';
      element.querySelector('#find-earlier-preview')!.textContent += ' quartzpreviewneedle';
    });
    await page.waitForFunction(previous => {
      const range = Array.from(CSS.highlights.get('mj-find-active') ?? [])[0];
      return document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '3 of 3' &&
        range?.startContainer === previous.node && range.startOffset === previous.offset + 'prefix '.length;
    }, selectedPreview);
    await page.locator('#find-earlier-preview').evaluate(element => element.remove());
    await page.locator('#find-hidden-preview pre').evaluate(element => {
      element.firstChild!.nodeValue = element.firstChild!.nodeValue!.slice(0, -' suffix'.length);
    });
    await waitForMatches(1);
    await selectedPreview.dispose();
    await find.fill('');
    await page.keyboard.type('j');
    await page.waitForFunction(() => Array.from(CSS.highlights.get('mj-find-active') ?? [])[0]?.toString().toLowerCase() === 'j');
    assert.equal(await find.evaluate(element => element === document.activeElement), true);
    await page.keyboard.type('knword');
    assert.equal(await find.inputValue(), 'jknword');
    await page.waitForFunction(() => document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '1 of 2');
    await page.keyboard.press('Enter');
    await page.waitForFunction(() => document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '2 of 2');
    await page.keyboard.press('Shift+Enter');
    await page.waitForFunction(() => document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '1 of 2');
    await page.waitForFunction(() => {
      const box = document.querySelector('#find-scroll')!.getBoundingClientRect();
      const hit = document.querySelector('#find-scroll p')!.getBoundingClientRect();
      return hit.top >= box.top - 1 && hit.bottom <= box.bottom + 1;
    });
    // Removing the selected hit leaves the remaining occurrence unselected
    // and keeps the reader's position until they explicitly choose it.
    const beforeRemoval = await page.locator('#find-scroll').evaluate(element => element.scrollTop);
    await page.locator('#find-scroll p').first().evaluate(element => { element.textContent = 'updated'; });
    await page.waitForFunction(() => document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '0 of 1' &&
      (CSS.highlights.get('mj-find-active')?.size ?? 0) === 0);
    assert.equal(await page.locator('#find-scroll').evaluate(element => element.scrollTop), beforeRemoval);
    await page.keyboard.press('Enter');
    await page.waitForFunction(() => {
      const box = document.querySelector('#find-scroll')!.getBoundingClientRect();
      const hit = document.querySelector('#find-scroll p:last-child')!.getBoundingClientRect();
      return document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '1 of 1' &&
        hit.top >= box.top - 1 && hit.bottom <= box.bottom + 1;
    });
    const scrolledToHit = await page.locator('#find-scroll').evaluate(element => element.scrollTop);
    assert.ok(scrolledToHit > 0);
    // Moving away is the reader's choice. Growth of an auto-height clipped
    // ancestor of the same selected hit must not pull the scrollport back.
    const scrollBox = await page.locator('#find-scroll').boundingBox();
    assert.ok(scrollBox);
    await page.mouse.move(scrollBox.x + scrollBox.width / 2, scrollBox.y + scrollBox.height / 2);
    await page.mouse.wheel(0, -1000);
    await page.waitForFunction(() => document.querySelector('#find-scroll')!.scrollTop === 0);
    await page.locator('#find-scroll p:last-child').evaluate(element => {
      const growth = document.createElement('span');
      growth.style.cssText = 'display:block;height:120px';
      growth.textContent = 'jknword';
      element.append(growth);
    });
    await page.waitForFunction(() => {
      const range = Array.from(CSS.highlights.get('mj-find-active') ?? [])[0];
      return range?.startContainer === document.querySelector('#find-scroll p:last-child')?.firstChild &&
        document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '1 of 2';
    });
    await page.evaluate(() => new Promise<void>(resolve => requestAnimationFrame(() => resolve())));
    assert.equal(await page.locator('#find-scroll').evaluate(element => element.scrollTop), 0);
    // Explicitly selecting the hit again reveals it, and Escape leaves that
    // new scroll position in place too.
    await page.locator('#find-scroll p:last-child span').evaluate(element => element.remove());
    await page.waitForFunction(() => document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '1 of 1');
    await find.focus();
    await page.keyboard.press('Enter');
    await page.waitForFunction(() => document.querySelector('#find-scroll')!.scrollTop > 0);
    const selectedAgain = await page.locator('#find-scroll').evaluate(element => element.scrollTop);
    await page.keyboard.press('Escape');
    await find.waitFor({ state: 'detached' });
    assert.equal(await page.locator('#find-scroll').evaluate(element => element.scrollTop), selectedAgain);
    assert.equal(await page.locator('#find-hidden-row').evaluate(element => element.scrollLeft), clipOffsets[0]);
    assert.equal(await page.locator('#find-hidden-preview').evaluate(element => element.scrollTop), clipOffsets[1]);
    assert.equal(await page.locator('#e2e-find-rendered summary').evaluate(element => element.scrollLeft), summaryOffset);
    // The browser resets scrollLeft when a label becomes short. A later long
    // label must regain its ellipsis rather than retaining Find's clip style.
    const renderedSummary = page.locator('#e2e-find-rendered summary');
    assert.ok(summaryOffset > 0);
    const longSummary = await renderedSummary.textContent();
    await renderedSummary.evaluate(element => { element.textContent = 'Short summary'; });
    await page.waitForFunction(() => {
      const element = document.querySelector('#e2e-find-rendered summary')!;
      return element.scrollLeft === 0 && getComputedStyle(element).textOverflow === 'ellipsis';
    });
    await renderedSummary.evaluate((element, text) => { element.textContent = text; }, longSummary);
    await page.waitForFunction(() => {
      const element = document.querySelector('#e2e-find-rendered summary')!;
      return element.scrollLeft === 0 && element.scrollWidth > element.clientWidth && getComputedStyle(element).textOverflow === 'ellipsis';
    });
    assert.equal(await newSession.evaluate(element => element === document.activeElement), true);
    await page.locator('#e2e-find-rendered').evaluate(element => element.remove());

    // A window resize can change @container visibility without mutating the
    // text or its attributes. An open search must update in both directions.
    const originalSize = await app.evaluate(({ BrowserWindow }) => BrowserWindow.getAllWindows()[0]!.getSize());
    try {
      await app.evaluate(({ BrowserWindow }) => BrowserWindow.getAllWindows()[0]!.setSize(900, 700));
      await page.evaluate(() => {
        const fixture = document.createElement('div');
        fixture.id = 'e2e-find-container';
        fixture.className = '@container';
        fixture.style.cssText = 'position:fixed;top:100px;left:20px;width:calc(100vw - 300px)';
        fixture.innerHTML = '<span class="hidden @2xl:inline">quartzcontainerneedle</span>' +
          '<div id="find-resize-scroll"><div></div><p>quartzresizehit</p></div>';
        const scroller = fixture.querySelector<HTMLElement>('#find-resize-scroll')!;
        scroller.style.cssText = 'width:360px;height:60px;overflow:auto';
        (scroller.firstElementChild as HTMLElement).style.height = 'clamp(0px, calc(1200px - 100vw), 300px)';
        document.body.append(fixture);
      });
      await page.keyboard.press('ControlOrMeta+f');
      await find.waitFor();
      await find.fill('quartzcontainerneedle');
      await page.waitForFunction(() => getComputedStyle(document.querySelector('#e2e-find-container span')!).display === 'none' &&
        document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === 'No results');
      await app.evaluate(({ BrowserWindow }) => BrowserWindow.getAllWindows()[0]!.setSize(1200, 700));
      await page.waitForFunction(() => getComputedStyle(document.querySelector('#e2e-find-container span')!).display !== 'none' &&
        document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '0 of 1' &&
        (CSS.highlights.get('mj-find-active')?.size ?? 0) === 0);
      await page.keyboard.press('Enter');
      await page.waitForFunction(() => document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '1 of 1');
      await find.fill('quartzresizehit');
      await page.waitForFunction(() => document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '1 of 1' &&
        Array.from(CSS.highlights.get('mj-find-active') ?? [])[0]?.toString() === 'quartzresizehit');
      assert.equal(await page.locator('#find-resize-scroll').evaluate(element => element.scrollTop), 0);
      await app.evaluate(({ BrowserWindow }) => BrowserWindow.getAllWindows()[0]!.setSize(900, 700));
      await page.waitForFunction(() => {
        const scroller = document.querySelector('#find-resize-scroll')!;
        const hit = scroller.querySelector('p')!.getBoundingClientRect();
        const box = scroller.getBoundingClientRect();
        return hit.top > box.bottom &&
          document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '1 of 1';
      });
      await page.evaluate(() => new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))));
      assert.equal(await page.locator('#find-resize-scroll').evaluate(element => element.scrollTop), 0);
      await page.keyboard.press('Enter');
      await page.waitForFunction(() => {
        const scroller = document.querySelector('#find-resize-scroll')!;
        const hit = scroller.querySelector('p')!.getBoundingClientRect();
        const box = scroller.getBoundingClientRect();
        return scroller.scrollTop > 0 && hit.top >= box.top - 1 && hit.bottom <= box.bottom + 1;
      });
      // Shrinking just the pane, as a sidebar resize does, can clip the same
      // selected hit without changing the window or the search text.
      const paneResize = await page.locator('#find-resize-scroll').evaluate(element => {
        element.scrollTop = element.scrollHeight;
        element.style.height = '28px';
        return { top: element.scrollTop, clipped: element.querySelector('p')!.getBoundingClientRect().bottom > element.getBoundingClientRect().bottom + 1 };
      });
      assert.equal(paneResize.clipped, true);
      await page.evaluate(() => new Promise<void>(resolve => requestAnimationFrame(() => requestAnimationFrame(() => resolve()))));
      assert.equal(await page.locator('#find-resize-scroll').evaluate(element => element.scrollTop), paneResize.top);
      await page.keyboard.press('Enter');
      await page.waitForFunction(() => {
        const scroller = document.querySelector('#find-resize-scroll')!;
        const hit = scroller.querySelector('p')!.getBoundingClientRect();
        const box = scroller.getBoundingClientRect();
        return hit.top >= box.top - 1 && hit.bottom <= box.bottom + 1 &&
          document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === '1 of 1';
      });
      await find.fill('quartzcontainerneedle');
      await page.waitForFunction(() => getComputedStyle(document.querySelector('#e2e-find-container span')!).display === 'none' &&
        document.querySelector('[role="search"] [role="status"]')?.getAttribute('aria-label') === 'No results');
      await page.keyboard.press('Escape');
      await find.waitFor({ state: 'detached' });
      await page.locator('#e2e-find-container').evaluate(element => element.remove());
    } finally {
      await app.evaluate(({ BrowserWindow }, [width, height]) => BrowserWindow.getAllWindows()[0]!.setSize(width, height), originalSize);
    }

    // Escape closes Find even if the reader moved focus to the sidebar, and
    // must not also navigate the underlying page.
    await page.keyboard.press('ControlOrMeta+f');
    await find.waitFor();
    await find.fill('session');
    await page.waitForFunction(() => (CSS.highlights.get('mj-find-active')?.size ?? 0) > 0);
    const beforeEscape = page.url();
    await page.getByRole('textbox', { name: 'Filter sessions' }).click();
    await page.keyboard.press('Escape');
    await find.waitFor({ state: 'detached' });
    assert.equal(page.url(), beforeEscape);

    // A dialog takes precedence over an open, empty Find bar.
    await page.keyboard.press('ControlOrMeta+f');
    await find.waitFor();
    assert.equal(await find.inputValue(), '');
    await page.keyboard.press('ControlOrMeta+/');
    const shortcuts = page.getByRole('dialog', { name: 'Keyboard shortcuts' });
    await shortcuts.waitFor();
    await find.waitFor({ state: 'detached' });
    await page.keyboard.press('Escape');
    await shortcuts.waitFor({ state: 'detached' });

    // Hard-won: 1cb207db7: New session on a fresh install only showed a toast telling the person to run `mj workspaces create`.
    // This daemon has no workspace yet, and a new session belongs to one. New
    // session makes the first one and opens the form, instead of sending the
    // person to the command line.
    await page.getByRole('button', { name: /^New session/ }).click();
    await page.getByRole('heading', { name: 'New session', exact: true }).first().waitFor();
    const listed = JSON.parse(await mj('workspaces', 'list', '--json')) as { workspaces: { name: string }[] };
    assert.deepEqual(listed.workspaces.map(workspace => workspace.name), ['workspace']);
    await page.getByTitle('Back to the conversation (Esc)').click();
    await page.getByText('No sessions yet', { exact: true }).waitFor();

    // A screen served by the web viewer's own component, through the app's protocol.
    await page.getByTitle('Targets').click();
    await page.getByText('localhost').first().waitFor();

    // Where sessions run is in the sidebar from the start: this computer's
    // runtimes, the way to put another computer on that list, and the way to
    // show Mjolnir on another computer in this window instead.
    const where = page.getByRole('region', { name: 'Where sessions run' });
    await where.getByText('Mjolnir on This computer').waitFor();
    await where.getByRole('heading', { name: 'This computer' }).waitFor();
    await where.getByText('localhost', { exact: true }).waitFor();
    await where.getByRole('button', { name: /Switch/ }).click();
    const others = page.getByRole('dialog', { name: 'Mjolnir on other computers' });
    await others.getByText('connected', { exact: true }).waitFor();
    await others.getByRole('button', { name: 'Close' }).click();
    await others.waitFor({ state: 'detached' });
    await where.getByRole('button', { name: 'Add machine' }).click();
    const destination = page.getByRole('textbox', { name: /SSH destination/ });
    await destination.waitFor();
    assert.equal(await destination.evaluate(element => element === document.activeElement), true);
    await page.getByTitle('Back to the conversation (Esc)').click();
    await page.getByText('No sessions yet', { exact: true }).waitFor();
    await page.getByRole('button', { name: 'Add machine…' }).waitFor();

    // The phone sign-in the daemon reports, read through its viewer-only
    // route. This daemon serves loopback only, so there is no QR code to
    // scan: the window says so and lists the address and code that
    // `mj daemon status` prints.
    const [, address, code] = /web viewer (http:\S+?); viewer code (\d+)/.exec(await mj('daemon', 'status')) ?? [];
    assert.ok(address && code);
    // Upgrade readiness probes must reach the daemon, even though GET / serves
    // the desktop shell. A shell response here would trigger premature retries.
    const probe = await page.evaluate(async () => {
      const response = await fetch('/', { method: 'HEAD', cache: 'no-store' });
      return { status: response.status, body: await response.text(), policy: response.headers.get('content-security-policy') };
    });
    const daemonRoot = await fetch(address, { method: 'HEAD' });
    assert.equal(daemonRoot.status, 200);
    assert.deepEqual(probe, { status: 200, body: '', policy: daemonRoot.headers.get('content-security-policy') });
    await page.getByText('Open on phone', { exact: true }).click();
    const phone = page.getByRole('dialog', { name: 'Open on your phone' });
    await phone.getByText('only this computer can reach it').waitFor();
    await phone.getByText(address, { exact: true }).waitFor();
    await phone.getByText(code, { exact: true }).waitFor();
    await phone.getByRole('button', { name: 'Close' }).click();

    // The terminal drawer opens from the keyboard and, with no session to
    // run a shell in, says what it needs.
    await page.keyboard.press('Control+`');
    await page.getByRole('region', { name: 'Terminal' }).getByText('Select a session').waitFor();
    await page.keyboard.press('Control+`');
    await page.getByRole('region', { name: 'Terminal' }).waitFor({ state: 'hidden' });
    // Settings and the list of shortcuts each have a button, so neither needs
    // a shortcut the person has not been shown yet.
    const settings = page.getByText('Agent Profiles', { exact: true });
    const help = page.getByRole('dialog', { name: 'Keyboard shortcuts' });
    await page.getByTitle(/^Settings/).click();
    await settings.waitFor();
    await page.getByTitle(/^Keyboard shortcuts/).click();
    await help.getByText('Open settings').waitFor();
    // Escape closes the list alone; a second one leaves the page under it.
    await page.keyboard.press('Escape');
    await help.waitFor({ state: 'detached' });
    assert.equal(await settings.isVisible(), true);
    await page.keyboard.press('Escape');
    await page.getByText('No sessions yet', { exact: true }).waitFor();
    // Priority opens from its shortcut inside a `<main>` scrollport, hides browser
    // Web Push prompts, and offers New session instead of the browser Workspaces CTA.
    await page.keyboard.press('ControlOrMeta+p');
    const priority = page.locator('main');
    await priority.getByRole('heading', { name: 'Priority', exact: true }).waitFor();
    assert.equal(await priority.getByLabel('Push notifications').count(), 0);
    await priority.getByRole('button', { name: 'New session', exact: true }).waitFor();
    await page.keyboard.press('Escape');
    await page.getByText('No sessions yet', { exact: true }).waitFor();
    await page.keyboard.press('ControlOrMeta+,');
    await settings.waitFor();

    // AFK is one click from the title bar. While the person is away a screen
    // covers the window, whoever turned AFK on, and one key brings them back.
    const afk = page.getByRole('dialog', { name: 'AFK' });
    const awayBecomes = async (state: 'on' | 'off') => {
      const deadline = Date.now() + 30_000;
      while ((await mj('daemon', 'afk', 'status')).trim() !== `Operator away: ${state}`) {
        assert.ok(Date.now() < deadline, `the daemon never reported Operator away: ${state}`);
        await new Promise(resolve => setTimeout(resolve, 200));
      }
    };
    await page.getByRole('button', { name: 'Go AFK', exact: true }).click();
    await afk.waitFor();
    await awayBecomes('on');
    await page.keyboard.press('Escape');
    await afk.waitFor({ state: 'detached' });
    await awayBecomes('off');
    // The settings page under the screen kept its place.
    assert.equal(await settings.isVisible(), true);
    await mj('daemon', 'afk', 'on');
    await afk.waitFor();
    // A menu item or its accelerator reaches the window from the main
    // process, past the screen's key handler, and waits too.
    const menu = (command: string) => app.evaluate(({ BrowserWindow }, name) => BrowserWindow.getAllWindows()[0]?.webContents.send('mj:command', name), command);
    await menu('shortcuts');
    await page.waitForTimeout(500);
    assert.equal(await help.count(), 0);
    await afk.getByRole('button', { name: "I'm back" }).click();
    await afk.waitFor({ state: 'detached' });
    await awayBecomes('off');
    await menu('shortcuts');
    await help.waitFor();
    await page.keyboard.press('Escape');
    await help.waitFor({ state: 'detached' });

    const first = await daemonPid();
    assert.ok(first);
    await mj('daemon', 'stop');
    // The daemon is gone. The app notices, starts it again through `mj`, signs
    // in with the new viewer code and shows itself connected, with no reload.
    await status.getByText(/reconnecting|upgrading/).waitFor({ timeout: 60_000 });
    await status.getByText(/mj \d+\.\d+/).waitFor({ timeout: 120_000 });
    const second = await daemonPid();
    assert.ok(second);
    assert.notEqual(second, first);
    assert.deepEqual(failures, []);
  } finally {
    await app.close();
    await mj('daemon', 'stop').catch(() => undefined);
    await rm(root, { recursive: true, force: true });
  }
});
