import { execFile } from 'node:child_process';

/** Bounds the close-time answer when the session bus hangs. */
export const LINUX_TRAY_PROBE_TIMEOUT_MS = 1000;

const WATCHERS = ['org.kde.StatusNotifierWatcher', 'org.freedesktop.StatusNotifierWatcher'] as const;
const HOST_REGISTERED = 'IsStatusNotifierHostRegistered';

export type LinuxTrayProbeResult = { stdout: string } | { missing: true } | { failed: true };
export type LinuxTrayProbeRunner = (command: string, args: string[]) => Promise<LinuxTrayProbeResult>;

const runCommand: LinuxTrayProbeRunner = (command, args) => new Promise(resolve => {
  execFile(command, args, { encoding: 'utf8', timeout: LINUX_TRAY_PROBE_TIMEOUT_MS, windowsHide: true }, (error, stdout) => {
    if (!error) resolve({ stdout });
    else if ((error as NodeJS.ErrnoException).code === 'ENOENT') resolve({ missing: true });
    else resolve({ failed: true });
  });
});

/** Reads the boolean property reply from dbus-send or gdbus; anything else is unknown. */
export function parseLinuxTrayHostReply(output: string): boolean | null {
  const boolean = /\bboolean\s+(true|false)\b/i.exec(output);
  if (boolean) return boolean[1].toLowerCase() === 'true';
  const variant = /<\s*(true|false)\s*>/i.exec(output);
  if (variant) return variant[1].toLowerCase() === 'true';
  return null;
}

function queryArgs(tool: 'dbus-send' | 'gdbus', watcher: string): string[] {
  if (tool === 'dbus-send') {
    return [
      '--session',
      '--print-reply=literal',
      `--dest=${watcher}`,
      '/StatusNotifierWatcher',
      'org.freedesktop.DBus.Properties.Get',
      `string:${watcher}`,
      `string:${HOST_REGISTERED}`,
    ];
  }
  return [
    'call',
    '--session',
    '--dest',
    watcher,
    '--object-path',
    '/StatusNotifierWatcher',
    '--method',
    'org.freedesktop.DBus.Properties.Get',
    watcher,
    HOST_REGISTERED,
  ];
}

async function askWatcher(run: LinuxTrayProbeRunner, tool: 'dbus-send' | 'gdbus'): Promise<{ missing: boolean; available: boolean }> {
  const replies = await Promise.all(WATCHERS.map(watcher => run(tool, queryArgs(tool, watcher))));
  return {
    missing: replies.every(reply => 'missing' in reply),
    available: replies.some(reply => 'stdout' in reply && parseLinuxTrayHostReply(reply.stdout) === true),
  };
}

/**
 * Whether this Linux desktop has a StatusNotifier host that can show a tray
 * icon and bring a hidden window back. Electron creates a Tray object even on
 * desktops without one (stock GNOME, for example), so creation alone is not
 * proof of a restore path.
 */
export async function probeLinuxTrayHost(run: LinuxTrayProbeRunner = runCommand): Promise<boolean> {
  const dbus = await askWatcher(run, 'dbus-send');
  if (!dbus.missing) return dbus.available;
  return (await askWatcher(run, 'gdbus')).available;
}
