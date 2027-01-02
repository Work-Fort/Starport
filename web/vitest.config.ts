// SPDX-License-Identifier: Apache-2.0
import solid from '@solidjs/vite-plugin';
import { defineConfig } from 'vitest/config';

export default defineConfig({
  plugins: [solid()],
  test: { environment: 'jsdom', setupFiles: ['./test/storage-guard.ts'], include: ['test/**/*.test.{ts,tsx}'] },
});
