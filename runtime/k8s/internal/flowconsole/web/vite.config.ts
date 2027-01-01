import react from '@vitejs/plugin-react';
import { defineConfig } from 'vitest/config';

export default defineConfig({
  base: './',
  plugins: [react()],
  build: {
    outDir: '../ui/pf',
    emptyOutDir: true,
    sourcemap: false,
    target: 'es2022',
    rollupOptions: {
      output: {
        // Fixed prefixes: go:embed ui/* silently drops files whose names
        // start with '_' or '.', and a content hash can begin with '_'.
        entryFileNames: 'assets/app-[hash].js',
        chunkFileNames: 'assets/chunk-[hash].js',
        assetFileNames: 'assets/asset-[hash][extname]'
      }
    }
  },
  test: {
    // PatternFly's CommonJS build requires its CSS; let Vite transform it so
    // tests render the real components.
    server: { deps: { inline: [/@patternfly\//] } },
    alias: [{ find: /^@patternfly\/(react-core|react-icons|react-table)$/, replacement: '@patternfly/$1/dist/esm/index.js' }]
  },
  server: {
    port: 5173,
    proxy: {
      '/api': 'http://127.0.0.1:8091',
      '/events': 'http://127.0.0.1:8091'
    }
  }
});
