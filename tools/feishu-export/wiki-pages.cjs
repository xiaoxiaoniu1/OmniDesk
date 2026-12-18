const fs = require('fs');
const path = require('path');

let chromium;
try {
  ({ chromium } = require('playwright'));
} catch {
  ({ chromium } = require('C:/Users/Lenovo/.cache/codex-runtimes/codex-primary-runtime/dependencies/node/node_modules/playwright'));
}

const run = path.resolve(process.argv[2] || path.join(__dirname, 'exports/full-run'));
const inventory = fs.readFileSync(path.join(run, 'inventory/discovered.jsonl'), 'utf8')
  .trim().split(/\r?\n/).map(line => JSON.parse(line));
const status = new Map(fs.readFileSync(path.join(run, 'work/status.jsonl'), 'utf8')
  .trim().split(/\r?\n/).map(line => JSON.parse(line)).map(row => [row.key, row]));
const pages = inventory.filter(row => row.source === 'wiki' && status.get(row.key)?.error === 'Wiki block sequence is paginated');
const errors = [];

function initialData(html) {
  const marker = /clientVars:\s*Object\(/g;
  const match = marker.exec(html);
  if (!match) throw new Error('No clientVars in saved page');
  const start = match.index + match[0].length;
  let depth = 0;
  let quoted = false;
  let escaped = false;
  for (let index = start; index < html.length; index++) {
    const char = html[index];
    if (quoted) {
      if (escaped) escaped = false;
      else if (char === '\\') escaped = true;
      else if (char === '"') quoted = false;
    } else if (char === '"') quoted = true;
    else if (char === '{') depth++;
    else if (char === '}' && --depth === 0) return JSON.parse(html.slice(start, index + 1)).data;
  }
  throw new Error('Incomplete clientVars JSON');
}

async function main() {
  const browser = await chromium.launch({ headless: true });
  const page = await browser.newPage();
  try {
    for (let index = 0; index < pages.length; index++) {
      const row = pages[index];
      const output = path.join(run, 'snapshots/wiki-pages', `${row.id}.json`);
      if (fs.existsSync(output)) continue;
      try {
        const snapshot = path.join(run, 'snapshots/pages/wiki', row.language, `${row.id}.html`);
        const base = initialData(fs.readFileSync(snapshot, 'utf8'));
        const responses = [];
        let lastUrl;
        const listener = async response => {
          if (!response.url().includes('/space/api/docx/pages/client_vars')) return;
          try {
            const body = await response.json();
            if (body.code === 0 && body.data?.block_map) {
              responses.push(body.data);
              lastUrl = response.url();
            }
          } catch { /* Report incomplete pagination below. */ }
        };
        page.on('response', listener);
        await page.goto(row.url, { waitUntil: 'domcontentloaded', timeout: 45000 });
        for (let attempt = 0; attempt < 12; attempt++) {
          await page.waitForTimeout(1500);
          if (responses.length && responses[responses.length - 1].has_more === false) break;
          await page.evaluate(() => window.scrollTo(0, document.body.scrollHeight));
        }
        page.off('response', listener);
        for (let attempt = 0; attempt < 20 && responses.length && responses[responses.length - 1].has_more; attempt++) {
          const latest = responses[responses.length - 1];
          const cursor = latest.next_cursors?.[0] || latest.cursor;
          if (!cursor || !lastUrl) break;
          const url = new URL(lastUrl);
          url.searchParams.set('cursor', cursor);
          const response = await page.context().request.get(url.toString(), { timeout: 45000 });
          const body = await response.json();
          if (body.code !== 0 || !body.data?.block_map) break;
          const lastIds = new Set(latest.block_sequence || []);
          const novel = (body.data.block_sequence || []).filter(id => !lastIds.has(id));
          if (!novel.length) break;
          responses.push(body.data);
          lastUrl = url.toString();
        }
        if (!responses.length || responses[responses.length - 1].has_more) {
          throw new Error(`Pagination incomplete: ${responses.length} responses`);
        }
        const sequence = [...base.block_sequence];
        const known = new Set(sequence);
        for (const extra of responses) {
          Object.assign(base.block_map, extra.block_map);
          Object.assign(base.meta_map, extra.meta_map || {});
          for (const blockId of extra.block_sequence || []) {
            if (!known.has(blockId)) { known.add(blockId); sequence.push(blockId); }
          }
        }
        base.block_sequence = sequence;
        base.has_more = false;
        fs.mkdirSync(path.dirname(output), { recursive: true });
        fs.writeFileSync(output, JSON.stringify(base));
        console.log(`Wiki page ${index + 1}/${pages.length}: ${row.id} blocks=${sequence.length} chunks=${responses.length}`);
      } catch (error) {
        errors.push({ key: row.key, error: String(error) });
        console.log(`Wiki page ${index + 1}/${pages.length}: ${row.id} failed: ${error}`);
      }
    }
  } finally {
    await browser.close();
  }
  const report = path.join(run, 'reports/wiki-pagination.json');
  fs.mkdirSync(path.dirname(report), { recursive: true });
  fs.writeFileSync(report, JSON.stringify({ attempted: pages.length, errors }, null, 2));
  if (errors.length) process.exitCode = 2;
}

main().catch(error => { console.error(error); process.exitCode = 1; });
