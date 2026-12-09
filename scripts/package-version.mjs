#!/usr/bin/env node
// The version of Mjolnir a checkout builds. Its one owner is the constant
// `PackageVersion` in go/internal/core/worker_build.go, which
// scripts/bump-version.sh rewrites; every script and workflow that needs the
// version reads it here.
//
// Usage: package-version.mjs [REPOSITORY_ROOT]
// Prints the version. REPOSITORY_ROOT defaults to the checkout this script is
// in; release.yml passes the released tag's checkout, which may be older than
// the workflow that reads it.

import { readFileSync } from 'node:fs';
import { join, resolve } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

export const VERSION_FILE = 'go/internal/core/worker_build.go';

// Workflows run this with whichever Node their runner image carries, so it
// uses nothing newer than ES modules.
export function packageVersion(root = fileURLToPath(new URL('..', import.meta.url))) {
  const file = join(root, VERSION_FILE);
  const declarations = [...readFileSync(file, 'utf8').matchAll(/^const PackageVersion = "([^"]*)"$/gm)];
  if (declarations.length !== 1) {
    throw new Error(`${file} must declare const PackageVersion exactly once`);
  }
  const version = declarations[0][1];
  if (!/^\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/.test(version)) {
    throw new Error(`${file} declares PackageVersion "${version}", which is not a release version`);
  }
  return version;
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  process.stdout.write(`${packageVersion(process.argv[2] ? resolve(process.argv[2]) : undefined)}\n`);
}
