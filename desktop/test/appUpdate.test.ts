import assert from 'node:assert/strict';
import { test } from 'node:test';
import { AppUpdateTracker, type AppUpdateState } from '../electron/appUpdate.ts';

function setup(options: { failInstall?: boolean } = {}) {
  const states: AppUpdateState[] = [];
  const downloaded: string[] = [];
  const errors: string[] = [];
  let installs = 0;
  const tracker = new AppUpdateTracker({
    install: () => {
      installs += 1;
      if (options.failInstall) throw new Error('installer did not start');
    },
    onChange: state => states.push(state),
    onDownloaded: version => downloaded.push(version),
    onError: message => errors.push(message),
  });
  return { tracker, states, downloaded, errors, installs: () => installs };
}

test('a download reports its progress once per percent, and a later hourly check does not announce it again', () => {
  const { tracker, states, downloaded } = setup();
  tracker.available('3.5.0');
  tracker.progress(12.4);
  tracker.progress(12.49);
  tracker.progress(12.6);
  tracker.downloaded('3.5.0');
  assert.deepEqual(states, [
    { phase: 'downloading', version: '3.5.0', percent: null },
    { phase: 'downloading', version: '3.5.0', percent: 12 },
    { phase: 'downloading', version: '3.5.0', percent: 13 },
    { phase: 'ready', version: '3.5.0' },
  ]);
  assert.deepEqual(downloaded, ['3.5.0']);
  assert.equal(tracker.readyVersion(), '3.5.0');

  // The hourly check finds the same release again and reuses the downloaded file.
  tracker.available('3.5.0');
  tracker.downloaded('3.5.0');
  assert.deepEqual(downloaded, ['3.5.0']);
  assert.deepEqual(tracker.current, { phase: 'ready', version: '3.5.0' });
});

test('installing starts once, closes the quit prompt by leaving ready, and a failed start returns to ready', () => {
  const { tracker, states, errors, installs } = setup();
  tracker.downloaded('3.5.0');
  assert.equal(tracker.installNow(), true);
  assert.equal(tracker.installNow(), false);
  assert.equal(installs(), 1);
  assert.equal(tracker.readyVersion(), null);
  assert.deepEqual(states.at(-1), { phase: 'installing', version: '3.5.0' });

  tracker.failed('Access is denied');
  assert.equal(tracker.readyVersion(), '3.5.0');
  assert.deepEqual(errors, ['Access is denied']);

  const throwing = setup({ failInstall: true });
  throwing.tracker.downloaded('3.5.0');
  assert.equal(throwing.tracker.installNow(), false);
  assert.equal(throwing.tracker.readyVersion(), '3.5.0');
  assert.deepEqual(throwing.errors, ['installer did not start']);

  // A check error while an update is already ready changes nothing.
  throwing.tracker.failed('offline');
  assert.equal(throwing.tracker.readyVersion(), '3.5.0');
  assert.deepEqual(throwing.errors, ['installer did not start']);
});

test('a download error clears the progress, while an error after it is ready leaves it ready', () => {
  const { tracker, errors } = setup();
  tracker.available('3.5.0');
  tracker.progress(40);
  tracker.failed('network reset');
  assert.deepEqual(tracker.current, { phase: 'idle' });
  assert.deepEqual(errors, []);
  assert.equal(tracker.installNow(), false);

  tracker.downloaded('3.5.0');
  tracker.failed('offline');
  assert.deepEqual(tracker.current, { phase: 'ready', version: '3.5.0' });
  assert.deepEqual(errors, []);
});
