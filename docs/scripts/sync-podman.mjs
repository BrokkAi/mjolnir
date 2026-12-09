import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath } from 'node:url';

const docsRoot = fileURLToPath(new URL('..', import.meta.url));
for (const guide of [
  {
    source: '../go/internal/core/assets/skills/mj/references/configuration.md',
    target: 'configuration.md',
    title: 'Configuration reference',
    description: 'Complete reference for Mjolnir config.toml, including profiles, secrets, bundles, machines, runtimes, review, viewer, paths, and environment overrides.',
  },
  {
    source: '../go/internal/targets/data/docs/PODMAN.md',
    target: 'podman.md',
    title: 'Podman for Mjolnir',
    description: 'Rootless Podman installation, verification postconditions, and remediation for Mjolnir container targets.',
  },
  {
    source: '../go/internal/targets/data/docs/DOCKER.md',
    target: 'docker.md',
    title: 'Docker for Mjolnir',
    description: 'Docker setup, OverlayFS attachments, lifecycle, and verification for Mjolnir container targets.',
  },
  {
    source: 'SSH.md',
    target: 'ssh.md',
    title: 'SSH machines: bare and container runtimes',
    description: 'Configure and verify SSH machines and the bare and container runtimes that run on them.',
  },
  {
    source: 'AWS.md',
    target: 'aws.md',
    title: 'AWS EC2 machines',
    description: 'Prepare an EC2 launch template and configure disposable Mjolnir session instances.',
  },
]) {
  const sourcePath = join(docsRoot, guide.source);
  const targetPath = join(docsRoot, 'src', 'content', 'docs', guide.target);
  const heading = `# ${guide.title}`;
  const source = readFileSync(sourcePath, 'utf8');
  if (!source.startsWith(`${heading}\n`)) {
    console.error(`${sourcePath} does not start with the expected heading ${JSON.stringify(heading)}.`);
    process.exit(1);
  }
  const body = source
    .slice(heading.length)
    .replace(/^\s*\n/, '')
    .replaceAll('](PODMAN.md)', '](/podman/)')
    .replaceAll('](DOCKER.md)', '](/docker/)')
    .replaceAll('](SSH.md)', '](/ssh/)')
    .replaceAll('](AWS.md)', '](/aws/)');
  const frontmatter = [
    '---',
    `title: ${JSON.stringify(guide.title)}`,
    `description: ${JSON.stringify(guide.description)}`,
    `editUrl: ${JSON.stringify(new URL(guide.source, 'https://github.com/BrokkAi/mjolnir/edit/master/docs/').href)}`,
    '---',
    '',
    '',
  ].join('\n');
  writeFileSync(targetPath, frontmatter + body);
  console.log(`Synced ${sourcePath} -> ${targetPath}`);
}
