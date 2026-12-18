import { act, cleanup, render, renderHook, screen, waitFor } from '@testing-library/react';
import { afterEach, expect, test, vi } from 'vitest';
import { useHybridChat } from '../../../../api/src/hooks/useHybridChat';
import { AiMessageBadges, AiMessageView } from './AiMessageView';
import { useSeatDesk } from './useSeatDesk';

const mock = vi.hoisted(() => ({
  customer: {
    event: (_event: unknown) => {},
    status: (_online: boolean) => {},
    sent: [] as Array<{ type: string; conversation_id: string; payload: Record<string, unknown> }>,
  },
  staff: {
    event: (_event: unknown) => {},
    status: (_online: boolean) => {},
    sent: [] as Array<{ type: string; conversation_id: string; payload: Record<string, unknown> }>,
  },
}));

vi.mock('@ant-design/x-markdown', () => ({
  default: ({ content }: { content: string }) => <div>{content}</div>,
}));

vi.mock('../../../../api/src/im/api', () => ({
  ensureGuest: vi.fn(async () => ({})),
  issueTicket: vi.fn(async () => ({ ticket: 'test' })),
  openConversation: vi.fn(async () => ({
    conversation_id: 'conversation', customer_id: 'customer', mode: 'AI_AGENT', last_seq: 1,
    self_read_seq: 0, created_at: 1, updated_at: 1,
  })),
  listMessages: vi.fn(async () => [{
    message_id: 'first', conversation_id: 'conversation', seq: 1, sender_type: 'CUSTOMER',
    content: 'first', server_time: 100,
  }]),
  transferToHuman: vi.fn(),
}));

vi.mock('../../../../api/src/im/connection', () => ({
  ImConnection: class {
    constructor(_ticket: unknown, event: (value: unknown) => void, status: (value: boolean) => void) {
      mock.customer.event = event;
      mock.customer.status = status;
    }
    start() { mock.customer.status(true); }
    stop() {}
    send(command: { type: string; conversation_id: string; payload: Record<string, unknown> }) {
      mock.customer.sent.push(command);
      return `request-${mock.customer.sent.length}`;
    }
  },
}));

vi.mock('./imClient', async (importOriginal) => ({
  ...await importOriginal<typeof import('./imClient')>(),
  listConversations: vi.fn(async () => [{
    conversation_id: 'conversation', customer_id: 'customer', mode: 'HUMAN_AGENT',
    last_seq: 1, self_read_seq: 0, created_at: 1, updated_at: 1,
  }]),
  listMessages: vi.fn(async () => [{
    message_id: 'first', conversation_id: 'conversation', seq: 1, sender_type: 'CUSTOMER',
    content: 'first', server_time: 100,
  }]),
  listNotes: vi.fn(async () => []),
  ImConnection: class {
    constructor(event: (value: unknown) => void, status: (value: boolean) => void) {
      mock.staff.event = event;
      mock.staff.status = status;
    }
    start() { mock.staff.status(true); }
    stop() {}
    send(command: { type: string; conversation_id: string; payload: Record<string, unknown> }) {
      mock.staff.sent.push(command);
      return `request-${mock.staff.sent.length}`;
    }
  },
}));

afterEach(() => {
  cleanup();
  mock.customer.sent.length = 0;
  mock.staff.sent.length = 0;
  vi.useRealTimers();
});

test('客户消息确认与补拉交错时只显示一次，并按 seq 排列', async () => {
  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));

  act(() => result.current.send('second'));
  const clientMsgId = result.current.active!.messages.find((message) => message.content === 'second')!.clientMsgId;
  act(() => mock.customer.event({ type: 'message.accepted', conversation_id: 'conversation', payload: {
    client_msg_id: clientMsgId, message_id: 'second', seq: 2, server_time: 200,
  } }));
  act(() => mock.customer.event({ type: 'message.created', conversation_id: 'conversation', payload: {
    client_msg_id: clientMsgId, message_id: 'second', seq: 2, sender_type: 'CUSTOMER', content: 'second', server_time: 200,
  } }));
  act(() => mock.customer.event({ type: 'message.created', conversation_id: 'conversation', payload: {
    message_id: 'fourth', seq: 4, sender_type: 'STAFF', content: 'fourth', server_time: 300,
  } }));
  act(() => mock.customer.event({ type: 'message.created', conversation_id: 'conversation', payload: {
    message_id: 'third', seq: 3, sender_type: 'STAFF', content: 'third', server_time: 400,
  } }));

  expect(result.current.active?.messages.filter((message) => message.id === 'second')).toHaveLength(1);
  expect(result.current.active?.messages.map((message) => message.seq)).toEqual([1, 2, 3, 4]);
  unmount();
});

test('客户补拉超过二十轮仍继续请求', async () => {
  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));
  vi.useFakeTimers();

  act(() => mock.customer.event({ type: 'message.created', conversation_id: 'conversation', payload: {
    message_id: 'third', seq: 3, sender_type: 'STAFF', content: 'third', server_time: 300,
  } }));
  for (let round = 0; round < 21; round += 1) {
    act(() => mock.customer.event({ type: 'conversation.sync.complete', conversation_id: 'conversation', payload: {
      watermark: 3, has_more: false,
    } }));
    await act(async () => { await vi.advanceTimersByTimeAsync(30_000); });
  }
  expect(mock.customer.sent.filter((command) => command.type === 'conversation.sync').length).toBeGreaterThan(20);
  unmount();
});

test('客户缺少本地待发记录时确认只触发补拉', async () => {
  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));

  act(() => mock.customer.event({ type: 'message.accepted', conversation_id: 'conversation', payload: {
    client_msg_id: 'missing', message_id: 'second', seq: 2, server_time: 200,
  } }));

  expect(result.current.active?.lastSeq).toBe(1);
  expect(result.current.active?.messages.map((message) => message.id)).toEqual(['first']);
  expect(mock.customer.sent.some((command) => command.type === 'conversation.sync')).toBe(true);
  unmount();
});

test('坐席确认与实时消息合并，备注保留时间位置', async () => {
  const { result, unmount } = renderHook(() => useSeatDesk('staff'));
  await waitFor(() => expect(result.current.conversations.length).toBeGreaterThan(0));
  act(() => result.current.setActiveKey('conversation'));
  await waitFor(() => expect(result.current.messages.map((message) => message.id)).toContain('first'));

  act(() => result.current.send('second', false));
  const clientMsgId = result.current.messages.find((message) => message.content === 'second')!.clientMsgId;
  act(() => mock.staff.event({ type: 'message.accepted', conversation_id: 'conversation', payload: {
    client_msg_id: clientMsgId, message_id: 'second', seq: 2, server_time: 400,
  } }));
  act(() => mock.staff.event({ type: 'message.created', conversation_id: 'conversation', payload: {
    client_msg_id: clientMsgId, message_id: 'second', seq: 2, sender_type: 'STAFF', content: 'second', server_time: 400,
  } }));
  act(() => mock.staff.event({ type: 'message.created', conversation_id: 'conversation', payload: {
    message_id: 'third', seq: 3, sender_type: 'CUSTOMER', content: 'third', server_time: 300,
  } }));
  act(() => mock.staff.event({ type: 'staff.note.created', conversation_id: 'conversation', payload: {
    note_id: 'note', staff_id: 'staff', content: 'note', server_time: 350,
  } }));

  expect(result.current.messages.filter((message) => message.id === 'second')).toHaveLength(1);
  expect(result.current.messages.filter((message) => message.seq != null).map((message) => message.seq)).toEqual([1, 2, 3]);
  expect(result.current.messages.map((message) => message.id)).toEqual(['first', 'note', 'second', 'third']);
  unmount();
});

test('坐席缺少本地待发记录时确认不生成空白消息', async () => {
  const { result, unmount } = renderHook(() => useSeatDesk('staff'));
  await waitFor(() => expect(result.current.conversations.length).toBeGreaterThan(0));
  act(() => result.current.setActiveKey('conversation'));
  await waitFor(() => expect(result.current.messages.map((message) => message.id)).toContain('first'));
  act(() => mock.staff.event({ type: 'conversation.sync.complete', conversation_id: 'conversation', payload: {
    watermark: 1, has_more: false,
  } }));
  mock.staff.sent.length = 0;

  act(() => mock.staff.event({ type: 'message.accepted', conversation_id: 'conversation', payload: {
    client_msg_id: 'missing', message_id: 'second', seq: 2, server_time: 200,
  } }));

  expect(result.current.messages.map((message) => message.id)).toEqual(['first']);
  expect(mock.staff.sent.some((command) => command.type === 'conversation.sync')).toBe(true);
  unmount();
});


test('媒体可单独发送，失败后重试保持同一幂等号和附件且不插入系统错误消息', async () => {
  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));
  const attachment = { id: 'image-id', name: '商品.png', mime: 'image/png', size: 12 };
  act(() => { result.current.send('', { attachments: [attachment] }); });
  const first = mock.customer.sent.filter(item => item.type === 'message.send').at(-1)!;
  const requestId = `request-${mock.customer.sent.length}`;
  expect(first.payload.attachment_ids).toEqual(['image-id']);
  const message = result.current.active!.messages.find(item => item.clientMsgId === first.payload.client_msg_id)!;
  act(() => mock.customer.event({ type: 'error', request_id: requestId, payload: { msg: '发送失败' } }));
  expect(result.current.active!.messages.find(item => item.id === message.id)!.status).toBe('error');
  expect(result.current.active!.messages.some(item => item.role === 'system')).toBe(false);
  act(() => result.current.retrySend(message.id));
  const retry = mock.customer.sent.filter(item => item.type === 'message.send').at(-1)!;
  expect(retry.payload).toEqual(first.payload);
  expect(result.current.active!.messages.filter(item => item.clientMsgId === first.payload.client_msg_id)).toHaveLength(1);
  unmount();
});

test('客户重连重发与坐席实时消息均保留附件', async () => {
  const attachment = { id: 'video-id', name: '商品.mp4', mime: 'video/mp4', size: 120 };
  const customer = renderHook(() => useHybridChat());
  await waitFor(() => expect(customer.result.current.active?.historyReady).toBe(true));
  act(() => { customer.result.current.send('看看这里', { attachments: [attachment] }); });
  act(() => { mock.customer.status(false); mock.customer.status(true); });
  expect(mock.customer.sent.filter(item => item.type === 'message.send').at(-1)!.payload.attachment_ids).toEqual(['video-id']);
  const staff = renderHook(() => useSeatDesk('staff'));
  await waitFor(() => expect(staff.result.current.conversations.length).toBeGreaterThan(0));
  act(() => staff.result.current.setActiveKey('conversation'));
  await waitFor(() => expect(staff.result.current.messages.map(item => item.id)).toContain('first'));
  act(() => mock.staff.event({ type: 'message.created', conversation_id: 'conversation', payload: {
    message_id: 'media', seq: 2, sender_type: 'CUSTOMER', content: '', attachments: [attachment], server_time: 200,
  } }));
  expect(staff.result.current.messages.find(item => item.id === 'media')!.attachments).toEqual([attachment]);
  customer.unmount(); staff.unmount();
});

test('页面刷新重连后收到进行中的 ai.message.delta 可补建流式气泡并平滑合并正式消息', async () => {
  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));

  // 1. 刚 hydrate 完毕时本地尚未记录 generationId，此时收到流式分片应自动补建占位气泡
  act(() => mock.customer.event({
    type: 'ai.message.delta',
    conversation_id: 'conversation',
    payload: { generation_id: 'gen-refresh', reasoning: '正在检索知识库', text: '半截回复' },
  }));
  const streaming = result.current.active!.messages.find(item => item.id === 'delta_gen-refresh');
  expect(streaming).toBeTruthy();
  expect(streaming!.reasoning).toBe('正在检索知识库');
  expect(streaming!.content).toBe('半截回复');
  expect(streaming!.status).toBe('updating');

  // 2. 其他轮次的旧分片不得覆盖当前进行中的 generationId
  act(() => mock.customer.event({
    type: 'ai.message.delta',
    conversation_id: 'conversation',
    payload: { generation_id: 'gen-other', text: '串台内容' },
  }));
  expect(result.current.active!.messages.some(item => item.id === 'delta_gen-other')).toBe(false);

  // 3. 正式消息到达后合并占位并保留思考过程，随后迟到的同轮分片不应复活占位气泡
  act(() => mock.customer.event({
    type: 'message.created',
    conversation_id: 'conversation',
    payload: {
      message_id: 'ai-final',
      seq: 2,
      sender_type: 'AI',
      content: '完整答案',
      source_generation_id: 'gen-refresh',
      server_time: 200,
    },
  }));
  const finalMsg = result.current.active!.messages.find(item => item.id === 'ai-final');
  expect(finalMsg).toBeTruthy();
  expect(finalMsg!.reasoning).toBe('正在检索知识库');
  expect(result.current.active!.messages.some(item => item.id === 'delta_gen-refresh')).toBe(false);

  act(() => mock.customer.event({
    type: 'ai.message.delta',
    conversation_id: 'conversation',
    payload: { generation_id: 'gen-refresh', text: '迟到分片' },
  }));
  expect(result.current.active!.messages.some(item => item.id === 'delta_gen-refresh')).toBe(false);
  unmount();
});

test.each(['', '正在查询您的客服工单进度…'])('finish 先于正式消息到达时保留占位并补齐下一序号：%s', async (reasoning) => {
  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));
  act(() => mock.customer.event({
    type: 'conversation.sync.complete',
    conversation_id: 'conversation',
    payload: { watermark: 1, has_more: false },
  }));
  mock.customer.sent.length = 0;

  vi.useFakeTimers({ toFake: ['Date'] });
  act(() => mock.customer.event({
    type: 'ai.message.delta',
    conversation_id: 'conversation',
    payload: { generation_id: 'gen-finish-first', reasoning, text: '' },
  }));
  const placeholder = result.current.active!.messages.find(item => item.id === 'delta_gen-finish-first');
  expect(placeholder).toBeTruthy();

  const finish = {
    type: 'ai.message.finish',
    conversation_id: 'conversation',
    payload: { generation_id: 'gen-finish-first', message_id: 'ai-final', seq: 2 },
  };
  vi.setSystemTime(Date.now() + 2000);
  act(() => mock.customer.event(finish));
  const awaitingMessage = result.current.active!.messages.find(item => item.id === placeholder!.id);
  expect(awaitingMessage).toMatchObject(placeholder!);
  expect(awaitingMessage!.thinkTime).toBe(reasoning ? 2 : undefined);
  expect(result.current.active!.generationId).toBe('gen-finish-first');
  expect(result.current.active!.lastSeq).toBe(1);
  expect(mock.customer.sent.filter(command => command.type === 'conversation.sync')).toEqual([
    expect.objectContaining({ payload: { last_received_seq: 1 } }),
  ]);

  vi.setSystemTime(Date.now() + 10000);
  act(() => mock.customer.event({
    type: 'message.created',
    conversation_id: 'conversation',
    payload: {
      message_id: 'ai-final', seq: 2, sender_type: 'AI', message_type: 'CARD',
      content: '已查询到近期工单。', source_generation_id: 'gen-finish-first',
      card: { type: 'work_order', work_orders: [] }, server_time: 200,
    },
  }));
  const finalMessage = result.current.active!.messages.find(item => item.id === 'ai-final');
  expect(finalMessage?.reasoning).toBe(reasoning || undefined);
  expect(finalMessage?.thinkStartedAt).toBe(placeholder!.thinkStartedAt);
  expect(finalMessage?.thinkTime).toBe(awaitingMessage!.thinkTime);
  expect(finalMessage?.card?.type).toBe('work_order');
  expect(result.current.active!.messages.some(item => item.id === placeholder!.id)).toBe(false);
  expect(result.current.active!.lastSeq).toBe(2);
  expect(result.current.active!.generationId).toBeUndefined();

  // 正式消息已合并后再次收到结束事件，不重复同步或清空已保留的进度。
  act(() => mock.customer.event({
    type: 'conversation.sync.complete',
    conversation_id: 'conversation',
    payload: { watermark: 2, has_more: false },
  }));
  mock.customer.sent.length = 0;
  act(() => mock.customer.event(finish));
  expect(result.current.active!.messages.find(item => item.id === 'ai-final')).toEqual(finalMessage);
  expect(mock.customer.sent.filter(command => command.type === 'conversation.sync')).toHaveLength(0);
  unmount();
});

test('FAQ 卡片失效时移除失效词条并展示系统提示', async () => {
  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));

  act(() => mock.customer.event({
    type: 'message.created',
    conversation_id: 'conversation',
    payload: {
      message_id: 'card-1',
      seq: 2,
      sender_type: 'AI',
      message_type: 'CARD',
      content: '常见问题',
      card: { type: 'faq_list', items: [{ faq_id: 'faq-1', question: '旧问题' }, { faq_id: 'faq-2', question: '新问题' }] },
      server_time: 200,
    },
  }));
  act(() => { result.current.selectFaq('旧问题', 'faq-1'); });
  const requestId = `request-${mock.customer.sent.length}`;
  act(() => mock.customer.event({
    type: 'error',
    request_id: requestId,
    payload: { msg: '该问题已更新，请重新选择' },
  }));

  const cardMsg = result.current.active!.messages.find(item => item.id === 'card-1');
  expect(cardMsg!.card!.items!.map(item => item.faq_id)).toEqual(['faq-2']);
  expect(result.current.active!.messages.some(item => item.role === 'system' && item.content.includes('问题已更新'))).toBe(true);
  unmount();
});

test('坐席历史含客户专属隐藏消息空洞且实时消息跳过隐藏序号时，游标平稳推进且不死循环重同步', async () => {
  const imClient = await import('./imClient');
  const prevListConversations = vi.mocked(imClient.listConversations).getMockImplementation();
  const prevListMessages = vi.mocked(imClient.listMessages).getMockImplementation();
  vi.mocked(imClient.listConversations).mockResolvedValue([{
    conversation_id: 'conversation', customer_id: 'customer', mode: 'HUMAN_AGENT',
    last_seq: 5, self_read_seq: 0, created_at: 1, updated_at: 1,
  }]);
  // seq 2、4 为客户专属隐藏提示，SQL 历史已过滤，返回 [1, 3, 5]
  vi.mocked(imClient.listMessages).mockResolvedValue([
    { message_id: 'm1', conversation_id: 'conversation', seq: 1, sender_type: 'CUSTOMER', content: '一', server_time: 100 },
    { message_id: 'm3', conversation_id: 'conversation', seq: 3, sender_type: 'CUSTOMER', content: '三', server_time: 300 },
    { message_id: 'm5', conversation_id: 'conversation', seq: 5, sender_type: 'CUSTOMER', content: '五', server_time: 500 },
  ]);

  try {
    const { result, unmount } = renderHook(() => useSeatDesk('staff'));
    await waitFor(() => expect(result.current.conversations.length).toBeGreaterThan(0));
    act(() => result.current.setActiveKey('conversation'));
    await waitFor(() => expect(result.current.messages.map((m) => m.id)).toEqual(['m1', 'm3', 'm5']));

    // 历史加载后首次同步应从最大可见 seq=5 发起，而不是卡在 1
    const initialSync = mock.staff.sent.find((cmd) => cmd.type === 'conversation.sync');
    expect(initialSync?.payload.last_received_seq).toBe(5);
    act(() => mock.staff.event({
      type: 'conversation.sync.complete',
      conversation_id: 'conversation',
      payload: { watermark: 5, synced_seq: 5, has_more: false },
    }));
    mock.staff.sent.length = 0;

    // seq=6 为客户专属隐藏提示，坐席直接收到 seq=7 -> 触发一次同步，同步完成后释放 seq=7 且不再重同步
    act(() => mock.staff.event({
      type: 'message.created',
      conversation_id: 'conversation',
      payload: { message_id: 'm7', seq: 7, sender_type: 'CUSTOMER', content: '七', server_time: 700 },
    }));
    expect(mock.staff.sent.filter((cmd) => cmd.type === 'conversation.sync')).toHaveLength(1);
    expect(mock.staff.sent.find((cmd) => cmd.type === 'conversation.sync')?.payload.last_received_seq).toBe(5);

    act(() => mock.staff.event({
      type: 'message.created',
      conversation_id: 'conversation',
      payload: { message_id: 'm7', seq: 7, sender_type: 'CUSTOMER', content: '七', server_time: 700 },
    }));
    act(() => mock.staff.event({
      type: 'conversation.sync.complete',
      conversation_id: 'conversation',
      payload: { watermark: 7, synced_seq: 7, has_more: false },
    }));

    expect(result.current.messages.map((m) => m.id)).toEqual(['m1', 'm3', 'm5', 'm7']);
    expect(mock.staff.sent.filter((cmd) => cmd.type === 'conversation.sync')).toHaveLength(1);
    unmount();
  } finally {
    if (prevListConversations) vi.mocked(imClient.listConversations).mockImplementation(prevListConversations);
    if (prevListMessages) vi.mocked(imClient.listMessages).mockImplementation(prevListMessages);
  }
});

test('坐席历史与同步保留 AI 回答的来源、工单卡片、评价与异常状态标签并正确渲染', async () => {
  const imClient = await import('./imClient');
  const prevListMessages = vi.mocked(imClient.listMessages).getMockImplementation();
  vi.mocked(imClient.listMessages).mockResolvedValue([
    {
      message_id: 'ai_wo',
      conversation_id: 'conversation',
      seq: 1,
      sender_type: 'AI',
      message_type: 'CARD',
      ai_reply_status: 'GENERATED',
      feedback: 'DOWN',
      content: '已为您记录 **发票重开** 申请。',
      sources: [{ title: '发票开具常见问题', url: 'https://example.com/invoice' }],
      card: {
        type: 'work_order',
        title: '工单提交成功',
        work_orders: [
          {
            work_order_id: 88,
            scene_name: '发票重开',
            status: 'SUBMITTED',
            status_name: '已提交',
            progress: '等待财务审核',
          },
        ],
      },
      server_time: 100,
    },
  ]);

  try {
    const { result, unmount } = renderHook(() => useSeatDesk('staff'));
    await waitFor(() => expect(result.current.conversations.length).toBeGreaterThan(0));
    act(() => result.current.setActiveKey('conversation'));
    await waitFor(() => expect(result.current.messages).toHaveLength(1));

    const aiMsg = result.current.messages[0];
    expect(aiMsg.feedback).toBe('DOWN');
    expect(aiMsg.aiReplyStatus).toBe('GENERATED');
    expect(aiMsg.sources).toEqual([
      { key: 'https://example.com/invoice', title: '发票开具常见问题', description: 'https://example.com/invoice' },
    ]);
    expect(aiMsg.card?.type).toBe('work_order');

    render(
      <>
        <AiMessageBadges item={aiMsg} />
        <AiMessageView item={aiMsg} />
      </>,
    );
    expect(screen.getByText('客户评价：没用')).toBeTruthy();
    expect(screen.getByText('工单提交成功')).toBeTruthy();
    expect(screen.getByText('#88')).toBeTruthy();
    expect(screen.getByText('等待财务审核')).toBeTruthy();
    expect(screen.queryByText('参考文档')).toBeNull();
    expect(screen.queryByRole('link', { name: '发票开具常见问题' })).toBeNull();
    unmount();
  } finally {
    if (prevListMessages) vi.mocked(imClient.listMessages).mockImplementation(prevListMessages);
  }
});
