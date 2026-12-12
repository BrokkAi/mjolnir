// A checkout for the tests of scripts/install.sh and scripts/run.sh: the real
// scripts beside a stand-in for go/scripts/build.sh and a stand-in `go`, which
// record how they were called and write the files a build would.
//
// The stand-in build.sh keeps the real one's contract with its callers: it
// reads GOOS, GOARCH, MJ_GO_PACKAGES, MJ_GO_OUTPUT, MJ_GO_OPTIMIZE and
// MJ_BUILD_CHANNEL, names each executable after its command, and marks the
// output directory as a development build unless the channel is `release`.
import { chmodSync, copyFileSync, mkdtempSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import path from 'node:path';
import { spawn, spawnSync } from 'node:child_process';

// The stand-in `mj`. It refuses to run holding the build lock's descriptor,
// then records how it was started.
const MJ = `#!/bin/bash
set -eu
if { : >&9; } 2>/dev/null; then echo 'mj inherited the build lock' >&2; exit 44; fi
if [ -n "\${RAN_CLIENT:-}" ]; then
  {
    printf 'voice=%s\\n' "$(cat "\${MJ_VOICE_WORKER:-/dev/null}")"
    printf 'restart=%s\\n' "\${MJ_DEV_RESTART_STALE_DAEMON:-}"
    printf 'setting=%s\\n' "\${USER_SETTING:-}"
    printf 'directory=%s\\n' "$(cd "$(dirname "$0")" && pwd)"
    for argument in "$@"; do printf 'argument=%s\\n' "$argument"; done
  } > "$RAN_CLIENT"
fi
echo 'mj test'
`;

const BUILD = `#!/bin/bash
set -eu
key="\${GOOS:-host}/\${GOARCH:-host}"
printf '{"tool":"build.sh","target":"%s","packages":"%s","output":"%s","optimize":"%s","channel":"%s"}\\n' \\
  "$key" "$MJ_GO_PACKAGES" "$MJ_GO_OUTPUT" "\${MJ_GO_OPTIMIZE:-}" "\${MJ_BUILD_CHANNEL:-}" >> "$BUILD_LOG"
# A test holds a build open by keeping this file in place.
while [ -n "\${BLOCK_BUILD:-}" ] && [ -e "$BLOCK_BUILD" ]; do sleep 0.05; done
if [ "\${FAIL_BUILD:-}" = "$key" ]; then echo "$key-failed" >&2; exit 42; fi
mkdir -p "$MJ_GO_OUTPUT"
if [ "\${MJ_BUILD_CHANNEL:-}" != release ]; then mkdir -p "$MJ_GO_OUTPUT/.mj-development-build"; fi
for package in $MJ_GO_PACKAGES; do
  name=\${package##*/}
  if [ "$name" = mj ]; then
    cp "$(dirname "$0")/mj-stand-in" "$MJ_GO_OUTPUT/mj"
    chmod 755 "$MJ_GO_OUTPUT/mj"
  else
    # Go names a Windows executable with \`.exe\`.
    if [ "\${GOOS:-}" = windows ]; then name=$name.exe; fi
    echo "worker $key" > "$MJ_GO_OUTPUT/$name"
  fi
done
`;

// Only the dictation helper is built by calling Go directly.
const GO = `#!/bin/bash
set -eu
directory='' output=''
while [ $# -gt 0 ]; do
  case "$1" in
    -C) directory=$2; shift ;;
    -o) output=$2; shift ;;
  esac
  shift
done
printf '{"tool":"go","target":"%s/%s","module":"%s","output":"%s","cgo":"%s"}\\n' \\
  "\${GOOS:-host}" "\${GOARCH:-host}" "\${directory##*/}" "$output" "\${CGO_ENABLED:-}" >> "$BUILD_LOG"
if [ "\${FAIL_BUILD:-}" = voice ]; then echo voice-failed >&2; exit 42; fi
echo 'voice helper' > "$output"
`;

// fixture(os, arch) is a checkout on a machine `uname` reports as that.
// `run(script, args, env)` runs one of the two scripts to its end, and
// `start` runs it without waiting. `builds()` is what the stand-ins recorded.
export function fixture(os = 'Linux', arch = 'x86_64') {
  // The space checks that no path is split on its way through the scripts.
  const root = mkdtempSync(path.join(tmpdir(), 'mj source build '));
  const scripts = path.join(root, 'scripts');
  const bin = path.join(root, 'bin');
  mkdirSync(path.join(scripts, 'lib'), { recursive: true });
  mkdirSync(path.join(root, 'go/scripts'), { recursive: true });
  mkdirSync(path.join(root, 'go/voice-worker'));
  mkdirSync(bin);
  for (const name of ['run.sh', 'install.sh', 'lib/build.sh']) {
    copyFileSync(new URL(`../${name}`, import.meta.url), path.join(scripts, name));
    chmodSync(path.join(scripts, name), 0o755);
  }
  writeFileSync(path.join(root, 'go/scripts/build.sh'), BUILD, { mode: 0o755 });
  writeFileSync(path.join(root, 'go/scripts/mj-stand-in'), MJ, { mode: 0o755 });
  writeFileSync(path.join(bin, 'go'), GO, { mode: 0o755 });
  writeFileSync(path.join(bin, 'uname'),
    `#!/bin/bash\ncase "$1" in -s) echo ${os} ;; -m) echo ${arch} ;; esac\n`, { mode: 0o755 });

  const log = path.join(root, 'builds.jsonl');
  writeFileSync(log, '');
  const installRoot = path.join(root, 'install root');
  const home = path.join(root, 'home');
  const ranClient = path.join(root, 'client-ran');
  // The caller's own Go and Mjolnir settings must not reach the scripts.
  const base = Object.fromEntries(Object.entries(process.env).filter(([name]) =>
    !/^(GOOS|GOARCH|GOFLAGS|CGO_ENABLED|CARGO_HOME|CARGO_INSTALL_ROOT|INSTALL_DIR|MJOLNIR_INSTALL_DIR|MJ_.*)$/.test(name)));
  const environment = (extra) => ({
    ...base, PATH: `${bin}:${process.env.PATH}`, BUILD_LOG: log, MJOLNIR_INSTALL_DIR: path.join(installRoot, 'bin'),
    // scripts/install.sh removes an earlier install from Cargo's bin directory
    // and the release installer's record from HOME: never the developer's.
    HOME: home, CARGO_HOME: path.join(home, '.cargo'),
    RAN_CLIENT: ranClient, USER_SETTING: 'preserved', ...extra,
  });
  const command = (script) => path.join(scripts, `${script}.sh`);
  return {
    root, installRoot, ranClient, tools: bin,
    installed: (name) => path.join(installRoot, 'bin', name),
    earlier: (name) => path.join(home, '.cargo/bin', name),
    built: (name) => path.join(root, 'go/bin', name),
    run: (script, args = [], extra = {}) =>
      spawnSync('/bin/bash', [command(script), ...args], { encoding: 'utf8', env: environment(extra) }),
    start: (script, args = [], extra = {}) => {
      const child = spawn('/bin/bash', [command(script), ...args], { env: environment(extra) });
      const result = { stderr: '', status: null };
      child.stderr.on('data', chunk => { result.stderr += chunk; });
      result.finished = new Promise(resolve => child.on('close', status => { result.status = status; resolve(result); }));
      return result;
    },
    builds: () => readFileSync(log, 'utf8').split('\n').filter(Boolean).map(line => JSON.parse(line)),
  };
}

// until(condition) waits for a condition another process brings about.
export async function until(condition, what) {
  for (let attempt = 0; attempt < 400; attempt += 1) {
    if (condition()) return;
    await new Promise(resolve => setTimeout(resolve, 25));
  }
  throw new Error(`timed out waiting for ${what}`);
}
