#!/usr/bin/env node
// Decides which parts of a release a release.yml run produces and which it
// takes from an earlier run of the same tag, and names the files a release
// publishes. A normal release starts with nothing. A backfill starts with the
// artifacts the tag's earlier release runs left behind, so a tag whose run
// failed after packaging is completed by producing only what is missing.

import { pathToFileURL } from 'node:url';

export const TARGETS = [
  'x86_64-unknown-linux-gnu',
  'aarch64-unknown-linux-gnu',
  'x86_64-apple-darwin',
  'aarch64-apple-darwin',
  'x86_64-pc-windows-msvc',
];

// Each build (a job of release.yml: build-linux, build-windows and macos) and
// the artifacts it uploads. A job runs go/scripts/package-release.sh on one
// runner, which packages every target of that runner's operating system.
export const BUILDS = {
  linux: ['archive-x86_64-unknown-linux-gnu', 'archive-aarch64-unknown-linux-gnu'],
  macos: ['archive-x86_64-apple-darwin', 'archive-aarch64-apple-darwin'],
  windows: ['archive-x86_64-pc-windows-msvc'],
};

// Go installs of 3.1.0 look for their update under these names only, so a
// release carries a copy of each Linux archive under them until a later
// release drops them (.agents/plans/go-only-releases.md, Decision Log).
const TRANSITIONAL_LINUX_NAMES = {
  'x86_64-unknown-linux-gnu': 'linux-amd64',
  'aarch64-unknown-linux-gnu': 'linux-arm64',
};

// The files the artifact archive-<target> holds, which are the files the
// release publishes for that target.
export const archiveFiles = (target, tag) => {
  const archives = [`brokk-mjolnir-${tag}-${target}.${target.endsWith('-windows-msvc') ? 'zip' : 'tar.gz'}`];
  const transitional = TRANSITIONAL_LINUX_NAMES[target];
  if (transitional) archives.push(`brokk-mjolnir-go-${tag}-${transitional}.tar.gz`);
  return archives.flatMap(archive => [archive, `${archive}.sha256`]);
};

// Every asset of a published release, apart from the desktop installers the
// release job attaches beside them when desktop packaging produced any.
export const releaseAssets = tag => ['daemon-image.txt', ...TARGETS.flatMap(target => archiveFiles(target, tag))];

export const planRelease = ({ available, releasePublished, preflight = false }) => {
  const have = new Set(available);
  const plan = { import: [], build: [], notices: false, gate: false, publishRelease: !preflight && !releasePublished };
  // A published release already carries its archives; npm reads them from it.
  if (releasePublished) return plan;

  for (const [build, outputs] of Object.entries(BUILDS)) {
    // A build uploads every output under its fixed name, so an output is
    // taken from the earlier run only when the build is not run again.
    if (outputs.every(output => have.has(output))) plan.import.push(...outputs);
    else plan.build.push(build);
  }
  if (plan.build.length > 0) {
    if (have.has('release-notices')) plan.import.push('release-notices');
    else plan.notices = true;
  }
  // Archives that are published, or that a preflight says could be, first
  // move an install of the last Rust release to themselves.
  plan.gate = true;
  return plan;
}

// Usage: plan-release.mjs SOURCES_JSON RELEASE_PUBLISHED [PREFLIGHT]
// SOURCES_JSON maps each available artifact name to the run that has it.
// Prints GitHub step outputs; import lists {artifact, run} matrix entries.
if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  const [sources, releasePublished, preflight = 'false'] = process.argv.slice(2);
  if (!sources || ![releasePublished, preflight].every(flag => ['true', 'false'].includes(flag))) {
    throw new Error('usage: plan-release.mjs SOURCES_JSON true|false [true|false]');
  }
  const runs = JSON.parse(sources);
  const plan = planRelease({
    available: Object.keys(runs),
    releasePublished: releasePublished === 'true',
    preflight: preflight === 'true',
  });
  process.stdout.write(
    [
      `import=${JSON.stringify(plan.import.map(artifact => ({ artifact, run: runs[artifact] })))}`,
      `build=${JSON.stringify(plan.build)}`,
      `notices=${plan.notices}`,
      `gate=${plan.gate}`,
      `publish_release=${plan.publishRelease}`,
    ].join('\n') + '\n',
  );
}
