// -----------------------------------------------------------
//  [*] Tooling — ESLint flat config
//
//  The recommended JS/TS/React-hooks/react-refresh stacks
//  over every .ts/.tsx source, with dist/ and the vendored
//  SPICE client ignored. Run with
//  `npm run lint` (inside the vite container in the stack).
// -----------------------------------------------------------

import js from '@eslint/js'
import globals from 'globals'
import reactHooks from 'eslint-plugin-react-hooks'
import reactRefresh from 'eslint-plugin-react-refresh'
import tseslint from 'typescript-eslint'
import { defineConfig, globalIgnores } from 'eslint/config'

export default defineConfig([
  globalIgnores(['dist', 'src/lib/spice']), // vendored, see its README
  {
    files: ['**/*.{ts,tsx}'],
    extends: [
      js.configs.recommended,
      tseslint.configs.recommended,
      reactHooks.configs.flat.recommended,
      reactRefresh.configs.vite,
    ],
    languageOptions: {
      globals: globals.browser,
    },
  },
])
