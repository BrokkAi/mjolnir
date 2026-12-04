#!/usr/bin/env node
import { createHash } from 'node:crypto';
import { lstatSync, readFileSync, readdirSync, writeFileSync } from 'node:fs';
import { join, relative, sep } from 'node:path';

const options = new Map();
for (let index = 2; index < process.argv.length; index += 2) {
  const name = process.argv[index];
  const value = process.argv[index + 1];
  if (!name?.startsWith('--') || value === undefined) {
    throw new Error('usage: write-release-manifest.mjs --directory DIR --tag TAG --commit SHA --target TRIPLE');
  }
  options.set(name.slice(2), value);
}

const directory = options.get('directory');
const tag = options.get('tag');
const commit = options.get('commit');
const target = options.get('target');
if (!directory || !tag || !commit || !target) {
  throw new Error('usage: write-release-manifest.mjs --directory DIR --tag TAG --commit SHA --target TRIPLE');
}
if (!/^v\d+\.\d+\.\d+(?:-[0-9A-Za-z.-]+)?$/.test(tag)) {
  throw new Error(`invalid release tag: ${tag}`);
}
if (!/^[0-9a-f]{40}$/.test(commit)) {
  throw new Error(`release commit must be a full Git SHA: ${commit}`);
}

const files = [];
const walk = (path) => {
  for (const entry of readdirSync(path, { withFileTypes: true })) {
    const absolute = join(path, entry.name);
    const relativePath = relative(directory, absolute).split(sep).join('/');
    if (entry.isDirectory()) {
      walk(absolute);
      continue;
    }
    if (relativePath === 'release-manifest.json') continue;
    const stat = lstatSync(absolute);
    if (!stat.isFile()) {
      throw new Error(`release payload is not a regular file: ${relativePath}`);
    }
    files.push({
      path: relativePath,
      sha256: createHash('sha256').update(readFileSync(absolute)).digest('hex'),
      mode: (stat.mode & 0o777).toString(8).padStart(4, '0'),
    });
  }
};

walk(directory);
files.sort((left, right) => left.path.localeCompare(right.path));
const manifest = {
  schema: 1,
  tag,
  version: tag.slice(1),
  commit,
  target,
  files,
};
writeFileSync(join(directory, 'release-manifest.json'), `${JSON.stringify(manifest, null, 2)}\n`);
