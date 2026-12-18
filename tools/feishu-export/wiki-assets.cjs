const fs = require('fs');
const path = require('path');
const crypto = require('crypto');

let chromium;
try {
  ({ chromium } = require('playwright'));
} catch {
  ({ chromium } = require('C:/Users/Lenovo/.cache/codex-runtimes/codex-primary-runtime/dependencies/node/node_modules/playwright'));
}

const run = path.resolve(process.argv[2] || path.join(__dirname, 'exports/full-run'));
const inventory = fs.readFileSync(path.join(run, 'inventory/discovered.jsonl'), 'utf8')
  .trim().split(/\r?\n/).map(line => JSON.parse(line)).filter(row => row.source === 'wiki');
const errors = [];
let saved = 0;

function imageBlocks(block) {
  if (['image', 'attachment'].includes(block.type) && block.token && !(block.mime_type || '').startsWith('video/')) return [block];
  if (block.type === 'table') return block.rows.flatMap(row => row.flatMap(cell => cell.flatMap(imageBlocks)));
  if (block.type === 'callout') return (block.children || []).flatMap(imageBlocks);
  return [];
}

async function main() {
  const browser = await chromium.launch({ headless: true });
  const context = await browser.newContext();
  const page = await context.newPage();
  try {
    for (let index = 0; index < inventory.length; index++) {
      const row = inventory[index];
      const parsedPath = path.join(run, 'parsed/wiki', row.language, `${row.id}.json`);
      if (!fs.existsSync(parsedPath)) continue;
      const parsed = JSON.parse(fs.readFileSync(parsedPath, 'utf8'));
      const images = parsed.variants.flatMap(variant => variant.blocks.flatMap(imageBlocks));
      if (!images.length) continue;
      const assets = path.join(run, 'delivery/products', row.product, 'assets');
      const alreadySaved = block => block.url && fs.existsSync(path.join(assets, `${crypto.createHash('sha256').update(block.url).digest('hex').slice(0, 20)}.bin`));
      if (images.every(alreadySaved)) continue;
      try {
        await page.goto(row.url, { waitUntil: 'domcontentloaded', timeout: 45000 });
        await page.waitForTimeout(1200);
        fs.mkdirSync(assets, { recursive: true });
        for (const block of images) {
          if (alreadySaved(block)) continue;
          try {
            let url = `https://bytedance.larkoffice.com/space/api/box/stream/download/all/${block.token}/`;
            let filename = `${crypto.createHash('sha256').update(url).digest('hex').slice(0, 20)}.bin`;
            let target = path.join(assets, filename);
            if (!fs.existsSync(target)) {
              let response = await context.request.get(url, { timeout: 60000 });
              if (!response.ok() && block.type === 'image' && block.source_block_id) {
                url = `https://internal-api-drive-stream.larkoffice.com/space/api/box/stream/download/v2/cover/${block.token}/?fallback_source=1&height=1600&width=1600&policy=equal&mount_point=docx_image&mount_node_token=${block.source_block_id}`;
                response = await context.request.get(url, { timeout: 60000 });
                filename = `${crypto.createHash('sha256').update(url).digest('hex').slice(0, 20)}.bin`;
                target = path.join(assets, filename);
                block.resource_variant = 'public_preview';
              }
              const type = response.headers()['content-type'] || '';
              if (!response.ok() || (block.type === 'image' && !type.startsWith('image/') && type !== 'application/octet-stream') || type.includes('application/json') || type.includes('text/html')) {
                throw new Error(`HTTP ${response.status()}; ${type}`);
              }
              fs.writeFileSync(target, await response.body());
              await response.dispose();
              saved++;
            }
            block.url = url;
          } catch (error) {
            errors.push({ key: row.key, token: block.token, error: String(error) });
          }
        }
        fs.writeFileSync(parsedPath, JSON.stringify(parsed, null, 2), 'utf8');
      } catch (error) {
        errors.push({ key: row.key, error: String(error) });
      }
      if ((index + 1) % 10 === 0 || index + 1 === inventory.length) {
        console.log(`Wiki assets ${index + 1}/${inventory.length}; saved=${saved}; errors=${errors.length}`);
      }
    }
  } finally {
    await browser.close();
  }
  const report = path.join(run, 'reports/wiki-assets.json');
  fs.mkdirSync(path.dirname(report), { recursive: true });
  fs.writeFileSync(report, JSON.stringify({ pages: inventory.length, saved, errors }, null, 2));
  if (errors.length) process.exitCode = 2;
}

main().catch(error => { console.error(error); process.exitCode = 1; });
