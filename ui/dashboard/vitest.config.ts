import path from 'path';
import { fileURLToPath } from 'url';
import { mergeConfig } from 'vite';
import { defineConfig } from 'vitest/config';
import viteConfig from './vite.config';

const __dirname = path.dirname(fileURLToPath(import.meta.url));

// Istanbul LCOV uses path.relative(projectRoot, file); repo root => SF: lines match Codecov/git.
const repoRoot = path.resolve(__dirname, '../..');

export default mergeConfig(
  viteConfig,
  defineConfig({
    test: {
      environment: 'jsdom',
      // Node 25+ ships a global localStorage that shadows jsdom's and is unusable without
      // --localstorage-file; disable it so jsdom's Web Storage is used.
      execArgv: ['--no-experimental-webstorage'],
      // JUnit output is uploaded to Codecov Test Analytics by CI (gitignored). Setting reporters
      // turns off Vitest's implicit github-actions reporter, so add it back for failure annotations.
      reporters: [
        'default',
        'junit',
        ...(process.env.GITHUB_ACTIONS === 'true' ? ['github-actions'] : []),
      ],
      outputFile: { junit: './junit.xml' },
      include: ['test/**/*.test.{ts,tsx}'],
      server: {
        deps: {
          inline: [/react-icons/],
        },
      },
      coverage: {
        provider: 'v8',
        // Sibling packages live outside vitest root; default allowExternal:false drops them from LCOV.
        allowExternal: true,
        reporter: ['text', ['lcov', { projectRoot: repoRoot }]],
        reportsDirectory: './coverage',
        // Globs match absolute paths; picomatch uses contains:true, so `ui/...` need not be anchored.
        include: [
          'ui/dashboard/src/**/*.{ts,tsx}',
          'ui/shared/src/**/*.{ts,tsx}',
          'ui/components-lib/src/**/*.{ts,tsx}',
        ],
        exclude: ['**/node_modules/**', '**/*.d.ts', '**/vitest.config.ts'],
      },
    },
  }),
);
