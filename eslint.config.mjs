// Flat config for tracked JavaScript and TypeScript.
// TypeScript parsing needs typescript-eslint, which is not a dependency of this repo yet.
// Until that parser is installed, TypeScript files are ignored so a JS-only eslint run stays valid.
export default [
  {
    ignores: [
      "**/node_modules/**",
      "**/dist/**",
      "**/.lake/**",
      "ui/**/*.{ts,tsx}",
      "**/*.ts",
      "**/*.tsx",
    ],
  },
  {
    files: ["**/*.{js,mjs,cjs,jsx}"],
    languageOptions: {
      ecmaVersion: 2022,
      sourceType: "module",
    },
    rules: {
      eqeqeq: ["error", "always"],
      "no-var": "error",
      "no-unused-vars": ["warn", { argsIgnorePattern: "^_", varsIgnorePattern: "^_" }],
    },
  },
];
