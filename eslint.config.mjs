// Flat config for JavaScript outside ui/. ui/ (all of the repo's TypeScript) has its own
// eslint.config.js with typescript-eslint, run by scripts/lint-all.sh from inside ui/.
export default [
  {
    ignores: [
      "**/node_modules/**",
      "**/dist/**",
      "**/.lake/**",
      "ui/**",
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
