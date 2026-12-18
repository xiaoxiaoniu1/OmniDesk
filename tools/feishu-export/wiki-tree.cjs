const fs = require('fs');
const path = require('path');
const { chromium } = require('C:/Users/Lenovo/.cache/codex-runtimes/codex-primary-runtime/dependencies/node/node_modules/playwright');

const rootToken = 'HDpQwwP91i9xvjk9apkciZ9Sn0d';
const spaceId = '7525372713431072772';
const rootUrl = `https://bytedance.larkoffice.com/wiki/${rootToken}`;

async function main() {
  const output = path.resolve(process.argv[2] || 'work/miaoda-tree.json');
  const browser = await chromium.launch({ headless: true });
  try {
    const page = await browser.newPage();
    await page.goto(rootUrl, { waitUntil: 'domcontentloaded', timeout: 45000 });
    const nodes = {};
    const childMap = {};
    const errors = [];
    const queue = [rootToken];
    const visited = new Set();
    while (queue.length) {
      const token = queue.shift();
      if (visited.has(token)) continue;
      visited.add(token);
      const result = await page.evaluate(async ({ token, spaceId }) => {
        const url = `/space/api/wiki/v2/tree/get_info/?space_id=${spaceId}&with_space=true&with_perm=true&expand_shortcut=true&need_shared=true&exclude_fields=5&with_deleted=true&wiki_token=${token}`;
        const response = await fetch(url, { credentials: 'include' });
        return { status: response.status, body: await response.json() };
      }, { token, spaceId });
      if (result.status !== 200 || result.body.code !== 0) {
        errors.push({ token, status: result.status, code: result.body.code, msg: result.body.msg });
        continue;
      }
      const tree = result.body.data?.tree || {};
      Object.assign(nodes, tree.nodes || {});
      Object.assign(childMap, tree.child_map || {});
      const children = childMap[token] || [];
      for (const child of children) {
        if (!visited.has(child)) queue.push(child);
      }
      const current = nodes[token];
      if (current?.has_child && children.length === 0) {
        errors.push({ token, reason: 'has_child but no children returned' });
      }
      if (visited.size % 25 === 0) console.log(`wiki tree visited=${visited.size} nodes=${Object.keys(nodes).length} pending=${queue.length}`);
    }
    fs.mkdirSync(path.dirname(output), { recursive: true });
    fs.writeFileSync(output, JSON.stringify({ rootToken, spaceId, nodes, childMap, errors, visited: visited.size }, null, 2));
    console.log(`wiki tree complete: ${Object.keys(nodes).length} nodes, ${errors.length} errors, ${output}`);
    if (errors.length) process.exitCode = 2;
  } finally {
    await browser.close();
  }
}

main().catch(error => { console.error(error); process.exitCode = 1; });
