import js from '@eslint/js'
import globals from 'globals'
import sonarjs from 'eslint-plugin-sonarjs'
import tseslint from 'typescript-eslint'
import { defineConfig, globalIgnores } from 'eslint/config'

const DEFAULT_COGNITIVE_COMPLEXITY = 15
const TEST_COGNITIVE_COMPLEXITY = 25
const DEFAULT_CYCLOMATIC_COMPLEXITY = 15
const TEST_CYCLOMATIC_COMPLEXITY = 25
const MAX_NESTING_DEPTH = 4
const TEST_MAX_NESTING_DEPTH = 5
const MAX_FUNCTION_PARAMS = 5
const MAX_FUNCTION_LINES = 150
const MAX_TEST_FUNCTION_LINES = 350

export default defineConfig([
  globalIgnores([
    '**/.tmp/**',
    '.wrangler',
    'dist',
    'coverage',
    'src/admin/console-dist',
  ]),
  {
    files: ['**/*.{js,mjs}'],
    extends: [
      js.configs.recommended,
      sonarjs.configs.recommended,
    ],
    languageOptions: {
      ecmaVersion: 2023,
      globals: globals.node,
    },
    rules: {
      'complexity': ['error', DEFAULT_CYCLOMATIC_COMPLEXITY],
      'max-depth': ['error', MAX_NESTING_DEPTH],
      'max-lines-per-function': [
        'error',
        { max: MAX_FUNCTION_LINES, skipBlankLines: true, skipComments: true },
      ],
      'sonarjs/cognitive-complexity': ['error', DEFAULT_COGNITIVE_COMPLEXITY],
    },
  },
  {
    files: ['**/*.ts'],
    extends: [
      js.configs.recommended,
      tseslint.configs.recommended,
      sonarjs.configs.recommended,
    ],
    languageOptions: {
      ecmaVersion: 2023,
    },
    rules: {
      '@typescript-eslint/consistent-type-imports': ['error', { prefer: 'type-imports' }],
      'complexity': ['error', DEFAULT_CYCLOMATIC_COMPLEXITY],
      'eqeqeq': ['error', 'always'],
      'max-depth': ['error', MAX_NESTING_DEPTH],
      'max-lines-per-function': [
        'error',
        { max: MAX_FUNCTION_LINES, skipBlankLines: true, skipComments: true },
      ],
      'max-params': ['error', MAX_FUNCTION_PARAMS],
      'sonarjs/cognitive-complexity': ['error', DEFAULT_COGNITIVE_COMPLEXITY],
    },
  },
  {
    // Pure domain, sanitization, verification, and env helpers must stay testable
    // in plain Node without Durable Object or edge entrypoint runtime coupling.
    files: ['src/env.ts', 'src/http/media-type.ts', 'src/model.ts', 'src/sanitize.ts', 'src/verify.ts', 'src/wall/*.ts'],
    rules: {
      'no-restricted-imports': ['error', {
        patterns: [{
          group: [
            'cloudflare:*',
            '**/wall-do*',
            '**/supershare/codes-do*',
            '**/worker*',
            '**/router*',
            '**/admin/**',
            '**/checkout/**',
            '**/webhooks/**',
            '**/providers*',
          ],
          message: 'Pure domain modules must not depend on Cloudflare Workers runtime, Durable Objects, or HTTP routes.',
        }],
      }],
    },
  },
  {
    // Single-threaded Durable Objects own isolated SQLite state only; outbound provider
    // HTTP calls and edge routing belong in the stateless Worker entrypoint.
    files: ['src/wall-do.ts'],
    rules: {
      'no-restricted-imports': ['error', {
        patterns: [{
          group: ['./worker*', './router*', './admin/**', './checkout/**', './webhooks/**', './supershare/**'],
          message: 'DonationWall Durable Object must stay decoupled from HTTP routing, admin asset serving, and SuperShare storage.',
        }],
      }],
    },
  },
  {
    files: ['src/supershare/codes-do.ts'],
    rules: {
      'no-restricted-imports': ['error', {
        patterns: [{
          group: ['../worker*', '../router*', '../admin/**', '../checkout/**', '../webhooks/**', '../wall-*', '../wall/**', './redeem*', './admin-routes*'],
          message: 'SuperShareCodes Durable Object must stay decoupled from HTTP routing and DonationWall storage.',
        }],
      }],
    },
  },
  {
    files: ['admin-ui/src/**/*.ts'],
    languageOptions: {
      globals: globals.browser,
    },
    rules: {
      'no-restricted-imports': ['error', {
        patterns: [
          {
            group: ['cloudflare:*', 'node:*'],
            message: 'Browser admin UI must not depend on Cloudflare Workers or Node.js built-ins.',
          },
          {
            // ESLint no-restricted-imports `group` uses gitignore matching (no bash extglob `!(...)`),
            // so match any parent-traversing src/ import via regex and allow only src/model.
            regex: '^(?:\\./)*(?:\\.\\./)+src(?:/(?!model(?:\\.[jt]s)?$)|$)',
            message: 'Browser admin UI may only import pure domain types from src/model.ts.',
          },
        ],
      }],
    },
  },
  {
    files: ['vitest.config.ts', 'test/**/*.ts', '**/*.{test,spec}.ts'],
    languageOptions: {
      globals: globals.node,
    },
    rules: {
      'complexity': ['error', TEST_CYCLOMATIC_COMPLEXITY],
      'max-depth': ['error', TEST_MAX_NESTING_DEPTH],
      'max-lines-per-function': [
        'error',
        { max: MAX_TEST_FUNCTION_LINES, skipBlankLines: true, skipComments: true },
      ],
      'max-params': 'off',
      'sonarjs/cognitive-complexity': ['error', TEST_COGNITIVE_COMPLEXITY],
    },
  },
])
