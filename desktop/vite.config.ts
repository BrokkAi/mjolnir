import react from '@vitejs/plugin-react';
import tailwindcss from '@tailwindcss/vite';
import { defineConfig } from 'vite';

// Milestone 0 of .agents/plans/desktop-client.md: a product mock that runs in
// a browser on fixture data. It talks to no daemon and is not shipped.
export default defineConfig({
  plugins: [react(), tailwindcss()],
  build: { outDir: 'dist', target: 'es2022' },
});
