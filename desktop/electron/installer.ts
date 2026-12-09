// Installing Mjolnir itself, for a person who installed only the desktop app.
//
// There is one installer for Mjolnir: the project's own install.sh and
// install.ps1, the same scripts the documentation tells people to pipe into a
// shell. The app downloads the one for this system and runs it, so choosing
// the release, verifying its checksum and placing the binaries stays in one
// place and behaves the same however Mjolnir was installed.

import { spawn } from 'node:child_process';
import type { Fetch } from './daemon.ts';

const SCRIPTS = 'https://raw.githubusercontent.com/BrokkAi/mjolnir/master';

export interface InstallerCommand {
  url: string;
  program: string;
  args: string[];
}

/** The installer for a platform: the script to fetch and the shell that reads it from standard input. */
export function installerFor(platform: NodeJS.Platform): InstallerCommand {
  if (platform === 'win32') {
    return {
      url: `${SCRIPTS}/install.ps1`,
      program: 'powershell.exe',
      args: ['-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-Command', '-'],
    };
  }
  return { url: `${SCRIPTS}/install.sh`, program: 'bash', args: ['-s'] };
}

/**
 * Run the installer. Resolves with null when it succeeded, or with what went
 * wrong, ending with the installer's own last lines. Every line it prints is
 * passed to `onOutput` as it arrives.
 */
export async function installMjolnir(
  fetchImpl: Fetch,
  command: InstallerCommand,
  env: NodeJS.ProcessEnv,
  onOutput: (line: string) => void,
): Promise<string | null> {
  let script: string;
  try {
    const response = await fetchImpl(command.url);
    if (!response.ok) return `Could not download the Mjolnir installer (HTTP ${response.status} from ${command.url}).`;
    script = await response.text();
  } catch (error) {
    return `Could not download the Mjolnir installer: ${error instanceof Error ? error.message : String(error)}`;
  }

  return new Promise(resolve => {
    const tail: string[] = [];
    const child = spawn(command.program, command.args, { env, windowsHide: true, stdio: ['pipe', 'pipe', 'pipe'] });
    const collect = (stream: NodeJS.ReadableStream) => {
      let pending = '';
      stream.setEncoding('utf8');
      stream.on('data', (chunk: string) => {
        const lines = (pending + chunk).split(/\r?\n/);
        pending = lines.pop() ?? '';
        for (const line of lines) emit(line);
      });
      stream.on('end', () => {
        if (pending) emit(pending);
      });
    };
    const emit = (line: string) => {
      tail.push(line);
      if (tail.length > 12) tail.shift();
      onOutput(line);
    };
    // Both pipes are read from the moment the process starts, so a script
    // that prints while it still reads its own text can never block.
    collect(child.stdout);
    collect(child.stderr);
    child.on('error', error => resolve(`Could not run ${command.program}: ${error.message}`));
    child.on('close', code => {
      if (code === 0) resolve(null);
      else resolve(`The Mjolnir installer failed (exit ${code ?? 'by signal'}).\n${tail.join('\n')}`.trim());
    });
    // A shell that exited early closes its input; that is reported by `close`.
    child.stdin.on('error', () => undefined);
    child.stdin.end(script);
  });
}
