import js from "@eslint/js";
import reactHooks from "eslint-plugin-react-hooks";
import reactRefresh from "eslint-plugin-react-refresh";
import { defineConfig, globalIgnores } from "eslint/config";
import globals from "globals";
import tseslint from "typescript-eslint";

export default defineConfig([
  globalIgnores(["dist"]),
  {
    files: ["**/*.{js,mjs,ts,tsx}"],
    extends: [js.configs.recommended, tseslint.configs.recommended],
  },
  {
    files: ["src/**/*.{ts,tsx}"],
    extends: [reactHooks.configs.flat.recommended, reactRefresh.configs.vite],
    languageOptions: { globals: globals.browser },
  },
  {
    // ui/U1: only src/api/client.ts talks to the server, and it sends the operator token in the
    // Authorization header (the server reads it nowhere else). scripts/lint-rules.mjs holds the
    // failing and passing fixtures.
    files: ["src/**/*.{ts,tsx}"],
    ignores: ["src/api/client.ts"],
    rules: {
      "no-restricted-globals": ["error", ...["fetch", "EventSource", "WebSocket", "XMLHttpRequest"].map((name) => ({
        name,
        message: "Reach the grove server through src/api/client.ts, which sends the token in the Authorization header (ui/U1).",
      }))],
      "no-restricted-syntax": ["error", {
        selector: "MemberExpression[object.name=/^(window|globalThis|self)$/][property.name=/^(fetch|EventSource|WebSocket|XMLHttpRequest)$/]",
        message: "Reach the grove server through src/api/client.ts, which sends the token in the Authorization header (ui/U1).",
      }],
    },
  },
  {
    // ui/U1: the token leaves storage (src/lib/settings.ts) only for the API client. The Settings
    // page writes or forgets it (setToken, hasToken) and never reads it back.
    files: ["src/**/*.{ts,tsx}"],
    ignores: ["src/api/client.ts", "src/lib/settings.ts"],
    rules: {
      "no-restricted-imports": ["error", {
        patterns: [{
          group: ["**/settings", "**/settings.ts", "**/settings.js", "./settings", "./settings.ts", "./settings.js"],
          importNames: ["getToken"],
          message: "Only src/api/client.ts reads the token, to put it in the Authorization header (ui/U1).",
        }],
      }],
    },
  },
  {
    // The screenshot script runs in Node but passes callbacks to the browser
    // through Playwright, so it needs both sets of globals.
    files: ["scripts/**/*.mjs"],
    languageOptions: { globals: { ...globals.node, ...globals.browser } },
  },
  {
    files: ["vite.config.ts", "eslint.config.js"],
    languageOptions: { globals: globals.node },
  },
]);
