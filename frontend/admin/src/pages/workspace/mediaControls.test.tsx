import { fireEvent, render, screen, waitFor, within } from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { UserChatPanel } from '../../../../api/src/components/UserChatPanel';
import type { UiMessage } from '../../../../api/src/hooks/useHybridChat';
import type { PendingMedia } from '../../../../api/src/hooks/useMediaUpload';

const state = vi.hoisted(() => ({
  mode: 'AI_AGENT',
  messages: [] as UiMessage[],
  items: [] as PendingMedia[],
  send: vi.fn(),
  sendFiles: vi.fn(),
  selectFaq: vi.fn(),
  searchFaqSuggestions: vi.fn(),
  customerFetch: vi.fn(),
  transferToHuman: vi.fn(),
  add: vi.fn(),
  clear: vi.fn(),
  remove: vi.fn(),
  retry: vi.fn(),
}));

vi.mock('../../../../api/node_modules/@chatui/core/lib/index.js', () =>
  // @ts-expect-error ChatUI 的 ESM 入口未附带声明，测试需使用它共用 React。
  import('../../../../api/node_modules/@chatui/core/es/index.js'));

vi.mock('../../../../api/src/hooks/useHybridChat', () => ({
  useHybridChat: () => ({
    active: { key: 'conversation', mode: state.mode, messages: state.messages, historyReady: true },
    online: true,
    hasMore: false,
    send: state.send,
    sendFiles: state.sendFiles,
    selectFaq: state.selectFaq,
    retrySend: vi.fn(),
    transferToHuman: state.transferToHuman,
  }),
}));
vi.mock('../../../../api/src/im/api', () => ({
  searchFaqSuggestions: state.searchFaqSuggestions,
  customerFetch: state.customerFetch,
  submitFaqFeedback: vi.fn(),
}));
vi.mock('../../../../api/src/hooks/useMediaUpload', () => ({
  useMediaUpload: () => ({
    items: state.items, add: state.add, clear: state.clear, remove: state.remove, retry: state.retry,
    ready: state.items.every(item => item.state === 'ready'),
  }),
}));

beforeEach(() => {
  state.searchFaqSuggestions.mockResolvedValue([]);
  state.customerFetch.mockResolvedValue('https://example.com/media');
});

afterEach(() => {
  state.mode = 'AI_AGENT';
  state.messages = [];
  state.items = [];
  vi.resetAllMocks();
  vi.restoreAllMocks();
});

test('加号在输入框下方展开媒体面板，两种会话模式复用相同入口', async () => {
  vi.spyOn(window, 'matchMedia').mockImplementation(query => ({ matches: true, media: query,
    onchange: null, addListener: vi.fn(), removeListener: vi.fn(), addEventListener: vi.fn(),
    removeEventListener: vi.fn(), dispatchEvent: () => true }));
  const { rerender, unmount } = render(<UserChatPanel onLogout={() => {}} />);
  // 两种模式复用同一个媒体入口，底部不再展示常驻快捷条。
  expect(screen.queryByRole('button', { name: /查工单/ })).toBeNull();
  expect(screen.queryByRole('button', { name: /快捷短语/ })).toBeNull();
  const input = screen.getByRole('textbox');
  fireEvent.change(input, { target: { value: '保留正在输入的文字' } });
  expect(screen.queryByRole('region', { name: '选择附件类型' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: '添加图片或视频' }));
  await waitFor(() => expect(screen.getByRole('button', { name: '上传图片' })).toBeTruthy());
  expect(screen.getByRole('button', { name: '上传视频' })).toBeTruthy();
  expect(screen.queryByRole('button', { name: '文件' })).toBeNull();
  const panel = screen.getByRole('region', { name: '选择附件类型' });
  expect(panel.closest('.ChatFooter')).not.toBeNull();
  expect(panel.previousElementSibling?.classList.contains('Composer')).toBe(true);
  fireEvent.click(screen.getByRole('button', { name: '添加图片或视频' }));
  expect(screen.queryByRole('region', { name: '选择附件类型' })).toBeNull();
  expect((input as HTMLTextAreaElement).value).toBe('保留正在输入的文字');
  fireEvent.click(screen.getByRole('button', { name: '添加图片或视频' }));
  const imageInput = document.querySelector<HTMLInputElement>('input[accept^="image/"]')!;
  const chooseImage = vi.spyOn(imageInput, 'click').mockImplementation(() => {});
  fireEvent.click(screen.getByRole('button', { name: '上传图片' }));
  expect(chooseImage).toHaveBeenCalledOnce();
  expect(screen.queryByRole('region', { name: '选择附件类型' })).toBeNull();
  state.mode = 'HUMAN_AGENT';
  rerender(<UserChatPanel onLogout={() => {}} />);
  expect(screen.getAllByRole('button', { name: '添加图片或视频' })).toHaveLength(1);
  expect(screen.queryByRole('button', { name: '相册' })).toBeNull();
  expect(screen.queryByRole('button', { name: /转人工/ })).toBeNull();
  unmount();
});

test('媒体失败不重发旧文本或丢失附件，后续纯文本失败仍可重新提问', () => {
  state.messages = [
    { id: 'q1', role: 'user', content: '如何修改密码？', timestamp: 1, seq: 1 },
    { id: 'a1', role: 'ai', content: '进入账号设置', timestamp: 2, seq: 2 },
    { id: 'q2', role: 'user', content: '看这张截图', timestamp: 3, seq: 3,
      attachments: [{ id: 'att2', name: 'error.png', mime: 'image/png', size: 10 }] },
    { id: 'a2', role: 'ai', content: '系统暂时繁忙，请稍后重试。', timestamp: 4, seq: 4,
      status: 'success', aiReplyStatus: 'MODEL_ERROR' },
  ];
  const { rerender, unmount } = render(<UserChatPanel onLogout={() => {}} />);
  expect(screen.queryByRole('button', { name: '重新提问' })).toBeNull();
  state.messages.push(
    { id: 'q3', role: 'user', content: '', timestamp: 5, seq: 5,
      attachments: [{ id: 'att3', name: 'clip.mp4', mime: 'video/mp4', size: 10 }] },
    { id: 'a3', role: 'ai', content: '回复超时，请稍后重试。', timestamp: 6, seq: 6,
      status: 'success', aiReplyStatus: 'MODEL_TIMEOUT' },
  );
  rerender(<UserChatPanel onLogout={() => {}} />);
  expect(screen.queryByRole('button', { name: '重新提问' })).toBeNull();
  state.messages.push(
    { id: 'q4', role: 'user', content: '怎么重置二次验证？', timestamp: 7, seq: 7 },
    { id: 'a4', role: 'ai', content: '回复超时，请稍后重试。', timestamp: 8, seq: 8,
      status: 'success', aiReplyStatus: 'MODEL_TIMEOUT' },
  );
  rerender(<UserChatPanel onLogout={() => {}} />);
  fireEvent.click(screen.getByRole('button', { name: '重新提问' }));
  expect(state.send).toHaveBeenCalledWith('怎么重置二次验证？');
  unmount();
});

test('同一个发送按钮处理纯图片和图文消息，上传期间可以移除或重试', () => {
  const file = new File(['image'], 'screenshot.png', { type: 'image/png' });
  const attachment = { id: 'upload-id', name: file.name, mime: file.type, size: file.size };
  const draft: PendingMedia = {
    localId: 'local-id', file, url: 'blob:preview', progress: 45,
    state: 'uploading', controller: new AbortController(),
  };
  state.items = [draft];
  const { rerender } = render(<UserChatPanel onLogout={() => {}} />);
  const send = screen.getByRole('button', { name: '发送' }) as HTMLButtonElement;
  const input = screen.getByRole('textbox') as HTMLTextAreaElement;
  fireEvent.paste(input, { clipboardData: { items: [{ kind: 'file', type: file.type, getAsFile: () => file }] } });
  expect(state.add).toHaveBeenCalledWith([file]);
  expect(send.disabled).toBe(true);
  expect(screen.getByText('上传中 45%')).toBeTruthy();
  const thumbnail = screen.getByRole('img', { name: file.name });
  Object.defineProperties(thumbnail, { naturalWidth: { value: 400 }, naturalHeight: { value: 200 } });
  fireEvent.load(thumbnail);
  expect(thumbnail.getAttribute('width')).toBe('100');
  expect(thumbnail.getAttribute('height')).toBe('50');
  expect(screen.queryByText(file.name)).toBeNull();
  expect(screen.queryByRole('button', { name: '发送附件' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: `预览 ${file.name}` }));
  const preview = screen.getByRole('dialog', { name: '图片预览' });
  expect(within(preview).getByRole('img', { name: file.name }).getAttribute('src')).toBe(draft.url);
  fireEvent.keyDown(window, { key: 'Escape' });
  expect(screen.queryByRole('dialog', { name: '图片预览' })).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: `移除 ${file.name}` }));
  expect(state.remove).toHaveBeenCalledWith(draft.localId);

  const failed: PendingMedia = { ...draft, state: 'error', error: '上传失败' };
  state.items = [failed];
  rerender(<UserChatPanel onLogout={() => {}} />);
  fireEvent.click(screen.getByRole('button', { name: '上传失败，重试' }));
  expect(state.retry).toHaveBeenCalledWith(failed);
  expect(send.disabled).toBe(true);

  state.items = [{ ...draft, state: 'ready', attachment }];
  rerender(<UserChatPanel onLogout={() => {}} />);
  expect(send.disabled).toBe(false);
  state.send.mockReturnValue(true);
  fireEvent.click(send);
  expect(state.send).toHaveBeenNthCalledWith(1, '', { attachments: [attachment] });

  fireEvent.change(input, { target: { value: '这是报错截图' } });
  fireEvent.keyDown(input, { key: 'Enter', shiftKey: true });
  expect(state.send).toHaveBeenCalledTimes(1);
  fireEvent.keyDown(input, { key: 'Enter' });
  expect(state.send).toHaveBeenNthCalledWith(2, '这是报错截图', { attachments: [attachment] });
  expect(state.clear).toHaveBeenCalledTimes(2);
  expect(input.value).toBe('');
});

test('加号面板选图片或单个视频打开后直接发送，保留输入框草稿且视频单选', async () => {
  state.sendFiles.mockReturnValue(true);
  const { unmount } = render(<UserChatPanel onLogout={() => {}} />);
  const input = screen.getByRole('textbox') as HTMLTextAreaElement;
  fireEvent.change(input, { target: { value: '保留未发草稿' } });

  const imageInput = document.querySelector<HTMLInputElement>('input[accept^="image/"]');
  const videoInput = document.querySelector<HTMLInputElement>('input[accept^="video/"]');
  if (!imageInput || !videoInput) throw new Error('missing file inputs');
  expect(imageInput.multiple).toBe(true);
  expect(videoInput.multiple).toBe(false);

  const img1 = new File(['a'], '1.png', { type: 'image/png' });
  const img2 = new File(['b'], '2.png', { type: 'image/png' });
  fireEvent.change(imageInput, { target: { files: [img1, img2] } });
  expect(state.sendFiles).toHaveBeenNthCalledWith(1, [img1, img2]);
  expect(state.add).not.toHaveBeenCalled();
  expect(input.value).toBe('保留未发草稿');

  const video = new File(['v'], 'demo.mp4', { type: 'video/mp4' });
  fireEvent.change(videoInput, { target: { files: [video] } });
  expect(state.sendFiles).toHaveBeenNthCalledWith(2, [video]);

  state.sendFiles.mockImplementationOnce(() => {
    throw new Error('每次最多发送 10 张图片');
  });
  fireEvent.change(imageInput, { target: { files: [img1] } });
  await waitFor(() => expect(screen.getByText('每次最多发送 10 张图片')).toBeTruthy());
  unmount();
});

test('连续消息在 5 分钟内只保留第一条时间，满 5 分钟后再次展示时间', () => {
  const base = new Date('2026-11-29T18:53:00+08:00').getTime();
  state.messages = [
    { id: 'm1', role: 'user', content: '图一', timestamp: base, status: 'success' },
    { id: 'm2', role: 'user', content: '图二', timestamp: base + 3_000, status: 'success' },
    { id: 'm3', role: 'ai', content: '收到', timestamp: base + 15_000, status: 'success', seq: 3 },
    { id: 'm4', role: 'user', content: '五分钟后追问', timestamp: base + 5 * 60_000, status: 'success' },
  ];
  const { container, unmount } = render(<UserChatPanel onLogout={() => {}} />);
  expect(container.querySelector('[data-id="m1"] .Message-meta')).not.toBeNull();
  expect(container.querySelector('[data-id="m2"] .Message-meta')).toBeNull();
  expect(container.querySelector('[data-id="m3"] .Message-meta')).toBeNull();
  expect(container.querySelector('[data-id="m4"] .Message-meta')).not.toBeNull();
  unmount();
});

test('点击转人工卡片直接触发转人工且不弹出确认弹窗', async () => {
  state.transferToHuman.mockResolvedValue(true);
  state.messages = [
    {
      id: 'handoff-1',
      role: 'ai',
      content: '如需进一步协助可转人工客服',
      timestamp: Date.now(),
      status: 'success',
      card: {
        type: 'human_handoff',
        title: '转接人工客服',
        description: '点击下方按钮即可进入人工排队。',
        action_text: '转接人工客服',
      },
    },
  ];
  const { unmount } = render(<UserChatPanel onLogout={() => {}} />);
  fireEvent.click(screen.getByRole('button', { name: '转接人工客服' }));
  await waitFor(() => expect(state.transferToHuman).toHaveBeenCalledOnce());
  expect(screen.queryByRole('button', { name: '确认转接' })).toBeNull();
  unmount();
});
