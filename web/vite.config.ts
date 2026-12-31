// SPDX-License-Identifier: Apache-2.0
import { federation } from '@module-federation/vite';
import solid from '@solidjs/vite-plugin';
import { defineConfig } from 'vite';

// `pnpm dev` sends the API's requests to a running Starport.
const starport = process.env.STARPORT_URL ?? 'http://127.0.0.1:17500';
// Those for the catalogs go to a running Pylon, as Scope does it.
const pylon = process.env.STARPORT_PYLON_URL ?? 'http://127.0.0.1:18000';

export default defineConfig({
  plugins: [
    solid(),
    federation({
      name: 'starport',
      filename: 'remoteEntry.js',
      exposes: { './index': './src/index.tsx' },
      // Scope shares its copy of the components. Solid isn't shared: each
      // remote brings its own.
      shared: { '@voidable/ui': { singleton: true, import: false } },
      dts: false,
    }),
  ],
  server: { proxy: { '/api/catalog-sources': { target: pylon, changeOrigin: true }, '/api': { target: starport, changeOrigin: true } } },
  // The files are served under /ui/, and by Scope's proxy under another path.
  base: './',
  build: { target: 'esnext', outDir: 'dist', emptyOutDir: true },
});
