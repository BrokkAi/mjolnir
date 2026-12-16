import { test } from 'node:test';
import assert from 'node:assert/strict';
import { parseLinuxTrayHostReply, probeLinuxTrayHost, type LinuxTrayProbeResult } from '../electron/linuxTray.ts';

function fakeBus(answers: Record<string, LinuxTrayProbeResult | ((watcher: string) => LinuxTrayProbeResult)>) {
  const calls: { command: string; args: string[] }[] = [];
  const run = async (command: string, args: string[]): Promise<LinuxTrayProbeResult> => {
    calls.push({ command, args });
    const watcher = args.find(arg => arg.includes('StatusNotifierWatcher') && !arg.includes('Properties')) ?? '';
    const answer = answers[command];
    if (typeof answer === 'function') return answer(watcher);
    return answer ?? { missing: true };
  };
  return { run, calls };
}

test('the Linux tray probe reads boolean answers from dbus-send and gdbus', async () => {
  assert.equal(parseLinuxTrayHostReply('   variant       boolean true\n'), true);
  assert.equal(parseLinuxTrayHostReply('   variant       boolean false\n'), false);
  assert.equal(parseLinuxTrayHostReply('(<true>,)\n'), true);
  assert.equal(parseLinuxTrayHostReply('(<@v (<false>,),)\n'), false);
  assert.equal(parseLinuxTrayHostReply('Error: no such service'), null);
});

test('the Linux tray probe accepts a registered host from either watcher name', async () => {
  const { run, calls } = fakeBus({
    'dbus-send': watcher => watcher.includes('org.kde.StatusNotifierWatcher')
      ? { failed: true }
      : { stdout: '   variant       boolean true\n' },
  });
  assert.equal(await probeLinuxTrayHost(run), true);
  assert.equal(calls.every(call => call.command === 'dbus-send'), true);
  assert.equal(calls.length, 2);
});

test('the Linux tray probe falls back to gdbus only when dbus-send is missing', async () => {
  const gdbus = fakeBus({ gdbus: { stdout: '(<true>,)\n' } });
  assert.equal(await probeLinuxTrayHost(gdbus.run), true);
  assert.deepEqual(gdbus.calls.map(call => call.command), ['dbus-send', 'dbus-send', 'gdbus', 'gdbus']);

  const absent = fakeBus({ 'dbus-send': { stdout: 'boolean false\n' } });
  assert.equal(await probeLinuxTrayHost(absent.run), false);
  assert.equal(absent.calls.every(call => call.command === 'dbus-send'), true);

  const failed = fakeBus({ 'dbus-send': { failed: true } });
  assert.equal(await probeLinuxTrayHost(failed.run), false);
  assert.equal(failed.calls.every(call => call.command === 'dbus-send'), true);

  const none = fakeBus({});
  assert.equal(await probeLinuxTrayHost(none.run), false);
  assert.deepEqual([...new Set(none.calls.map(call => call.command))], ['dbus-send', 'gdbus']);
});
