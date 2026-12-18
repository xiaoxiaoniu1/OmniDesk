import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import RagManagementPage from './index';

const api = vi.hoisted(() => ({
  listDocuments: vi.fn(),
  getDocument: vi.fn(),
  saveDocument: vi.fn(),
  getRefreshStatus: vi.fn(),
  startRefresh: vi.fn(),
  startDocumentRefresh: vi.fn(),
}));
vi.mock('./api', () => api);
vi.mock('@ant-design/pro-components', () => ({
  PageContainer: ({ children }: { children: React.ReactNode }) => (
    <main>{children}</main>
  ),
}));
vi.mock('@ant-design/x-markdown', () => ({
  default: ({ content }: { content: string }) => <article>{content}</article>,
}));

const document = {
  key: 'knowledge/feishu/v1/产品/zh-CN/中文 标题.md',
  etag: 'version-one',
  size: 1024,
  title: '中文标题',
  product: '飞书文档',
  docId: 'stable-id',
  sourceUrl: 'https://example.com/source',
  ingestStatus: 'ready',
  metadata: '---\nsource_url: https://example.com/source\n---\n',
  content: '原正文',
  editable: true,
  readOnlyReason: null,
};
const idle = {
  available: true,
  phase: 'IDLE',
  message: '尚未执行同步',
  documents: 0,
  chunks: 0,
  startedAt: null,
  finishedAt: null,
};

beforeEach(() => {
  Object.values(api).forEach((mock) => {
    mock.mockReset();
  });
  api.listDocuments.mockResolvedValue({ items: [document], nextMarker: null });
  api.getDocument.mockResolvedValue(document);
  api.getRefreshStatus.mockResolvedValue(idle);
  api.startDocumentRefresh.mockResolvedValue({
    ...idle,
    phase: 'SUCCEEDED',
    documents: 1,
    chunks: 2,
    documentKey: document.key,
  });
});
afterEach(cleanup);

test('保存失败保留草稿，成功后只同步这一篇且后续编辑使用新版本', async () => {
  api.saveDocument
    .mockRejectedValueOnce(new Error('版本冲突'))
    .mockResolvedValueOnce({
      ...document,
      etag: 'version-two',
      content: '新正文',
    });
  render(<RagManagementPage />);
  const row = (await screen.findByText('中文 标题.md')).closest('tr');
  if (!row) throw new Error('文档列表行不存在');
  fireEvent.click(within(row).getByRole('button', { name: /编\s*辑/ }));
  const editor = await screen.findByRole('textbox', { name: 'Markdown 正文' });
  expect((editor as HTMLTextAreaElement).value).toBe('原正文');
  fireEvent.change(editor, { target: { value: '新正文' } });
  fireEvent.click(screen.getByRole('button', { name: '保存并同步' }));
  await waitFor(() => expect(api.saveDocument).toHaveBeenCalledTimes(1));
  await waitFor(() =>
    expect(
      screen
        .getByRole('button', { name: /保存并同步/ })
        .hasAttribute('disabled'),
    ).toBe(false),
  );
  expect((editor as HTMLTextAreaElement).value).toBe('新正文');
  fireEvent.click(screen.getByRole('button', { name: /保存并同步/ }));
  await screen.findByRole('button', { name: '编辑正文' });
  expect(api.saveDocument).toHaveBeenNthCalledWith(2, document, '新正文');
  expect(api.startDocumentRefresh).toHaveBeenCalledWith(document.key);
  expect(api.startRefresh).not.toHaveBeenCalled();
  fireEvent.click(screen.getByRole('button', { name: '编辑正文' }));
  fireEvent.change(screen.getByRole('textbox', { name: 'Markdown 正文' }), {
    target: { value: '再次修改' },
  });
  api.saveDocument.mockResolvedValueOnce({
    ...document,
    etag: 'version-three',
    content: '再次修改',
  });
  fireEvent.click(screen.getByRole('button', { name: '保存并同步' }));
  await waitFor(() =>
    expect(api.saveDocument).toHaveBeenNthCalledWith(
      3,
      expect.objectContaining({ etag: 'version-two' }),
      '再次修改',
    ),
  );
});

test('单篇同步提交失败后可在行内重试，页面不显示大块说明横幅', async () => {
  api.saveDocument.mockResolvedValue({
    ...document,
    etag: 'version-two',
    content: '修改后的正文',
  });
  api.startDocumentRefresh.mockRejectedValueOnce(new Error('network'));
  render(<RagManagementPage />);
  expect(screen.queryByText('云端保存与客服检索发布分开执行')).toBeNull();
  const row = (await screen.findByText('中文 标题.md')).closest('tr');
  if (!row) throw new Error('缺少文档行');
  fireEvent.click(within(row).getByRole('button', { name: /编\s*辑/ }));
  fireEvent.change(
    await screen.findByRole('textbox', { name: 'Markdown 正文' }),
    { target: { value: '修改后的正文' } },
  );
  fireEvent.click(screen.getByRole('button', { name: '保存并同步' }));
  await screen.findByText('有文档待同步');
  fireEvent.click(screen.getByRole('button', { name: /关\s*闭/ }));
  await waitFor(() =>
    expect(
      within(row).getByRole('button', { name: /同\s*步/ }),
    ).not.toBeDisabled(),
  );
  fireEvent.click(within(row).getByRole('button', { name: /同\s*步/ }));
  await waitFor(() =>
    expect(api.startDocumentRefresh).toHaveBeenCalledTimes(2),
  );
  expect(api.startRefresh).not.toHaveBeenCalled();
  expect(api.saveDocument).toHaveBeenCalledTimes(1);
});

test('未通过校验的文档仍可查看正文和只读来源，不显示编辑入口', async () => {
  api.getDocument.mockResolvedValue({
    ...document,
    editable: false,
    readOnlyReason: '待复核',
  });
  render(<RagManagementPage />);
  const row = (await screen.findByText('中文 标题.md')).closest('tr');
  if (!row) throw new Error('文档列表行不存在');
  fireEvent.click(within(row).getByRole('button', { name: /查\s*看/ }));
  await screen.findByText('此文档仅供审阅');
  expect(screen.queryByRole('button', { name: '编辑正文' })).toBeNull();
  fireEvent.click(screen.getByRole('tab', { name: 'Markdown 正文' }));
  expect(
    (
      screen.getByRole('textbox', {
        name: 'Markdown 正文',
      }) as HTMLTextAreaElement
    ).readOnly,
  ).toBe(true);
  fireEvent.click(screen.getByRole('tab', { name: '来源元数据（只读）' }));
  expect(
    (screen.getByRole('textbox', { name: '来源元数据' }) as HTMLTextAreaElement)
      .readOnly,
  ).toBe(true);
  expect(api.saveDocument).not.toHaveBeenCalled();
});

test('按七牛游标翻页，失败保留当前页并能重试', async () => {
  api.listDocuments
    .mockResolvedValueOnce({ items: [document], nextMarker: 'opaque-next' })
    .mockRejectedValueOnce(new Error())
    .mockResolvedValueOnce({ items: [], nextMarker: null });
  render(<RagManagementPage />);
  await screen.findByText('中文 标题.md');
  fireEvent.click(screen.getByRole('button', { name: '下一页' }));
  await screen.findByText('云端文档列表读取失败');
  expect(api.listDocuments).toHaveBeenNthCalledWith(2, 'opaque-next');
  expect(screen.getByText('中文 标题.md')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: '下一页' }));
  await waitFor(() =>
    expect(api.listDocuments).toHaveBeenNthCalledWith(3, 'opaque-next'),
  );
  await screen.findByText('第 2 页 · 本页 0 篇文档');
});

test('输入关键词触发后端全量搜索并支持翻页与清空恢复', async () => {
  const matched1 = {
    key: 'knowledge/feishu/v1/其他飞书功能/zh-CN/视频会议常见上限__helpcenter-778360370936.md',
    etag: 'etag-1',
    size: 2048,
  };
  const matched2 = {
    key: 'knowledge/feishu/v1/其他飞书功能/zh-CN/视频会议录制说明__helpcenter-888.md',
    etag: 'etag-2',
    size: 1024,
  };
  api.listDocuments
    .mockResolvedValueOnce({ items: [document], nextMarker: null })
    .mockResolvedValueOnce({ items: [matched1], nextMarker: 'offset:1' })
    .mockResolvedValueOnce({ items: [matched2], nextMarker: null })
    .mockResolvedValueOnce({ items: [document], nextMarker: null });

  render(<RagManagementPage />);
  await screen.findByText('中文 标题.md');

  const searchInput = screen.getByPlaceholderText(/搜索全部文档/);
  fireEvent.change(searchInput, { target: { value: '视频会议' } });
  fireEvent.click(screen.getByRole('button', { name: /搜\s*索/ }));

  await screen.findByText('视频会议常见上限__helpcenter-778360370936.md');
  expect(api.listDocuments).toHaveBeenNthCalledWith(2, undefined, '视频会议');

  fireEvent.click(screen.getByRole('button', { name: '下一页' }));
  await screen.findByText('视频会议录制说明__helpcenter-888.md');
  expect(api.listDocuments).toHaveBeenNthCalledWith(3, 'offset:1', '视频会议');

  fireEvent.change(searchInput, { target: { value: '' } });
  await screen.findByText('中文 标题.md');
  expect(api.listDocuments).toHaveBeenNthCalledWith(4, undefined);
});

test('全量同步并重建索引按钮直接外露，弹窗按阶段展示进度并完成后刷新列表', async () => {
  api.startRefresh.mockResolvedValueOnce({
    ...idle,
    phase: 'SYNCING',
    message: '正在从七牛全量同步',
  });
  api.getRefreshStatus
    .mockResolvedValueOnce(idle)
    .mockResolvedValueOnce({
      ...idle,
      phase: 'INDEXING',
      message: '正在重建全部检索索引',
      documents: 12,
      chunks: 0,
    })
    .mockResolvedValueOnce({
      ...idle,
      phase: 'SUCCEEDED',
      message: '全量同步发布完成',
      documents: 12,
      chunks: 68,
    });

  render(<RagManagementPage />);
  await screen.findByText('中文 标题.md');
  expect(screen.queryByRole('button', { name: '更多操作' })).toBeNull();

  const rebuildBtn = screen.getByRole('button', {
    name: '全量同步并重建索引',
  });
  expect(rebuildBtn).not.toBeDisabled();

  fireEvent.click(rebuildBtn);
  const dialog = await screen.findByRole('dialog');
  expect(within(dialog).getByText('七牛文档同步')).toBeTruthy();
  expect(within(dialog).getByText('RAG 切分编码入库')).toBeTruthy();
  expect(within(dialog).getByText('索引发布生效')).toBeTruthy();

  fireEvent.click(within(dialog).getByRole('button', { name: '开始全量同步' }));
  await within(dialog).findByText('阶段 1/3：正在从七牛云同步全量文档…');
  expect(api.startRefresh).toHaveBeenCalledTimes(1);

  await within(dialog).findByText(
    '阶段 2/3：正在执行 RAG 切分编码并写入索引…',
    {},
    { timeout: 3000 },
  );
  expect(
    within(dialog).getByText(/已完成七牛文档同步（共 12 篇）/),
  ).toBeTruthy();

  await within(dialog).findByText(
    '全量同步并重建索引已完成',
    {},
    { timeout: 3000 },
  );
  expect(
    within(dialog).getByText(
      '已同步 12 篇文档，生成 68 个检索切片，客服检索已生效。',
    ),
  ).toBeTruthy();
  await waitFor(() => expect(api.listDocuments).toHaveBeenCalledTimes(2));
});

test('全量同步在索引阶段失败时展示错误原因并支持在弹窗内重新同步', async () => {
  api.startRefresh
    .mockResolvedValueOnce({
      ...idle,
      phase: 'FAILED',
      message: '七牛文档已同步，但索引重建失败；原检索快照保留，可重试发布',
      documents: 5,
      chunks: 0,
    })
    .mockResolvedValueOnce({
      ...idle,
      phase: 'SUCCEEDED',
      message: '全量同步发布完成',
      documents: 5,
      chunks: 20,
    });

  render(<RagManagementPage />);
  await screen.findByText('中文 标题.md');

  fireEvent.click(screen.getByRole('button', { name: '全量同步并重建索引' }));
  const dialog = await screen.findByRole('dialog');
  fireEvent.click(within(dialog).getByRole('button', { name: '开始全量同步' }));

  await within(dialog).findByText('全量同步未完成');
  expect(
    within(dialog).getByText(
      '七牛文档已同步，但索引重建失败；原检索快照保留，可重试发布',
    ),
  ).toBeTruthy();
  expect(
    within(dialog).getByText(
      '文档已同步，但 RAG 索引重建失败，原检索快照已保留',
    ),
  ).toBeTruthy();

  fireEvent.click(within(dialog).getByRole('button', { name: '重新同步' }));
  await within(dialog).findByText('全量同步并重建索引已完成');
  expect(api.startRefresh).toHaveBeenCalledTimes(2);
});
