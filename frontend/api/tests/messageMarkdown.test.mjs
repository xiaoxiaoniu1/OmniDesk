import assert from 'node:assert/strict';
import test from 'node:test';
import {
  messageMarkdown,
  messageMarkdownBlocks,
  messagePlainText,
  stripMessageCitations,
} from '../src/components/messageMarkdown.ts';

const streaming = { streaming: true };

test('复制回答保留列表、表格和代码边界，仅去掉正文中的资料标签', () => {
  assert.equal(
    messagePlainText('# 配置步骤\n\n1. 开启 **SSO**[资料1]\n2. 保存设置'),
    '配置步骤\n\n1. 开启 SSO\n2. 保存设置',
  );
  assert.equal(
    messagePlainText('|账号|权限|\n|---|---|\n|A|只读|\n|B|管理员|'),
    '账号\t权限\nA\t只读\nB\t管理员',
  );
  assert.equal(
    messagePlainText('依次执行：\n\n```bash\necho "[资料1]"\necho done\n```\n\n保存[资料2]。'),
    '依次执行：\n\necho "[资料1]"\necho done\n\n保存。',
  );
  assert.equal(
    messagePlainText('3. 主步骤\n   - 子步骤 `app_id`\n4. [帮助][help]\n\n[help]: https://example.com/help'),
    '3. 主步骤\n   - 子步骤 app_id\n4. 帮助',
  );
  assert.equal(messagePlainText('字面量 `a & b` 和 \\[资料2]。[资'), '字面量 a & b 和 [资料2]。');
  assert.equal(messagePlainText('```python\n    print("ok")\n```'), '    print("ok")');
});

test('渲染标题、粗体、列表、表格、代码和普通网址', () => {
  const html = messageMarkdown('# 步骤\n\n**重点**\n\n1. 第一项\n2. 第二项\n\n| 套餐 | 说明 | 次数 |\n| :--- | :---: | ---: |\n| 免费 | 基础 | 200 |\n\n```go\nvar n = 1\n```\nhttps://example.com/help');
  for (const tag of ['<h1>', '<strong>', '<ol>', '<table>', '<th align="center">', '<td align="right">', '<pre><code']) {
    assert.ok(html.includes(tag));
  }
  assert.match(html, /class="ScrollView-scroller" tabindex="0"><table>/);
  assert.match(html, /class="ScrollView-scroller" tabindex="0"><pre>/);
  assert.match(html, /href="https:\/\/example.com\/help"/);
});

test('提取卡片与正文的可见文本用于去重，忽略完整或截断的资料引用', () => {
  assert.equal(
    stripMessageCitations('该问题建议转接人工客服处理。[资料1][资料 2, 3](https://example.com/doc)'),
    '该问题建议转接人工客服处理。',
  );
  assert.equal(stripMessageCitations('该问题建议转接人工客服处理。[资料 1'), '该问题建议转接人工客服处理。');
});

test('保留卡片中的代码和转义字面量，也可比对服务端清理过的正文', () => {
  const description = '请提供文件 `[资料1]` 和 \\[资料2] 的链接。[资料3]';
  assert.equal(stripMessageCitations(description), '请提供文件 [资料1] 和 [资料2] 的链接。');
  assert.equal(stripMessageCitations(description, { legacy: true }), '请提供文件 `` 和 \\ 的链接。');
  assert.equal(stripMessageCitations('```text\n[资料1]\n[资料 2'), '[资料1]\n[资料 2');
  assert.equal(stripMessageCitations('> ~~~text\n> [资料3]\n> ~~~'), '[资料3]');
  assert.equal(stripMessageCitations('见脚注 [^1]'), '见脚注 [^1]');
});

test('移除普通、带空格、组合及链接形式的资料标签', () => {
  const html = messageMarkdown('结论[资料1]。步骤[资料 2]。补充[资料1、3]。[资料4](https://example.com/a)');
  assert.ok(!html.includes('资料'));
  assert.ok(!html.includes('<a '));
  assert.ok(html.includes('结论。步骤。补充。'));
});

test('流式半个标签与未闭合资料链接不闪现，代码里的字面量不被 Markdown 扩展改写', () => {
  for (const tail of [
    '[',
    '[资',
    '[资料',
    '[资料 ',
    '[资料 2',
    '[资料 2](',
    '[资料 2](ht',
    '[资料 2](https://example.com/doc',
  ]) {
    const rendered = messageMarkdown('答案' + tail, streaming);
    assert.ok(!rendered.includes('['));
    assert.ok(!rendered.includes('example.com'));
    assert.match(messageMarkdown('前缀[0 答案' + tail, streaming), /<p>前缀\[0 答案<\/p>/);
  }
  assert.match(messageMarkdown('结论[资料 1](详见上表', streaming), /<p>结论\(详见上表<\/p>/);
  const html = messageMarkdown('`[资料3]`\n\n```text\n[资料3]\n```');
  assert.match(html, /<code>\[资料3\]<\/code>/);
  assert.match(html, /<code class="language-text">\[资料3\]/);
});

test('流式模式下平滑补全或暂隐未闭合的粗体、行内代码与代码块围栏', () => {
  assert.match(messageMarkdown('第一步：**打开设置', { streaming: true }), /<strong>打开设置<\/strong>/);
  assert.match(messageMarkdown('第一步：**打开设置 ', { streaming: true }), /<strong>打开设置<\/strong>/);
  assert.ok(!messageMarkdown('第一步：**', { streaming: true }).includes('*'));
  assert.ok(!messageMarkdown('第一步：*', { streaming: true }).includes('*'));
  assert.match(
    messageMarkdown('已闭合 **重点** 与新开 **', streaming),
    /<p>已闭合 <strong>重点<\/strong> 与新开 ?<\/p>/,
  );
  assert.ok(!messageMarkdown('公式 2 ** 3 的结果', { streaming: true }).includes('<strong>'));
  assert.match(messageMarkdown('请修改 `app_id', { streaming: true }), /<code>app_id<\/code>/);
  assert.ok(!messageMarkdown('请修改 `', { streaming: true }).includes('`'));
  assert.ok(!messageMarkdown('示例：\n``', { streaming: true }).includes('`'));
  assert.match(
    messageMarkdown('重点：**请先备份[资', { streaming: true }),
    /<strong>请先备份<\/strong>/,
  );
  assert.match(
    messageMarkdown('```go\nvar a = 1 * 2', { streaming: true }),
    /<code class="language-go">var a = 1 \* 2/,
  );
});

test('流式模式保留已闭合的斜体、跨行粗体和跨行行内代码', () => {
  assert.match(messageMarkdown('*重要*', streaming), /<em>重要<\/em>/);
  assert.match(messageMarkdown('**第一行\n第二行**', streaming), /<strong>第一行<br>第二行<\/strong>/);
  assert.match(messageMarkdown('`第一行\n第二行`', streaming), /<code>第一行 第二行<\/code>/);
  assert.match(messageMarkdown('**`app_id`', streaming), /<strong><code>app_id<\/code><\/strong>/);
});

test('流式模式保留代码块中的左方括号和资料标签字面量', () => {
  assert.match(messageMarkdown('```js\nconst arr = [', streaming), /<code class="language-js">const arr = \[\n<\/code>/);
  assert.match(messageMarkdown('```text\n[资料 2', streaming), /<code class="language-text">\[资料 2\n<\/code>/);
  assert.match(messageMarkdown('编辑 `arr[', streaming), /<code>arr\[<\/code>/);
});

test('流式模式保留引用和列表内代码块的星号', () => {
  const quoted = messageMarkdown('> ```js\n> const x = 2 **', streaming);
  const listed = messageMarkdown('- ```js\n  const x = 2 **', streaming);
  assert.match(quoted, /<blockquote>\s*(?:<div[^>]*>){2}<pre><code class="language-js">const x = 2 \*\*\n<\/code>/);
  assert.match(listed, /<li>\s*(?:<div[^>]*>){2}<pre><code class="language-js">const x = 2 \*\*\n<\/code>/);
});

test('流式模式暂隐未闭合的围栏并保留缩进的反引号', () => {
  const code = '```text\n正文\n';
  assert.equal(messageMarkdown(code + '``', streaming), messageMarkdown(code + '```'));
  assert.equal(messageMarkdown(code + '    ``', streaming), messageMarkdown(code + '    ``'));
});

test('流式模式保留转义星号和左方括号', () => {
  assert.match(messageMarkdown('请输入 \\*', streaming), /<p>请输入 \*<\/p>/);
  assert.match(messageMarkdown('请输入 \\[', streaming), /<p>请输入 \[<\/p>/);
});

test('普通网址保持可点击，HTML、脚本和图片不会直接执行', () => {
  const html = messageMarkdown('[帮助](https://example.com/a) [危险](javascript:alert%281%29)\n\n<script>alert(1)</script>\n\n![图片](https://example.com/tracker.png)');
  assert.equal((html.match(/<a /g) ?? []).length, 1);
  assert.ok(!html.includes('<script>'));
  assert.ok(!html.includes('<img'));
  assert.ok(!html.includes('href="javascript:'));
});

test('回答隐藏内部资料编号，不追加参考文档列表', () => {
  const html = messageMarkdown('创建步骤[资料1]。');
  assert.ok(!html.includes('[资料'));
  assert.ok(!html.includes('参考文档：'));
});

test('按顶层区块切分多段正文、保留引用式链接定义，并在流式追加时保持前序区块稳定', () => {
  const source = [
    '第一段结论[资料1]。详见 [帮助中心][help]。',
    '',
    '1. 步骤一',
    '2. 步骤二',
    '',
    '```bash',
    'curl https://example.com',
    '```',
    '',
    '[help]: https://example.com/help',
  ].join('\n');
  const blocks = messageMarkdownBlocks(source);
  assert.equal(blocks.length, 3);
  assert.match(blocks[0], /<p>第一段结论。详见 <a href="https:\/\/example\.com\/help"/);
  assert.match(blocks[1], /<ol>/);
  assert.match(blocks[2], /<pre><code class="language-bash">/);

  const partial = messageMarkdownBlocks('第一段已闭合。\n\n第二段：**正在输出[资', streaming);
  const more = messageMarkdownBlocks('第一段已闭合。\n\n第二段：**正在输出完整重点**', streaming);
  assert.equal(partial.length, 2);
  assert.equal(more.length, 2);
  assert.equal(partial[0], more[0]);
  assert.match(partial[1], /<strong>正在输出<\/strong>/);
});
