import { fileURLToPath } from 'node:url';
import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';
import { defineConfig } from 'vite';

// The renderer of the desktop client. It shares the web viewer's data layer
// and feature components by importing them from ../web/src through the same
// `@/` alias the viewer uses, so one implementation talks to the daemon.
//
// In the packaged app the Electron main process serves this bundle and
// forwards /api and /auth to the daemon, holding the viewer session itself.
// `npm run dev` forwards the same paths to MJ_API_URL (the address `mj
// api-info` prints, without /api/v1), so the renderer can be developed in an
// ordinary browser; there the browser signs in with the viewer code.
const apiUrl = process.env.MJ_API_URL;
const forward = apiUrl ? { target: apiUrl, changeOrigin: true } : undefined;

// Packages the shared web sources import. Their files live outside this
// package, so resolution has to be pinned here or they would look for a
// second copy (and a second React) under web/node_modules.
const shared = ['react', 'react-dom', 'zustand', 'lucide-react', 'react-markdown', 'rehype-sanitize', 'remark-gfm', '@xterm/addon-fit', '@xterm/xterm'];

export default defineConfig({
  plugins: [react(), tailwindcss()],
  resolve: {
    alias: { '@': fileURLToPath(new URL('../web/src', import.meta.url)) },
    dedupe: shared,
  },
  server: {
    fs: { allow: ['..'] },
    proxy: forward ? { '/api': forward, '/auth': forward } : undefined,
  },
  preview: { proxy: forward ? { '/api': forward, '/auth': forward } : undefined },
  build: {
    outDir: 'dist',
    target: 'es2022',
    assetsInlineLimit: 0,
    // Two documents: the window, and the terminal frame it embeds (see
    // src/terminal/main.ts for why that is a document of its own).
    rollupOptions: {
      input: {
        main: fileURLToPath(new URL('index.html', import.meta.url)),
        terminal: fileURLToPath(new URL('terminal.html', import.meta.url)),
        loginTerminal: fileURLToPath(new URL('login-terminal.html', import.meta.url)),
      },
    },
  },
});
