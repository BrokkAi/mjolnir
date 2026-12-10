import { readFileSync, writeFileSync } from 'node:fs';
import { join } from 'node:path';
import { fileURLToPath, pathToFileURL } from 'node:url';

const docsRoot = fileURLToPath(new URL('..', import.meta.url));
const guides = [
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
    description: 'Create, list, and destroy persistent EC2 Podman hosts for Mjolnir sessions with mj ec2.',
  },
];

/**
 * The pages this script writes into src/content/docs/, rendered in memory. Each entry has the
 * page's file name (`target`), the absolute path of its source (`sourcePath`) and the full page
 * text (`text`). scripts/translations.mjs hashes `text`, so a translation of a generated page goes
 * stale when its source changes.
 */
export function generatedPages() {
  return guides.map((guide) => {
    const sourcePath = join(docsRoot, guide.source);
    const heading = `# ${guide.title}`;
    const source = readFileSync(sourcePath, 'utf8');
    if (!source.startsWith(`${heading}\n`)) {
      throw new Error(`${sourcePath} does not start with the expected heading ${JSON.stringify(heading)}.`);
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
    return { target: guide.target, sourcePath, text: frontmatter + body };
  });
}

if (process.argv[1] && import.meta.url === pathToFileURL(process.argv[1]).href) {
  let pages;
  try {
    pages = generatedPages();
  } catch (error) {
    console.error(error.message);
    process.exit(1);
  }
  for (const page of pages) {
    const targetPath = join(docsRoot, 'src', 'content', 'docs', page.target);
    writeFileSync(targetPath, page.text);
    console.log(`Synced ${page.sourcePath} -> ${targetPath}`);
  }
}
