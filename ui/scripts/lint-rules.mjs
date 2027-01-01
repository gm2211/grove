// Fixtures for the project's own ESLint rules in eslint.config.js: each `bad` sample must be
// reported with its rule, each `good` one must lint clean. Run by `npm run lint:rules`.
import { ESLint } from "eslint";

const U1 = [
  { file: "src/pages/Jobs.tsx", code: "export const x = () => fetch('/api/v1/jobs');\n", bad: "no-restricted-globals" },
  { file: "src/pages/Jobs.tsx", code: "export const x = () => window.fetch('/api/v1/jobs');\n", bad: "no-restricted-syntax" },
  { file: "src/lib/logs.ts", code: "export const x = () => new EventSource('/api/v1/jobs/a/logs?token=t');\n", bad: "no-restricted-globals" },
  { file: "src/pages/Jobs.tsx", code: "import { getToken } from '../lib/settings';\nexport const t = getToken();\n", bad: "no-restricted-imports" },
  { file: "src/lib/logs.ts", code: "import { getToken } from './settings';\nexport const t = getToken();\n", bad: "no-restricted-imports" },
  { file: "src/pages/Jobs.tsx", code: "import { getToken } from '../lib/settings.ts';\nexport const t = getToken();\n", bad: "no-restricted-imports" },
  { file: "src/api/client.ts", code: "export const x = () => fetch('/api/v1/jobs');\n", good: true },
  { file: "src/pages/Settings.tsx", code: "import { getToken } from '../lib/settings';\nexport const t = getToken();\n", bad: "no-restricted-imports" },
  { file: "src/pages/Settings.tsx", code: "import { hasToken, setToken } from '../lib/settings';\nexport const f = () => hasToken() || setToken('t');\n", good: true },
  { file: "src/pages/Jobs.tsx", code: "import { getServerUrl } from '../lib/settings';\nexport const u = getServerUrl();\n", good: true },
];

const eslint = new ESLint();
let failed = 0;
for (const c of U1) {
  const [result] = await eslint.lintText(c.code, { filePath: c.file });
  const rules = result.messages.map((m) => m.ruleId);
  const ok = c.good ? rules.length === 0 : rules.includes(c.bad);
  if (!ok) {
    failed++;
    console.error(`${c.good ? "good" : "bad"} fixture ${c.file}: got [${rules.join(", ")}]\n  ${c.code.trim()}`);
  }
}
console.log(`${U1.length - failed}/${U1.length} lint rule fixtures behave`);
process.exit(failed ? 1 : 0);
