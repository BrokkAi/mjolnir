#!/usr/bin/env node
// Decides which parts of a release a release.yml run produces and which it
// takes from an earlier run of the same tag. A normal release starts with
// nothing. A backfill starts with the artifacts the tag's last release run
// left behind, so a tag that failed anywhere, or never built at all, is
// completed by producing only what is missing.

import { pathToFileURL } from 'node:url';

export const TARGETS = [
  'x86_64-unknown-linux-gnu',
  'aarch64-unknown-linux-gnu',
  'x86_64-apple-darwin',
  'aarch64-apple-darwin',
  'x86_64-pc-windows-msvc',
];
const LINUX_WORKERS = ['mj-worker-x86_64-unknown-linux-musl', 'mj-worker-aarch64-unknown-linux-musl'];
const ALL_WORKERS = [...LINUX_WORKERS, 'mj-worker-x86_64-apple-darwin', 'mj-worker-aarch64-apple-darwin'];

// Each build job, or build-macos matrix leg, and the artifacts it uploads.
export const BUILDS = {
  'worker-x86_64-unknown-linux-musl': ['mj-worker-x86_64-unknown-linux-musl'],
  'worker-aarch64-unknown-linux-musl': ['mj-worker-aarch64-unknown-linux-musl'],
  'linux-x86_64-unknown-linux-gnu': ['native-x86_64-unknown-linux-gnu'],
  'linux-aarch64-unknown-linux-gnu': ['native-aarch64-unknown-linux-gnu'],
  'macos-x86_64-apple-darwin': ['native-x86_64-apple-darwin', 'mj-worker-x86_64-apple-darwin'],
  'macos-aarch64-apple-darwin': ['native-aarch64-apple-darwin', 'mj-worker-aarch64-apple-darwin'],
  'windows-x86_64-pc-windows-msvc': ['native-x86_64-pc-windows-msvc'],
};

export const planRelease = ({ available, releasePublished, freshNotices = false, preflight = false }) => {
  const have = new Set(available);
  const plan = { import: [], build: [], macos: [], notices: false, package: [], publishRelease: !preflight && !releasePublished };
  // A published release already carries its archives; npm reads them from it.
  if (releasePublished) return plan;

  const needed = new Set();
  for (const target of TARGETS) {
    const archive = `archive-${target}`;
    if (have.has(archive)) {
      plan.import.push(archive);
      continue;
    }
    plan.package.push(target);
    needed.add(`native-${target}`);
    // A Windows controller drives Linux containers and SSH hosts only.
    for (const worker of target.endsWith('-windows-msvc') ? LINUX_WORKERS : ALL_WORKERS) needed.add(worker);
  }
  if (plan.package.length > 0) {
    if (have.has('release-notices') && !freshNotices) plan.import.push('release-notices');
    else plan.notices = true;
  }
  for (const [build, outputs] of Object.entries(BUILDS)) {
    if (!outputs.some(output => needed.has(output))) continue;
    // A build uploads every output under its fixed name, so an output is
    // taken from the earlier run only when the build is not run again.
    if (outputs.every(output => have.has(output))) {
      plan.import.push(...outputs.filter(output => needed.has(output)));
    } else {
      plan.build.push(build);
    }
  }
  plan.macos = plan.build.filter(build => build.startsWith('macos-')).map(build => build.slice('macos-'.length));
  return plan;
}

// Usage: plan-release.mjs SOURCES_JSON RELEASE_PUBLISHED FRESH_NOTICES [PREFLIGHT]
// SOURCES_JSON maps each available artifact name to the run that has it.
// Prints GitHub step outputs; import lists {artifact, run} matrix entries.
if (import.meta.url === pathToFileURL(process.argv[1]).href) {
  const [sources, releasePublished, freshNotices, preflight = 'false'] = process.argv.slice(2);
  if (!sources || ![releasePublished, freshNotices, preflight].every(flag => ['true', 'false'].includes(flag))) {
    throw new Error('usage: plan-release.mjs SOURCES_JSON true|false true|false [true|false]');
  }
  const runs = JSON.parse(sources);
  const plan = planRelease({
    available: Object.keys(runs),
    releasePublished: releasePublished === 'true',
    freshNotices: freshNotices === 'true',
    preflight: preflight === 'true',
  });
  process.stdout.write(
    [
      `import=${JSON.stringify(plan.import.map(artifact => ({ artifact, run: runs[artifact] })))}`,
      `build=${JSON.stringify(plan.build)}`,
      `macos=${JSON.stringify(plan.macos)}`,
      `notices=${plan.notices}`,
      `package=${JSON.stringify(plan.package)}`,
      `publish_release=${plan.publishRelease}`,
    ].join('\n') + '\n',
  );
}
