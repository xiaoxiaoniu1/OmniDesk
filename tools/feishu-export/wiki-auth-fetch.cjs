const fs = require('fs');
const path = require('path');
let chromium;
try { ({ chromium } = require('playwright')); }
catch { ({ chromium } = require('C:/Users/Lenovo/.cache/codex-runtimes/codex-primary-runtime/dependencies/node/node_modules/playwright')); }

async function main() {
  const run = path.resolve(process.argv[2] || path.join(__dirname, 'exports/full-run'));
  const token = 'CB8JwRzxHi3EbVkeaYwcVBuMnjb';
  const context = await chromium.launchPersistentContext(path.join(__dirname, 'work/wiki-session'), { headless: true });
  try {
    const page = context.pages()[0] || await context.newPage();
    const response = await page.goto(`https://bytedance.larkoffice.com/wiki/${token}`, { waitUntil: 'domcontentloaded', timeout: 45000 });
    const html = await response.text();
    if (/clientVars:\s*Object\(\{/.test(html)) {
      const target = path.join(run, 'snapshots/pages/wiki/zh-CN', `${token}.html`);
      fs.writeFileSync(target, html);
      console.log('Saved authorized wiki page HTML.');
    } else {
      console.log('No readable article in saved browser session.');
      process.exitCode = 2;
    }
  } finally { await context.close(); }
}
main().catch(error => { console.error(error); process.exitCode = 1; });
