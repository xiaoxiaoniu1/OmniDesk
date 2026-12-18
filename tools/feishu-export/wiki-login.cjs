const fs = require('fs');
const path = require('path');

let chromium;
try {
  ({ chromium } = require('playwright'));
} catch {
  ({ chromium } = require('C:/Users/Lenovo/.cache/codex-runtimes/codex-primary-runtime/dependencies/node/node_modules/playwright'));
}

const token = 'CB8JwRzxHi3EbVkeaYwcVBuMnjb';
const run = path.resolve(process.argv[2] || path.join(__dirname, 'exports/full-run'));
const profile = path.join(__dirname, 'work/wiki-session');
const target = path.join(run, 'snapshots/pages/wiki/zh-CN', `${token}.html`);

async function main() {
  const context = await chromium.launchPersistentContext(profile, { headless: false });
  try {
    const page = context.pages()[0] || await context.newPage();
    await page.goto(`https://bytedance.larkoffice.com/wiki/${token}`, { waitUntil: 'domcontentloaded', timeout: 45000 });
    console.log('请在已打开的浏览器窗口中自行完成登录。采集程序不读取或输入账号密码。');
    const deadline = Date.now() + 10 * 60 * 1000;
    while (Date.now() < deadline) {
      await page.waitForTimeout(3000);
      const html = await page.content();
      if (page.url().includes(`/wiki/${token}`) && /clientVars:\s*Object\(\{/.test(html)) {
        fs.mkdirSync(path.dirname(target), { recursive: true });
        fs.writeFileSync(target, html);
        console.log(`已保存授权后的页面快照：${target}`);
        return;
      }
    }
    throw new Error('等待登录超时；未修改已有页面快照');
  } finally {
    await context.close();
  }
}

main().catch(error => { console.error(error); process.exitCode = 1; });
