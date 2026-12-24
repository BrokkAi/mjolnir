import assert from 'node:assert/strict';
import { chmodSync, copyFileSync, appendFileSync, mkdirSync, mkdtempSync, readFileSync, readdirSync, rmSync, writeFileSync, existsSync } from 'node:fs';
import { createHash } from 'node:crypto';
import { createServer } from 'node:http';
import { tmpdir } from 'node:os';
import { join, resolve } from 'node:path';
import { spawn, spawnSync } from 'node:child_process';
import test from 'node:test';

const root = resolve(import.meta.dirname, '..');
const target = 'x86_64-pc-windows-msvc';

// Build a release zip the way go/scripts/package-release.sh lays it out.
// node.exe stands in for mj.exe because the installer runs `mj.exe --version`
// before installing; bytes appended to a PE image are ignored, so each
// release's controller stays runnable and distinguishable.
function releaseZip(dir, tag) {
  const name = `brokk-mjolnir-${tag}-${target}`;
  const bundle = join(dir, tag, name);
  mkdirSync(bundle, { recursive: true });
  copyFileSync(process.execPath, join(bundle, 'mj.exe'));
  appendFileSync(join(bundle, 'mj.exe'), `release ${tag}`);
  for (const file of ['mj-voice-worker.exe', 'mj-worker.exe', 'mj-worker-x86_64-unknown-linux-musl', 'mj-worker-aarch64-unknown-linux-musl', 'README.md']) {
    writeFileSync(join(bundle, file), `${file} ${tag}`);
  }
  const zip = join(dir, `${name}.zip`);
  const tar = join(process.env.SystemRoot, 'System32', 'tar.exe');
  const result = spawnSync(tar, ['-a', '-c', '-f', zip, '-C', join(dir, tag), name], { encoding: 'utf8' });
  assert.equal(result.status, 0, result.stderr);
  const bytes = readFileSync(zip);
  return { name: `${name}.zip`, bytes, sum: `${createHash('sha256').update(bytes).digest('hex')}  ${name}.zip\n` };
}

async function serveReleases(releases) {
  const server = createServer((request, response) => {
    const tag = request.url.endsWith('/releases/latest') ? releases.latest : request.url.split('/releases/tags/')[1];
    if (tag && releases[tag]) {
      const { zip, sum } = releases[tag];
      const base = `http://127.0.0.1:${server.address().port}/download/${tag}`;
      response.setHeader('content-type', 'application/json');
      response.end(JSON.stringify({
        tag_name: tag,
        assets: [
          { name: zip.name, browser_download_url: `${base}/${zip.name}` },
          { name: `${zip.name}.sha256`, browser_download_url: `${base}/${zip.name}.sha256` },
        ],
      }));
      return;
    }
    const [, , downloadTag, file] = request.url.split('/');
    const release = releases[downloadTag];
    if (release && file === release.zip.name) return response.end(release.zip.bytes);
    if (release && file === `${release.zip.name}.sha256`) return response.end(release.sum);
    response.statusCode = 404;
    response.end();
  });
  await new Promise(done => server.listen(0, '127.0.0.1', done));
  return server;
}

const lockName = '.mj-self-update.lock';

// Asynchronous, so this process keeps serving the release while the installer runs.
function powershell(script, env, onOutput = () => {}) {
  const child = spawn('powershell.exe', ['-NoProfile', '-NonInteractive', '-ExecutionPolicy', 'Bypass', '-File', script], {
    env,
    stdio: ['ignore', 'pipe', 'pipe'],
  });
  let stdout = '';
  let stderr = '';
  child.stdout.on('data', chunk => { stdout += chunk; onOutput(stdout); });
  child.stderr.on('data', chunk => { stderr += chunk; });
  return new Promise((done, fail) => {
    child.once('error', fail);
    child.once('close', status => done({ status, stdout, stderr }));
  });
}

function install(server, installDir, version) {
  return powershell(join(root, 'install.ps1'), {
    ...process.env,
    MJOLNIR_GITHUB_API: `http://127.0.0.1:${server.address().port}`,
    MJOLNIR_INSTALL_DIR: installDir,
    MJOLNIR_VERSION: version ?? '',
    // Never touch the account's persistent Path from a test.
    MJOLNIR_NO_MODIFY_PATH: '1',
  });
}

test('the PowerShell installer installs, upgrades a running mj.exe, and refuses a bad checksum', {
  skip: process.platform !== 'win32' && 'the installer targets native Windows',
  timeout: 300_000,
}, async t => {
  const dir = mkdtempSync(join(tmpdir(), 'mj-install-ps1-'));
  t.after(() => rmSync(dir, { recursive: true, force: true }));
  const first = releaseZip(dir, 'v9.9.9');
  const second = releaseZip(dir, 'v9.9.10');
  const releases = {
    latest: 'v9.9.9',
    'v9.9.9': { zip: first, sum: first.sum },
    'v9.9.10': { zip: second, sum: second.sum },
    // The sidecar names a different archive's hash.
    'v9.9.11': { zip: second, sum: first.sum.replace(first.name, second.name) },
  };
  const server = await serveReleases(releases);
  t.after(() => server.close());
  const installDir = join(dir, 'Programs', 'Mjolnir', 'bin');
  const installed = file => readFileSync(join(installDir, file));
  const endsWith = (bytes, text) => bytes.subarray(bytes.length - text.length).toString() === text;

  const fresh = await install(server, installDir);
  assert.equal(fresh.status, 0, fresh.stdout + fresh.stderr);
  assert.deepEqual(readdirSync(installDir).sort(), [
    lockName, 'mj-voice-worker.exe', 'mj-worker-aarch64-unknown-linux-musl', 'mj-worker-x86_64-unknown-linux-musl', 'mj-worker.exe', 'mj.exe',
  ]);
  assert.ok(endsWith(installed('mj.exe'), 'release v9.9.9'));

  // Windows refuses to overwrite a running image; the installer must still
  // replace it, as it must whenever the daemon or a terminal is running.
  const running = spawn(join(installDir, 'mj.exe'), ['-e', 'setTimeout(() => {}, 120000)'], { stdio: 'ignore' });
  t.after(() => running.kill());
  await new Promise(done => running.once('spawn', done));
  const upgrade = await install(server, installDir, 'v9.9.10');
  assert.equal(upgrade.status, 0, upgrade.stdout + upgrade.stderr);
  assert.ok(endsWith(installed('mj.exe'), 'release v9.9.10'));
  const leftovers = readdirSync(installDir).filter(name => name.startsWith('.mj-') && name !== lockName);
  assert.deepEqual(leftovers.map(name => name.replace(/-[0-9a-f]{32}$/, '')), ['.mj-replaced-mj.exe']);

  const corrupt = await install(server, installDir, 'v9.9.11');
  assert.notEqual(corrupt.status, 0, corrupt.stdout);
  assert.match(corrupt.stderr + corrupt.stdout, /checksum mismatch/);
  assert.ok(endsWith(installed('mj.exe'), 'release v9.9.10'));

  // Once nothing runs the replaced image, the next install removes it.
  running.kill();
  await new Promise(done => running.once('exit', done));
  const repair = await install(server, installDir, 'v9.9.10');
  assert.equal(repair.status, 0, repair.stdout + repair.stderr);
  assert.ok(!readdirSync(installDir).some(name => name.startsWith('.mj-') && name !== lockName));
  assert.ok(existsSync(join(installDir, 'mj.exe')));
});

// An installation of "old" files. `run` replaces them with a release whose files
// read `text`, through the installer's own function. `hook` is PowerShell that
// runs first. It can hold files and wrap Move-MjFile, which makes each move.
function installation(t, { missing, readOnlyLock } = {}) {
  const dir = mkdtempSync(join(tmpdir(), 'mj-install-ps1-'));
  t.after(() => {
    // Windows can refuse to delete a read-only file.
    const lockFile = join(dir, 'bin', lockName);
    if (readOnlyLock && existsSync(lockFile)) chmodSync(lockFile, 0o666);
    rmSync(dir, { recursive: true, force: true });
  });
  const names = ['mj.exe', 'mj-voice-worker.exe', 'mj-worker.exe'];
  const bin = join(dir, 'bin');
  mkdirSync(bin);
  for (const name of names) if (name !== missing) writeFileSync(join(bin, name), 'old');
  if (readOnlyLock) {
    writeFileSync(join(bin, lockName), '');
    chmodSync(join(bin, lockName), 0o444);
  }
  function run(hook, { text = 'new', onOutput = () => {} } = {}) {
    const release = join(dir, text);
    mkdirSync(release);
    for (const name of names) writeFileSync(join(release, name), text);
    const script = join(dir, `${text}.ps1`);
    writeFileSync(script, `
$ErrorActionPreference = 'Stop'
. '${join(root, 'install.ps1')}' -FunctionsOnly
$bin = '${bin}'
$installedMj = Join-Path $bin 'mj.exe'
function Open-Unshared([string] $path) { [IO.File]::Open($path, 'Open', 'Read', 'None') }
${hook}
Install-MjBinaries (Get-ChildItem -LiteralPath '${release}') $bin
`);
    return powershell(script, process.env, onOutput);
  }
  // The updater's lock file stays in the directory.
  const files = () => Object.fromEntries(readdirSync(bin).filter(name => name !== lockName).map(name => [name, readFileSync(join(bin, name), 'utf8')]));
  return { dir, run, files };
}

const windowsOnly = { skip: process.platform !== 'win32' && 'the installer targets native Windows', timeout: 90_000 };
const allNew = { 'mj.exe': 'new', 'mj-voice-worker.exe': 'new', 'mj-worker.exe': 'new' };

test('the PowerShell installer waits for a program that briefly holds the installed mj.exe', windowsOnly, async t => {
  // The holder lets go once Windows has refused the first move.
  const f = installation(t);
  const { status, stdout, stderr } = await f.run(`
$held = Open-Unshared $installedMj
function Move-MjFile([string] $from, [string] $to) {
    try { [IO.File]::Move($from, $to) } catch { Write-Host 'refused'; $held.Dispose(); throw }
}`);
  assert.equal(status, 0, stdout + stderr);
  assert.match(stdout, /refused/);
  assert.deepEqual(f.files(), allNew);
});

test('the PowerShell installer keeps the old mj.exe in place while the new one is held', windowsOnly, async t => {
  // The new file is held during the first attempt. Each attempt starts by
  // moving mj.exe aside, and reports what is there at that point.
  const f = installation(t);
  const { status, stdout, stderr } = await f.run(`
$script:attempts = 0
function Move-MjFile([string] $from, [string] $to) {
    if ($from -eq $installedMj) {
        $script:attempts++
        Write-Host "attempt $script:attempts replaces $([IO.File]::ReadAllText($installedMj))"
        if ($script:attempts -eq 1) {
            $script:held = Open-Unshared (Get-ChildItem -LiteralPath $bin -Force | Where-Object { $_.Name.StartsWith('.mj-install-mj.exe-') }).FullName
        } else {
            $script:held.Dispose()
        }
    }
    [IO.File]::Move($from, $to)
}`);
  assert.equal(status, 0, stdout + stderr);
  assert.match(stdout, /attempt 1 replaces old\s+attempt 2 replaces old/);
  assert.deepEqual(f.files(), allNew);
});

// Hard-won: #2455: an install that failed part way left new workers beside the old mj.
test('the PowerShell installer puts the old files back when mj.exe stays held', windowsOnly, async t => {
  // This release adds mj-worker.exe, so putting the old files back removes it.
  const f = installation(t, { missing: 'mj-worker.exe' });
  const { status, stdout, stderr } = await f.run(`
$held = Open-Unshared $installedMj`);
  assert.notEqual(status, 0, stdout + stderr);
  // Windows PowerShell breaks long lines anywhere, words included.
  const printed = (stdout + stderr).replace(/\s+/g, '');
  assert.match(printed, /beingusedbyanotherprocess/);
  assert.doesNotMatch(printed, /couldnotrestore/);
  assert.deepEqual(f.files(), { 'mj.exe': 'old', 'mj-voice-worker.exe': 'old' });
});

// The installer may not write to a read-only lock file, as with one that another
// user created, and locks it all the same (#2526).
for (const readOnlyLock of [false, true]) test(`the PowerShell installer waits for another one in the same directory${readOnlyLock ? ' when the lock file is read-only' : ''}`, windowsOnly, async t => {
  const f = installation(t, { readOnlyLock });
  const go = join(f.dir, 'go');
  // The first installer stops between two moves until the second one waits.
  let second;
  const first = await f.run(`
$script:moves = 0
function Move-MjFile([string] $from, [string] $to) {
    if (++$script:moves -eq 3) {
        Write-Host 'between two moves'
        while (-not [IO.File]::Exists('${go}')) { Start-Sleep -Milliseconds 20 }
    }
    [IO.File]::Move($from, $to)
}`, {
    onOutput: printed => {
      if (second || !/between two moves/.test(printed)) return;
      second = f.run('', {
        text: 'newer',
        onOutput: waiting => { if (/waiting for another install or update/.test(waiting)) writeFileSync(go, ''); },
      }).then(result => {
        // Lets the first one end even when the second did not wait.
        if (!existsSync(go)) writeFileSync(go, 'the second did not wait');
        return result;
      });
    },
  });
  assert.equal(first.status, 0, first.stdout + first.stderr);
  const { status, stdout, stderr } = await second;
  assert.equal(status, 0, stdout + stderr);
  assert.equal(readFileSync(go, 'utf8'), '');
  assert.deepEqual(f.files(), { 'mj.exe': 'newer', 'mj-voice-worker.exe': 'newer', 'mj-worker.exe': 'newer' });
});
