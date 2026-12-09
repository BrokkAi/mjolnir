import { unified } from '@astrojs/markdown-remark';
import starlight from '@astrojs/starlight';
import { defineConfig } from 'astro/config';
import rehypeBasePathLinks from './rehype-base-path-links.mjs';

const site = process.env.PUBLIC_DOCS_SITE ?? 'https://mjolnir.slopcop.com/';
const productionBase = process.env.PUBLIC_DOCS_BASE ?? '/';
const isDev = process.argv.includes('dev');
const base = isDev ? '/' : productionBase;
const socialCardPath = [productionBase.replace(/^\/+|\/+$/g, ''), 'og.png']
  .filter(Boolean)
  .join('/');
const socialCardUrl = new URL(`/${socialCardPath}`, site).href;

export default defineConfig({
  site,
  base,
  markdown: {
    processor: unified({
      rehypePlugins: [[rehypeBasePathLinks, { base }]],
    }),
  },
  integrations: [
    starlight({
      title: 'Mjolnir',
      description: 'A terminal control plane for long-running ACP coding-agent sessions, with local, container, and remote targets.',
      head: [
        { tag: 'link', attrs: { rel: 'preconnect', href: 'https://fonts.googleapis.com' } },
        { tag: 'link', attrs: { rel: 'preconnect', href: 'https://fonts.gstatic.com', crossorigin: true } },
        {
          tag: 'link',
          attrs: {
            rel: 'stylesheet',
            href: 'https://fonts.googleapis.com/css2?family=JetBrains+Mono:wght@400;500;600;700;800&family=Rajdhani:wght@400;500;600;700&family=Staatliches&display=swap',
          },
        },
        { tag: 'meta', attrs: { property: 'og:type', content: 'website' } },
        { tag: 'meta', attrs: { property: 'og:image', content: socialCardUrl } },
        { tag: 'meta', attrs: { property: 'og:image:type', content: 'image/png' } },
        { tag: 'meta', attrs: { property: 'og:image:width', content: '1200' } },
        { tag: 'meta', attrs: { property: 'og:image:height', content: '630' } },
        {
          tag: 'meta',
          attrs: {
            property: 'og:image:alt',
            content: 'Mjolnir: a terminal control plane for Codex, Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH, and Antigravity sessions.',
          },
        },
        { tag: 'meta', attrs: { name: 'twitter:card', content: 'summary_large_image' } },
        { tag: 'meta', attrs: { name: 'twitter:image', content: socialCardUrl } },
        {
          tag: 'meta',
          attrs: {
            name: 'twitter:image:alt',
            content: 'Mjolnir: a terminal control plane for Codex, Claude Code, Kimi Code, Grok Build, Muse Code, OpenCode, DSH, and Antigravity sessions.',
          },
        },
      ],
      customCss: ['./src/styles/mjolnir.css'],
      components: {
        Header: './src/components/MjolnirHeader.astro',
        Hero: './src/components/MjolnirHero.astro',
      },
      favicon: '/favicon.svg',
      editLink: {
        baseUrl: 'https://github.com/BrokkAi/mjolnir/edit/master/docs/',
      },
      social: [
        {
          icon: 'github',
          label: 'GitHub',
          href: 'https://github.com/BrokkAi/mjolnir',
        },
      ],
      sidebar: [
        {
          label: 'Get started',
          items: [
            { label: 'What is Mjolnir?', slug: 'overview' },
            { label: 'Install Mjolnir', slug: 'install' },
            { label: 'Quickstart', slug: 'quickstart' },
            { label: 'Mjolnir vs T3 Code', slug: 'vs-t3code' },
            { label: 'Mjolnir vs Amp', slug: 'vs-ampcode' },
          ],
        },
        {
          label: 'Core concepts',
          items: [
            { label: 'Profiles and harnesses', slug: 'profiles' },
            { label: 'Workspaces and bundles', slug: 'workspaces-bundles' },
            { label: 'Targets', slug: 'targets' },
            { label: 'Session lifecycle', slug: 'sessions' },
          ],
        },
        {
          label: 'Operate',
          items: [
            { label: 'Terminal surface', slug: 'terminal-surface' },
            { label: 'Web UI', slug: 'web-viewer' },
            { label: 'Desktop app', slug: 'desktop' },
            { label: 'Notifications', slug: 'notifications' },
            { label: 'Usage and quota', slug: 'usage-and-quota' },
            { label: 'Code review', slug: 'turn-review' },
            { label: 'GitHub Watch', slug: 'github-watch' },
            { label: 'Daemon in a container', slug: 'daemon-container' },
            { label: 'Daemon over SSH', slug: 'daemon-ssh' },
            { label: 'Durability and recovery', slug: 'durability' },
          ],
        },
        {
          label: 'Targets',
          items: [
            { label: 'Container targets', slug: 'containers' },
            { label: 'Podman', slug: 'podman' },
            { label: 'Docker', slug: 'docker' },
            { label: 'Apple container', slug: 'apple-container' },
            { label: 'SSH and SSH Podman', slug: 'ssh' },
            { label: 'AWS EC2', slug: 'aws' },
            { label: 'Project environments', slug: 'project-environments' },
            { label: 'Custom images', slug: 'custom-images' },
          ],
        },
        {
          label: 'Configure',
          items: [
            { label: 'Configuration reference', slug: 'configuration' },
            { label: 'GitHub App credentials', slug: 'github-app' },
          ],
        },
        {
          label: 'Reference',
          items: [
            { label: 'CLI reference', slug: 'cli-reference' },
            { label: 'HTTP API reference', slug: 'api-reference' },
            { label: 'ACP agent', slug: 'acp-agent' },
            { label: 'Security boundaries', slug: 'security' },
            { label: 'Troubleshooting', slug: 'troubleshooting' },
          ],
        },
      ],
    }),
  ],
});
