import { act, renderHook, waitFor } from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { useHybridChat } from '../../../../api/src/hooks/useHybridChat';
import { useMediaUpload } from '../../../../api/src/hooks/useMediaUpload';

const mock = vi.hoisted(() => ({
  status: (_online: boolean) => {},
  sent: [] as Array<{
    type: string;
    conversation_id: string;
    payload: Record<string, unknown>;
  }>,
  initiateUpload: vi.fn(),
  uploadFile: vi.fn(),
  completeUpload: vi.fn(),
}));

vi.mock('../../../../api/src/im/api', () => ({
  issueTicket: vi.fn(async () => ({ ticket: 'test' })),
  openConversation: vi.fn(async () => ({
    conversation_id: 'conversation',
    customer_id: 'customer',
    mode: 'AI_AGENT',
    last_seq: 1,
    self_read_seq: 0,
    created_at: 1,
    updated_at: 1,
  })),
  listMessages: vi.fn(async () => []),
  submitMessageFeedback: vi.fn(),
  submitFaqFeedback: vi.fn(),
  transferToHuman: vi.fn(),
}));

vi.mock('../../../../api/src/im/attachments', async (importOriginal) => {
  const actual =
    await importOriginal<typeof import('../../../../api/src/im/attachments')>();
  return {
    ...actual,
    initiateUpload: mock.initiateUpload,
    uploadFile: mock.uploadFile,
    completeUpload: mock.completeUpload,
  };
});

vi.mock('../../../../api/src/im/connection', () => ({
  ImConnection: class {
    constructor(_ticket: unknown, _event: unknown, status: (value: boolean) => void) {
      mock.status = status;
    }
    start() {
      mock.status(true);
    }
    stop() {}
    send(command: {
      type: string;
      conversation_id: string;
      payload: Record<string, unknown>;
    }) {
      mock.sent.push(command);
      return `req-${mock.sent.length}`;
    }
  },
}));

beforeEach(() => {
  mock.sent.length = 0;
  mock.initiateUpload.mockReset();
  mock.uploadFile.mockReset();
  mock.completeUpload.mockReset();
  vi.spyOn(URL, 'createObjectURL').mockImplementation(
    (obj) => `blob:${obj instanceof File ? obj.name : 'media'}`,
  );
  Object.defineProperty(URL, 'revokeObjectURL', {
    writable: true,
    value: vi.fn(),
  });
});

afterEach(() => {
  vi.restoreAllMocks();
});

test('直发多张图片按选图顺序拆成独立消息发送，后传完的大图不乱序，最多支持 10 张图与 1 个视频', async () => {
  let finishFirstUpload: () => void = () => {};
  mock.initiateUpload.mockImplementation(
    async (_conv: string, file: File) => ({
      id: `att_${file.name}`,
      key: `chat/${file.name}`,
      token: 'tok',
      uploadUrl: 'https://upload.example.com',
    }),
  );
  mock.uploadFile.mockImplementation((grant: { id: string }) => {
    if (grant.id === 'att_1.png') {
      return new Promise<void>((resolve) => {
        finishFirstUpload = resolve;
      });
    }
    return Promise.resolve();
  });
  mock.completeUpload.mockImplementation(async (id: string) => ({
    id,
    name: id.replace('att_', ''),
    mime: 'image/png',
    size: 10,
  }));

  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));

  const elevenImages = Array.from(
    { length: 11 },
    (_, index) => new File(['x'], `${index}.png`, { type: 'image/png' }),
  );
  expect(() => result.current.sendFiles(elevenImages)).toThrow(
    '每次最多发送 10 张图片',
  );

  const twoVideos = [
    new File(['v1'], '1.mp4', { type: 'video/mp4' }),
    new File(['v2'], '2.mp4', { type: 'video/mp4' }),
  ];
  expect(() => result.current.sendFiles(twoVideos)).toThrow(
    '每次最多发送 1 个视频',
  );

  const img1 = new File(['slow'], '1.png', { type: 'image/png' });
  const img2 = new File(['fast'], '2.png', { type: 'image/png' });
  act(() => {
    expect(result.current.sendFiles([img1, img2])).toBe(true);
  });

  // 选完立即乐观上屏两条独立图片消息，带本地预览地址
  const userMessages =
    result.current.active?.messages.filter((m) => m.role === 'user') ?? [];
  expect(userMessages).toHaveLength(2);
  expect(userMessages[0].attachments?.[0].previewUrl).toBe('blob:1.png');
  expect(userMessages[1].attachments?.[0].previewUrl).toBe('blob:2.png');

  // 第 2 张已传完，但第 1 张仍在上传时，不会提前抢发第 2 张导致乱序
  await waitFor(() =>
    expect(mock.completeUpload).toHaveBeenCalledWith('att_2.png'),
  );
  expect(
    mock.sent.filter((item) => item.type === 'message.send'),
  ).toHaveLength(0);

  await act(async () => {
    finishFirstUpload();
  });
  await waitFor(() =>
    expect(
      mock.sent.filter((item) => item.type === 'message.send'),
    ).toHaveLength(2),
  );
  const commands = mock.sent.filter((item) => item.type === 'message.send');
  expect(commands[0].payload.attachment_ids).toEqual(['att_1.png']);
  expect(commands[1].payload.attachment_ids).toEqual(['att_2.png']);
  unmount();
});

test('直发上传失败标记错误态，点击重试沿用同一幂等号补传并发送', async () => {
  mock.initiateUpload.mockResolvedValue({
    id: 'att_video',
    key: 'chat/demo.mp4',
    token: 'tok',
    uploadUrl: 'https://upload.example.com',
  });
  mock.uploadFile
    .mockRejectedValueOnce(new Error('network'))
    .mockResolvedValueOnce(undefined);
  mock.completeUpload
    .mockRejectedValueOnce(new Error('missing'))
    .mockRejectedValueOnce(new Error('missing'))
    .mockResolvedValueOnce({
      id: 'att_video',
      name: 'demo.mp4',
      mime: 'video/mp4',
      size: 100,
    });

  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));

  const video = new File(['video'], 'demo.mp4', { type: 'video/mp4' });
  act(() => {
    result.current.sendFiles([video]);
  });

  await waitFor(() =>
    expect(
      result.current.active?.messages.find((m) => m.role === 'user')?.status,
    ).toBe('error'),
  );
  const failed = result.current.active?.messages.find((m) => m.role === 'user');
  if (!failed) throw new Error('missing failed message');
  const originalClientMsgId = failed.clientMsgId;

  act(() => {
    result.current.retrySend(failed.id);
  });
  await waitFor(() =>
    expect(
      mock.sent.filter((item) => item.type === 'message.send'),
    ).toHaveLength(1),
  );
  const sentCmd = mock.sent.find((item) => item.type === 'message.send');
  expect(sentCmd?.payload.client_msg_id).toBe(originalClientMsgId);
  expect(sentCmd?.payload.attachment_ids).toEqual(['att_video']);
  unmount();
});

test('输入框粘贴待发队列支持最多 10 张图片与 1 个视频', () => {
  mock.initiateUpload.mockImplementation(() => new Promise(() => {}));
  const { result, unmount } = renderHook(() => useMediaUpload('conversation'));
  const tenImages = Array.from(
    { length: 10 },
    (_, index) => new File(['i'], `${index}.png`, { type: 'image/png' }),
  );
  act(() => {
    result.current.add(tenImages);
  });
  expect(result.current.items).toHaveLength(10);
  expect(() =>
    result.current.add([new File(['extra'], '10.png', { type: 'image/png' })]),
  ).toThrow('每次最多添加 10 张图片');

  act(() => {
    result.current.add([new File(['v'], '1.mp4', { type: 'video/mp4' })]);
  });
  expect(() =>
    result.current.add([new File(['v2'], '2.mp4', { type: 'video/mp4' })]),
  ).toThrow('每次最多添加 1 个视频');
  unmount();
});

test('多图并发直传期间遇到断线重连，先传完的后序图片不会乱序抢发或重复提交', async () => {
  let finishFirstUpload: () => void = () => {};
  mock.initiateUpload.mockImplementation(
    async (_conv: string, file: File) => ({
      id: `att_${file.name}`,
      key: `chat/${file.name}`,
      token: 'tok',
      uploadUrl: 'https://upload.example.com',
    }),
  );
  mock.uploadFile.mockImplementation((grant: { id: string }) => {
    if (grant.id === 'att_first.png') {
      return new Promise<void>((resolve) => {
        finishFirstUpload = resolve;
      });
    }
    return Promise.resolve();
  });
  mock.completeUpload.mockImplementation(async (id: string) => ({
    id,
    name: id.replace('att_', ''),
    mime: 'image/png',
    size: 10,
  }));

  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));

  const img1 = new File(['slow'], 'first.png', { type: 'image/png' });
  const img2 = new File(['fast'], 'second.png', { type: 'image/png' });
  act(() => {
    result.current.sendFiles([img1, img2]);
  });

  // 第 2 张先传完，第 1 张仍在上传
  await waitFor(() =>
    expect(mock.completeUpload).toHaveBeenCalledWith('att_second.png'),
  );
  // 此时发生断线重连：未按序轮到的第 2 张不得抢发
  act(() => {
    mock.status(false);
    mock.status(true);
  });
  expect(
    mock.sent.filter((item) => item.type === 'message.send'),
  ).toHaveLength(0);

  // 第 1 张上传完成后，严格按 first -> second 各提交一次
  await act(async () => {
    finishFirstUpload();
  });
  await waitFor(() =>
    expect(
      mock.sent.filter((item) => item.type === 'message.send'),
    ).toHaveLength(2),
  );
  const commands = mock.sent.filter((item) => item.type === 'message.send');
  expect(commands.map((item) => item.payload.attachment_ids)).toEqual([
    ['att_first.png'],
    ['att_second.png'],
  ]);
  unmount();
});

test('未初始化会话时粘贴图片直接拒绝，不残留上传中 0% 且不锁死发送按钮', () => {
  const { result, unmount } = renderHook(() => useMediaUpload(undefined));
  const file = new File(['img'], 'paste.png', { type: 'image/png' });
  expect(() => result.current.add([file])).toThrow('会话尚未初始化完成，请稍后再试');
  expect(result.current.items).toHaveLength(0);
  expect(result.current.ready).toBe(true);
  unmount();
});

test('uploadFile 异常但对象已在云端就绪时仅调用一次 completeUpload', async () => {
  mock.initiateUpload.mockResolvedValue({
    id: 'att_once',
    key: 'chat/once.png',
    token: 'tok',
    uploadUrl: 'https://upload.example.com',
  });
  mock.uploadFile.mockRejectedValueOnce(new Error('response lost'));
  mock.completeUpload.mockResolvedValueOnce({
    id: 'att_once',
    name: 'once.png',
    mime: 'image/png',
    size: 12,
  });

  const { result, unmount } = renderHook(() => useMediaUpload('conversation'));
  act(() => {
    result.current.add([new File(['img'], 'once.png', { type: 'image/png' })]);
  });

  await waitFor(() => expect(result.current.items[0]?.state).toBe('ready'));
  expect(mock.completeUpload).toHaveBeenCalledTimes(1);
  unmount();
});
