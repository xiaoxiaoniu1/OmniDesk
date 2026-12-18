import { Lexer, Marked, Renderer, type MarkedToken, type Token } from 'marked';

function escapeHtml(value: string) {
  return value.replace(/[&<>"']/g, (char) => ({
    '&': '&amp;', '<': '&lt;', '>': '&gt;', '"': '&quot;', "'": '&#39;',
  })[char]!);
}

function documentUrl(value?: string) {
  if (!value) return null;
  try {
    const url = new URL(value);
    return url.protocol === 'https:' || url.protocol === 'http:' ? url.href : null;
  } catch {
    return null;
  }
}

const PARTIAL_HTTP_URL = 'h(?:t(?:t(?:p(?:s?(?::(?:\\/(?:\\/[^\\s)]*)?)?)?)?)?)?)?';
const CITATION = /\[资料\s*\d+(?:\s*[,，、]\s*\d+)*\s*\](?:\(https?:\/\/[^\s)]*\))?/g;
const PARTIAL_CITATION_TAIL = new RegExp(
  `(?:\\[资料\\s*\\d+(?:\\s*[,，、]\\s*\\d+)*\\s*\\]\\((?:${PARTIAL_HTTP_URL})?|\\[(?:资(?:料\\s*\\d*(?:\\s*[,，、]\\s*\\d*)*)?)?)$`,
);
const PARTIAL_CITATION = new RegExp(
  `^(?:\\[资料\\s*\\d+(?:\\s*[,，、]\\s*\\d+)*\\s*\\]\\((?:${PARTIAL_HTTP_URL})?|\\[(?:资(?:料\\s*\\d*(?:\\s*[,，、]\\s*\\d*)*)?)?)$`,
);

/** RichText 内的宽内容沿用 ChatUI ScrollView 的横向滚动样式。 */
function scrollableMarkdownBlock(html: string) {
  return `<div class="ScrollView ScrollView--x"><div class="ScrollView-scroller" tabindex="0">${html}</div></div>\n`;
}

const markdown = new Marked({
  gfm: true,
  breaks: true,
  renderer: {
    // 回答里的 HTML 只作为文字；图片也不自动发起外部请求。
    html: ({ text }) => escapeHtml(text),
    image: ({ text }) => escapeHtml(text),
    link({ href, title, tokens }) {
      const label = this.parser.parseInline(tokens);
      if (!label.trim()) return '';
      const url = documentUrl(href);
      if (!url) return label;
      return `<a href="${escapeHtml(url)}" target="_blank" rel="noopener noreferrer"${title ? ` title="${escapeHtml(title)}"` : ''}>${label}</a>`;
    },
    table(token) {
      return scrollableMarkdownBlock(Renderer.prototype.table.call(this, token));
    },
    code(token) {
      return scrollableMarkdownBlock(Renderer.prototype.code.call(this, token));
    },
  },
  extensions: [{
    name: 'citation',
    level: 'inline',
    start: (source) => source.search(/\[(?:资料|资?$)/),
    tokenizer(source) {
      const match = PARTIAL_CITATION.exec(source)
        ?? /^\[资料\s*\d+(?:\s*[,，、]\s*\d+)*\s*\](?:\(https?:\/\/[^\s)]*\))?/.exec(source);
      if (match) return { type: 'citation', raw: match[0] };
      return undefined;
    },
    renderer: () => '',
  }],
});

/** 提取用于比较的可见文本，保留代码和转义中的字面量。legacy 仅用于对照服务端清理过的正文。 */
export function stripMessageCitations(text: string, options?: { legacy?: boolean }) {
  if (options?.legacy) return text.replace(CITATION, '').replace(PARTIAL_CITATION_TAIL, '');

  const parts: string[] = [];
  markdown.walkTokens(markdown.lexer(text), (token) => {
    if (token.type === 'space' || token.type === 'br') {
      parts.push('\n');
    } else if (token.type === 'text' && !token.tokens?.length) {
      parts.push(token.text);
    } else if (token.type === 'codespan' || token.type === 'code' || token.type === 'escape' || token.type === 'html') {
      parts.push(token.text);
    }
  });
  return parts.join('');
}

/** 将回答转换为可复制的纯文本，保留段落、列表、表格和代码的边界，去掉正文资料标签。 */
export function messagePlainText(text: string): string {
  const inline = (tokens: Token[]): string => tokens.map((token) => {
    if (token.type === 'citation') return '';
    const value = token as MarkedToken;
    switch (value.type) {
      case 'br': return '\n';
      case 'strong':
      case 'em':
      case 'del':
      case 'link': return inline(value.tokens);
      case 'text': return value.tokens ? inline(value.tokens) : value.text;
      case 'codespan':
      case 'escape':
      case 'html':
      case 'image': return value.text;
      default: return '';
    }
  }).join('');
  const blocks = (tokens: Token[], separator = '\n\n'): string => tokens.map((token) => {
    const value = token as MarkedToken;
    switch (value.type) {
      case 'heading':
      case 'paragraph': return inline(value.tokens);
      case 'text': return value.tokens ? inline(value.tokens) : value.text;
      case 'code':
      case 'html': return value.text;
      case 'blockquote': return blocks(value.tokens).split('\n').map(line => `> ${line}`).join('\n');
      case 'list': return value.items.map((item, index) => {
        const marker = value.ordered ? `${Number(value.start) + index}. ` : '- ';
        const checked = item.task ? `[${item.checked ? 'x' : ' '}] ` : '';
        const body = blocks(item.tokens, '\n').replace(/\n/g, `\n${' '.repeat(marker.length)}`);
        return `${marker}${checked}${body}`;
      }).join('\n');
      case 'table': return [value.header, ...value.rows]
        .map(row => row.map(cell => inline(cell.tokens)).join('\t')).join('\n');
      case 'hr': return '---';
      default: return '';
    }
  }).filter(Boolean).join(separator);
  return blocks(markdown.lexer(text));
}

function lastMarkdownBlocks(tokens: Token[]): Token[] {
  const token = tokens.at(-1) as MarkedToken | undefined;
  if (token?.type === 'blockquote') return lastMarkdownBlocks(token.tokens);
  const lastItem = token?.type === 'list' ? token.items.at(-1) : undefined;
  return lastItem ? lastMarkdownBlocks(lastItem.tokens) : tokens;
}

/** 仅补全 Marked 还未识别为行内样式的末尾内容。 */
function completeStreamingInline(original: Token[], lexer: Lexer): Token[] {
  let tokens = original;
  const tick = tokens
    .find(token => token.type === 'text' && !token.escaped && token.raw.includes('`'))
    ?.raw.match(/`+/)?.[0];
  if (tick) {
    // 先让 Marked 尝试闭合代码，保留其中可能已被识别为资料标签的字面量。
    const source = tokens.map(token => token.raw).join('');
    const completed = lexer.inlineTokens(source.endsWith('`') ? `${source} ${tick}` : source + tick);
    const last = completed.at(-1) as MarkedToken | undefined;
    if (last?.type === 'codespan' && last.text.trim()) tokens = completed;
  }

  const last = tokens.at(-1);
  const visible = last?.type === 'citation' && PARTIAL_CITATION.test(last.raw) ? tokens.slice(0, -1) : tokens;
  const tail = visible.at(-1);
  // 已闭合的样式、转义符号和链接都有独立的 token，只有末尾的普通文本才可能含有孤立的分隔符。
  const marker = tail?.type === 'text' && !tail.escaped ? /(?:\*+|`+|~+)[ \t]*$/.exec(tail.raw) : null;
  const delimiter = marker?.[0].trimEnd() ?? '';
  const hideMarker = marker && (
    delimiter.startsWith('`')
    || /^\*{1,2}$/.test(delimiter)
    || /^\s*~{1,2}\s*$/.test(tail?.raw ?? '')
  );
  const hasBoldStart = visible.some(token => token.type === 'text' && !token.escaped && token.raw.includes('**'));
  if (!hideMarker && !hasBoldStart) return tokens;

  let source = visible.map(token => token.raw).join('');
  if (hideMarker) source = source.slice(0, -marker[0].length);
  if (hasBoldStart) {
    const completed = lexer.inlineTokens(`${source.trimEnd()}**`);
    if (completed.at(-1)?.type === 'strong') return completed;
  }
  return hideMarker ? lexer.inlineTokens(source) : tokens;
}

/** 在解析后的最后一个区块里补全流式标记，保留代码原文和已闭合的语法。 */
function applyStreamingTailFix(tokens: Token[], lexer: Lexer) {
  const blocks = lastMarkdownBlocks(tokens);
  const block = blocks.at(-1) as MarkedToken | undefined;
  if (block?.type === 'code' && !block.codeBlockStyle) {
    // 围栏行不足三个字符时，Marked 会暂时把它识别为代码块中的一行。
    const fence = /^ {0,3}(`{3,}|~{3,})/.exec(block.raw)?.[1];
    const lastLine = block.raw.slice(block.raw.lastIndexOf('\n') + 1);
    const partialFence = /^ {0,3}(`{1,2}|~{1,2})[ \t]*$/.exec(lastLine)?.[1];
    if (fence && partialFence?.[0] === fence[0]) {
      block.text = block.text.slice(0, block.text.lastIndexOf('\n') + 1);
    }
  } else if ((block?.type === 'paragraph' || block?.type === 'heading' || block?.type === 'text') && block.tokens) {
    block.tokens = completeStreamingInline(block.tokens, lexer);
    if (block.type === 'paragraph' && block.tokens.length === 0) blocks.pop();
  }
}

function streamingMarkdown(text: string): string {
  const lexer = new Lexer(markdown.defaults);
  const tokens = lexer.lex(text);
  applyStreamingTailFix(tokens, lexer);
  return markdown.parser(tokens);
}

/** 将回答正文解析为安全 Markdown HTML，并隐藏内部资料引用标记。 */
export function messageMarkdown(
  text: string,
  options?: { streaming?: boolean },
) {
  return options?.streaming ? streamingMarkdown(text) : markdown.parse(text, { async: false });
}

/**
 * 按顶层语法块切分并分别渲染 Markdown HTML。
 * 既解决多段落之间的留白粘连，也在流式追加时保持前序已闭合区块 HTML 恒定，避免整块重绘打断用户划词复制。
 */
export function messageMarkdownBlocks(
  text: string,
  options?: { streaming?: boolean },
): string[] {
  const lexer = new Lexer(markdown.defaults);
  const tokens = lexer.lex(text);
  if (options?.streaming) {
    applyStreamingTailFix(tokens, lexer);
  }
  const htmlBlocks: string[] = [];
  for (const token of tokens) {
    if (token.type === 'space' || token.type === 'def') continue;
    const single = Object.assign([token], { links: tokens.links });
    const rendered = markdown.parser(single);
    if (rendered.trim()) htmlBlocks.push(rendered);
  }
  return htmlBlocks;
}
