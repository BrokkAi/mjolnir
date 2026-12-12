import { unified } from '@astrojs/markdown-remark';
import starlight from '@astrojs/starlight';
import { defineConfig } from 'astro/config';
import rehypeBasePathLinks from './rehype-base-path-links.mjs';
import { englishPageHashes, translationLocales } from './scripts/translations.mjs';

const site = process.env.PUBLIC_DOCS_SITE ?? 'https://mjolnir.slopcop.com/';
const productionBase = process.env.PUBLIC_DOCS_BASE ?? '/';
const isDev = process.argv.includes('dev');
const base = isDev ? '/' : productionBase;
const socialCardPath = [productionBase.replace(/^\/+|\/+$/g, ''), 'og.png']
  .filter(Boolean)
  .join('/');
const socialCardUrl = new URL(`/${socialCardPath}`, site).href;

/** Sidebar label translations, in the order of `translationLocales`. */
function tr(...labels) {
  if (labels.length !== translationLocales.length) {
    throw new Error(`Expected ${translationLocales.length} translations, got ${labels.length}: ${labels.join(' | ')}`);
  }
  return Object.fromEntries(translationLocales.map(({ lang }, index) => [lang, labels[index]]));
}

export default defineConfig({
  site,
  base,
  vite: {
    // src/routeData.ts compares a translated page's sourceHash with these to mark it stale.
    define: { __MJOLNIR_ENGLISH_PAGE_HASHES__: JSON.stringify(englishPageHashes()) },
  },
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
        { tag: 'meta', attrs: { name: 'twitter:card', content: 'summary_large_image' } },
        { tag: 'meta', attrs: { name: 'twitter:image', content: socialCardUrl } },
        // src/routeData.ts adds og:image:alt and twitter:image:alt in the page's language.
      ],
      customCss: ['./src/styles/mjolnir.css'],
      components: {
        Header: './src/components/MjolnirHeader.astro',
        Hero: './src/components/MjolnirHero.astro',
      },
      // English stays at the root, so no English URL changes; see scripts/translations.mjs.
      locales: {
        root: { label: 'English', lang: 'en' },
        ...Object.fromEntries(translationLocales.map(({ locale, lang, label }) => [locale, { label, lang }])),
      },
      routeMiddleware: './src/routeData.ts',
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
      // Each label is translated in the order of translationLocales: French, Spanish, Brazilian
      // Portuguese. A label that is a name (Podman, GitHub Watch) has none and shows as is.
      sidebar: [
        {
          label: 'Get started',
          translations: tr('Premiers pas', 'Primeros pasos', 'Primeiros passos'),
          items: [
            { label: 'What is Mjolnir?', translations: tr("Qu'est-ce que Mjolnir ?", '¿Qué es Mjolnir?', 'O que é o Mjolnir?'), slug: 'overview' },
            { label: 'Install Mjolnir', translations: tr('Installer Mjolnir', 'Instalar Mjolnir', 'Instalar o Mjolnir'), slug: 'install' },
            { label: 'Quickstart', translations: tr('Démarrage rapide', 'Inicio rápido', 'Início rápido'), slug: 'quickstart' },
            { label: 'Mjolnir vs T3 Code', translations: tr('Mjolnir face à T3 Code', 'Mjolnir frente a T3 Code', 'Mjolnir comparado ao T3 Code'), slug: 'vs-t3code' },
            { label: 'Mjolnir vs Amp', translations: tr('Mjolnir face à Amp', 'Mjolnir frente a Amp', 'Mjolnir comparado ao Amp'), slug: 'vs-ampcode' },
          ],
        },
        {
          label: 'Core concepts',
          translations: tr('Concepts clés', 'Conceptos clave', 'Conceitos principais'),
          items: [
            { label: 'Profiles and harnesses', translations: tr('Profils et harness', 'Perfiles y harness', 'Perfis e harness'), slug: 'profiles' },
            { label: 'Workspaces and bundles', translations: tr('Espaces de travail et bundles', 'Espacios de trabajo y bundles', 'Espaços de trabalho e bundles'), slug: 'workspaces-bundles' },
            { label: 'Targets', translations: tr('Cibles', 'Destinos', 'Destinos'), slug: 'targets' },
            { label: 'Session lifecycle', translations: tr('Cycle de vie des sessions', 'Ciclo de vida de las sesiones', 'Ciclo de vida das sessões'), slug: 'sessions' },
          ],
        },
        {
          label: 'Operate',
          translations: tr('Exploitation', 'Operación', 'Operação'),
          items: [
            { label: 'Terminal surface', translations: tr('Interface du terminal', 'Interfaz del terminal', 'Interface do terminal'), slug: 'terminal-surface' },
            { label: 'Web UI', translations: tr('Interface web', 'Interfaz web', 'Interface web'), slug: 'web-viewer' },
            { label: 'Desktop app', translations: tr('Application de bureau', 'Aplicación de escritorio', 'Aplicativo para desktop'), slug: 'desktop' },
            { label: 'Notifications', translations: tr('Notifications', 'Notificaciones', 'Notificações'), slug: 'notifications' },
            { label: 'Usage and quota', translations: tr('Utilisation et quota', 'Uso y cuota', 'Uso e cota'), slug: 'usage-and-quota' },
            { label: 'Code review', translations: tr('Relecture de code', 'Revisión de código', 'Revisão de código'), slug: 'turn-review' },
            { label: 'GitHub Watch', slug: 'github-watch' },
            { label: 'Daemon in a container', translations: tr('Démon dans un conteneur', 'Daemon en un contenedor', 'Daemon em um contêiner'), slug: 'daemon-container' },
            { label: 'Daemon over SSH', translations: tr('Démon via SSH', 'Daemon por SSH', 'Daemon via SSH'), slug: 'daemon-ssh' },
            { label: 'Durability and recovery', translations: tr('Durabilité et récupération', 'Durabilidad y recuperación', 'Durabilidade e recuperação'), slug: 'durability' },
          ],
        },
        {
          label: 'Targets',
          translations: tr('Cibles', 'Destinos', 'Destinos'),
          items: [
            { label: 'Container targets', translations: tr('Cibles conteneur', 'Destinos de contenedor', 'Destinos de contêiner'), slug: 'containers' },
            { label: 'Podman', slug: 'podman' },
            { label: 'Docker', slug: 'docker' },
            { label: 'Apple container', slug: 'apple-container' },
            { label: 'SSH and SSH Podman', translations: tr('SSH et SSH Podman', 'SSH y SSH Podman', 'SSH e SSH Podman'), slug: 'ssh' },
            { label: 'AWS EC2', slug: 'aws' },
            { label: 'Project environments', translations: tr('Environnements de projet', 'Entornos de proyecto', 'Ambientes de projeto'), slug: 'project-environments' },
            { label: 'Custom images', translations: tr('Images personnalisées', 'Imágenes personalizadas', 'Imagens personalizadas'), slug: 'custom-images' },
          ],
        },
        {
          label: 'Configure',
          translations: tr('Configuration', 'Configuración', 'Configuração'),
          items: [
            { label: 'Configuration reference', translations: tr('Référence de configuration', 'Referencia de configuración', 'Referência de configuração'), slug: 'configuration' },
            { label: 'GitHub App credentials', translations: tr('Identifiants de la GitHub App', 'Credenciales de la GitHub App', 'Credenciais do GitHub App'), slug: 'github-app' },
          ],
        },
        {
          label: 'Reference',
          translations: tr('Référence', 'Referencia', 'Referência'),
          items: [
            { label: 'CLI reference', translations: tr('Référence de la CLI', 'Referencia de la CLI', 'Referência da CLI'), slug: 'cli-reference' },
            { label: 'HTTP API reference', translations: tr("Référence de l'API HTTP", 'Referencia de la API HTTP', 'Referência da API HTTP'), slug: 'api-reference' },
            { label: 'ACP agent', translations: tr('Agent ACP', 'Agente ACP', 'Agente ACP'), slug: 'acp-agent' },
            { label: 'Security boundaries', translations: tr('Limites de sécurité', 'Límites de seguridad', 'Limites de segurança'), slug: 'security' },
            { label: 'Error reporting', translations: tr("Rapports d'erreurs", 'Informes de errores', 'Relatórios de erros'), slug: 'telemetry' },
            { label: 'Troubleshooting', translations: tr('Dépannage', 'Solución de problemas', 'Solução de problemas'), slug: 'troubleshooting' },
          ],
        },
      ],
    }),
  ],
});
