import { act, cleanup, renderHook } from '@testing-library/react';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import type { ConversationDto, ImEvent, MessageDto } from './imClient';
import { loadConversationSummary } from './conversationSummary';
import { useSeatDesk } from './useSeatDesk';

const mock = vi.hoisted(() => ({
  list: vi.fn(),
  messages: vi.fn(),
  claim: vi.fn(),
  start: vi.fn(),
  send: vi.fn(() => 'request'),
  event: (_event: ImEvent) => {},
}));

vi.mock('./imClient', () => ({
  listConversations: mock.list,
  mediaPreview: (content: string) => content,
  listMessages: mock.messages,
  listNotes: vi.fn(async () => []),
  claimConversation: mock.claim,
  closeConversation: vi.fn(),
  requeueConversation: vi.fn(),
  cursorAfter: (seqs: number[]) => seqs.at(-1) ?? 0,
  numberOf: (value: number) => value ?? 0,
  payloadOf: (event: ImEvent) => event.payload ?? {},
  randomId: () => 'random',
  roleOf: (sender: string) => sender === 'CUSTOMER' ? 'user' : sender === 'STAFF' ? 'staff' : 'system',
  textOf: (value: string) => value ?? '',
  ImConnection: class {
    constructor(onEvent: typeof mock.event, private status: (online: boolean) => void) {
      mock.event = onEvent;
    }
    start() { mock.start(); this.status(true); }
    stop() {}
    send = mock.send;
  },
}));

const card = (changes: Partial<ConversationDto> = {}): ConversationDto => ({
  conversation_id: 'conversation', customer_id: 'customer', mode: 'QUEUEING',
  last_seq: 100, self_read_seq: 0, preview: '系统：正在排队',
  created_at: 1, updated_at: 1000,
  ...changes,
});

let history: Record<string, MessageDto[]>;
async function readHistory(key: string, before?: number): Promise<MessageDto[]> {
  return (history[key] ?? []).filter((message) => message.seq < (before ?? Infinity)).slice(-50);
}

function customerMessage(seq: number, content: string): MessageDto {
  return { message_id: `message-${seq}`, conversation_id: 'conversation', seq,
    sender_type: 'CUSTOMER', content, server_time: seq * 1000 };
}

async function openDesk() {
  const hook = renderHook(() => useSeatDesk('staff'));
  await act(async () => {});
  return hook;
}

function deferred<T>() {
  let resolve!: (value: T) => void;
  const promise = new Promise<T>((done) => { resolve = done; });
  return { promise, resolve };
}

beforeEach(() => {
  vi.useFakeTimers();
  mock.list.mockReset().mockResolvedValue([card()]);
  const messages = Array.from({ length: 100 }, (_, index) => ({
    ...customerMessage(index + 1, '我的订单什么时候到？'),
    sender_type: index < 64 || index === 98 ? 'CUSTOMER' : 'SYSTEM',
  }));
  history = { conversation: [...messages], other: [...messages] };
  mock.messages.mockReset().mockImplementation(readHistory);
  mock.send.mockClear();
  mock.claim.mockReset();
  mock.start.mockClear();
  vi.spyOn(document, 'hasFocus').mockReturnValue(true);
  vi.spyOn(document, 'visibilityState', 'get').mockReturnValue('visible');
});

afterEach(() => {
  cleanup();
  vi.restoreAllMocks();
  vi.useRealTimers();
});

describe('坐席列表摘要与未读数', () => {
  it('首次加载跨页统计客户未读，不受最近50条历史限制', async () => {
    const { result } = await openDesk();
    expect(result.current.conversations[0].preview).toBe('我的订单什么时候到？');
    expect(result.current.conversations[0].unreadCount).toBe(65);
    await act(async () => { await vi.advanceTimersByTimeAsync(500); });
    expect(result.current.conversations[0].unreadCount).toBe(65);
    expect(mock.send).not.toHaveBeenCalledWith(expect.objectContaining({ type: 'conversation.read' }));
  });

  it('未打开的排队会话收到消息也更新，重复推送不重复计数', async () => {
    mock.list.mockResolvedValue([card(), card({ conversation_id: 'other' })]);
    const { result } = await openDesk();
    mock.list.mockResolvedValue([card(), card({ conversation_id: 'other', last_seq: 101 })]);
    history.other.push(customerMessage(101, '请帮我查一下'));
    const event: ImEvent = { type: 'message.created', event_id: 'new', conversation_id: 'other',
      payload: { message_id: 'message', seq: 101, sender_type: 'CUSTOMER', content: '请帮我查一下' } };
    await act(async () => { mock.event(event); mock.event(event); });
    expect(result.current.conversations[1].preview).toBe('请帮我查一下');
    await act(async () => { await vi.advanceTimersByTimeAsync(150); });
    expect(result.current.conversations[1].unreadCount).toBe(66);
  });

  it('坐席发送和系统消息不覆盖客户摘要', async () => {
    mock.list.mockResolvedValue([card({ mode: 'HUMAN_AGENT' })]);
    const { result } = await openDesk();
    act(() => { result.current.send('我来查询', false); });
    act(() => { result.current.send('内部备注', true); });
    act(() => { mock.event({ type: 'message.created', conversation_id: 'conversation',
      payload: { message_id: 'system', seq: 101, sender_type: 'SYSTEM', content: '会话已接入' } }); });
    expect(result.current.conversations[0].preview).toBe('我的订单什么时候到？');
  });

  it('接待会话读取后清除角标，较旧的列表响应不会恢复角标', async () => {
    mock.list.mockResolvedValue([card({ mode: 'HUMAN_AGENT' })]);
    const { result } = await openDesk();
    act(() => { result.current.setActiveKey('conversation'); });
    await act(async () => { await vi.advanceTimersByTimeAsync(350); });
    expect(result.current.conversations[0].unreadCount).toBe(0);
    expect(mock.send).toHaveBeenCalledWith(expect.objectContaining({ type: 'conversation.read' }));
    await act(async () => { await vi.advanceTimersByTimeAsync(32_000); });
    expect(result.current.conversations[0].unreadCount).toBe(0);
  });

  it('列表请求期间到达新消息时保留新摘要并补查未读', async () => {
    const { result } = await openDesk();
    let resolveOld!: (value: ConversationDto[]) => void;
    mock.list.mockImplementationOnce(() => new Promise((resolve) => { resolveOld = resolve; }));
    await act(async () => { await vi.advanceTimersByTimeAsync(32_000); });
    mock.list.mockResolvedValue([card({ last_seq: 101 })]);
    history.conversation.push(customerMessage(101, '新的问题'));
    await act(async () => {
      mock.event({ type: 'message.created', conversation_id: 'conversation',
        payload: { message_id: 'new', seq: 101, sender_type: 'CUSTOMER', content: '新的问题' } });
      resolveOld([card()]);
    });
    expect(result.current.conversations[0].preview).toBe('新的问题');
    expect(result.current.conversations[0].unreadCount).toBe(66);
  });

  it('领取后的摘要晚到时保留新消息和双方已读游标', async () => {
    const { result } = await openDesk();
    act(() => { result.current.setActiveKey('conversation'); });
    await act(async () => {});
    const summary = deferred<MessageDto[]>();
    const claimed = card({ mode: 'HUMAN_AGENT', last_seq: 101 });
    mock.claim.mockResolvedValue(claimed);
    mock.messages.mockImplementationOnce(() => summary.promise);
    let claim!: Promise<ConversationDto>;
    await act(async () => { claim = result.current.claim(); });

    history.conversation.push({ ...customerMessage(101, '已接入'), sender_type: 'SYSTEM' });
    history.conversation.push(customerMessage(102, '新的问题'));
    await act(async () => {
      mock.event({ type: 'message.created', conversation_id: 'conversation',
        payload: { message_id: 'new', seq: 102, sender_type: 'CUSTOMER', content: '新的问题' } });
      mock.event({ type: 'conversation.read', conversation_id: 'conversation',
        payload: { actor_type: 'CUSTOMER', read_seq: 102 } });
      mock.event({ type: 'conversation.read', conversation_id: 'conversation',
        payload: { actor_type: 'STAFF', read_seq: 100 } });
      summary.resolve(history.conversation.filter((message) => message.seq < 102).slice(-50));
      await claim;
    });

    expect(result.current.conversations[0]).toMatchObject({
      mode: 'HUMAN_AGENT', preview: '新的问题', latestCustomerSeq: 102,
      lastSeq: 102, selfReadSeq: 100, customerReadSeq: 102, unreadCount: 1,
    });
  });

  it('持续收到新消息时先应用每批统计到的未读数，再补齐新增范围', async () => {
    const { result } = await openDesk();
    const first = deferred<MessageDto[]>();
    const second = deferred<MessageDto[]>();
    mock.messages.mockImplementation((key: string, before?: number) => {
      if (before === 102) return first.promise;
      if (before === 103) return second.promise;
      return readHistory(key, before);
    });
    mock.list.mockResolvedValue([card({ last_seq: 101 })]);
    history.conversation.push(customerMessage(101, '问题一'));
    await act(async () => {
      mock.event({ type: 'message.created', conversation_id: 'conversation',
        payload: { message_id: 'message-101', seq: 101, sender_type: 'CUSTOMER', content: '问题一' } });
      await vi.advanceTimersByTimeAsync(150);
    });
    history.conversation.push(customerMessage(102, '问题二'));
    await act(async () => {
      mock.event({ type: 'message.created', conversation_id: 'conversation',
        payload: { message_id: 'message-102', seq: 102, sender_type: 'CUSTOMER', content: '问题二' } });
      first.resolve(history.conversation.filter((message) => message.seq < 102).slice(-50));
    });
    expect(result.current.conversations[0]).toMatchObject({ preview: '问题二', unreadCount: 66 });
    await act(async () => { second.resolve(history.conversation.slice(-50)); });
    expect(result.current.conversations[0].unreadCount).toBe(67);
  });

  it('持续有已读事件时每轮列表仍应用结果，并延迟合并下一轮请求', async () => {
    const { result } = await openDesk();
    const requests: ReturnType<typeof deferred<ConversationDto[]>>[] = [];
    mock.list.mockImplementation(() => {
      const request = deferred<ConversationDto[]>();
      requests.push(request);
      return request.promise;
    });
    await act(async () => { await vi.advanceTimersByTimeAsync(32_000); });

    for (let index = 0; index < 3; index += 1) {
      await act(async () => {
        mock.event({ type: 'conversation.read', conversation_id: 'conversation',
          payload: { actor_type: 'CUSTOMER', read_seq: index + 1 } });
        requests[index].resolve([card({ mode: 'HUMAN_AGENT' })]);
      });
      expect(result.current.conversations[0].mode).toBe('HUMAN_AGENT');
      expect(requests).toHaveLength(index + 1);
      await act(async () => { await vi.advanceTimersByTimeAsync(150); });
    }
    await act(async () => { requests[3].resolve([card({ mode: 'HUMAN_AGENT' })]); });
  });

  it('旧会话摘要缓慢时先展示列表并连接，其他摘要独立完成', async () => {
    mock.list.mockResolvedValue([card(), card({ conversation_id: 'other', mode: 'CLOSED' })]);
    const slow = deferred<MessageDto[]>();
    mock.messages.mockImplementation((key: string, before?: number) =>
      key === 'other' ? slow.promise : readHistory(key, before));
    const { result } = await openDesk();

    expect(result.current.loading).toBe(false);
    expect(result.current.online).toBe(true);
    expect(mock.start).toHaveBeenCalledOnce();
    expect(result.current.conversations).toHaveLength(2);
    expect(result.current.conversations[0]).toMatchObject({ preview: '我的订单什么时候到？', unreadCount: 65 });
    await act(async () => { slow.resolve([]); });
  });

  it('操作之前发出的旧列表响应不能撤销已经领取的状态', async () => {
    const { result } = await openDesk();
    const oldList = deferred<ConversationDto[]>();
    mock.list.mockImplementationOnce(() => oldList.promise);
    await act(async () => { await vi.advanceTimersByTimeAsync(32_000); });
    mock.claim.mockResolvedValue(card({ mode: 'HUMAN_AGENT' }));
    act(() => { result.current.setActiveKey('conversation'); });
    await act(async () => { await result.current.claim(); });
    await act(async () => { oldList.resolve([card()]); });
    expect(result.current.conversations[0].mode).toBe('HUMAN_AGENT');
  });

  it('后台摘要晚到时不会重新加入已从列表移除的会话', async () => {
    mock.list.mockResolvedValue([card(), card({ conversation_id: 'other' })]);
    const slow = deferred<MessageDto[]>();
    mock.messages.mockImplementation((key: string, before?: number) =>
      key === 'other' ? slow.promise : readHistory(key, before));
    const { result } = await openDesk();
    mock.list.mockResolvedValue([card()]);
    await act(async () => { await vi.advanceTimersByTimeAsync(32_000); });
    expect(result.current.conversations.map((conversation) => conversation.key)).toEqual(['conversation']);
    await act(async () => { slow.resolve([]); });
    expect(result.current.conversations.map((conversation) => conversation.key)).toEqual(['conversation']);
  });

  it('列表没有变化时复用摘要，已读推进只过滤缓存的客户消息序号', async () => {
    const first = await loadConversationSummary(card());
    mock.messages.mockClear();
    const unchanged = await loadConversationSummary(card(), first);
    expect(mock.messages).not.toHaveBeenCalled();
    expect(unchanged.unreadCount).toBe(65);
    const read = await loadConversationSummary(card({ self_read_seq: 98 }), unchanged);
    expect(read.unreadCount).toBe(1);
    expect(mock.messages).not.toHaveBeenCalled();
  });

  it('缓存之后只查新消息，坐席与系统消息不增加未读', async () => {
    const first = await loadConversationSummary(card());
    history.conversation.push(customerMessage(101, '还有一个问题'));
    history.conversation.push({ ...customerMessage(102, '已收到'), sender_type: 'STAFF' });
    mock.messages.mockClear();
    const next = await loadConversationSummary(card({ last_seq: 102 }), first);
    expect(next.preview).toBe('还有一个问题');
    expect(next.unreadCount).toBe(66);
    expect(mock.messages).toHaveBeenCalledTimes(1);
  });

  it('最新客户消息已读且在更早的历史页，仍能找到预览', async () => {
    history.conversation = history.conversation.map((message) => ({
      ...message, sender_type: message.seq === 1 ? 'CUSTOMER' : 'STAFF',
    }));
    const summary = await loadConversationSummary(card({ self_read_seq: 100 }));
    expect(summary.latestCustomerSeq).toBe(1);
    expect(summary.unreadCount).toBe(0);
    expect(summary.preview).toBe('我的订单什么时候到？');
  });

  it('没有客户消息时显示占位且不计未读', async () => {
    history.conversation = history.conversation.map((message) => ({ ...message, sender_type: 'SYSTEM' }));
    const summary = await loadConversationSummary(card());
    expect(summary.preview).toBe('暂无客户消息');
    expect(summary.unreadCount).toBe(0);
  });

  it('服务端返回摘要与未读数时不翻页扫描历史，未打开会话收到消息也不预拉历史', async () => {
    mock.list.mockResolvedValue([card({
      customer_preview: '服务端摘要',
      latest_customer_seq: 99,
      latest_customer_at: 99_000,
      unread_count: 3,
    })]);
    const { result } = await openDesk();
    expect(result.current.conversations[0]).toMatchObject({
      preview: '服务端摘要',
      latestCustomerSeq: 99,
      unreadCount: 3,
    });
    expect(mock.messages).not.toHaveBeenCalled();

    // WS 在线 4 秒不触发轮询
    mock.list.mockClear();
    await act(async () => { await vi.advanceTimersByTimeAsync(4000); });
    expect(mock.list).not.toHaveBeenCalled();

    // 未打开会话收到消息只更新摘要，不急加载历史
    await act(async () => {
      mock.event({
        type: 'message.created',
        conversation_id: 'conversation',
        payload: { message_id: 'm101', seq: 101, sender_type: 'CUSTOMER', content: '新追问', server_time: 101_000 },
      });
    });
    expect(result.current.conversations[0].preview).toBe('新追问');
    expect(mock.messages).not.toHaveBeenCalled();
  });

  it('坐席发送消息超时 30 秒后自动标为失败状态，不永久卡发送中', async () => {
    mock.list.mockResolvedValue([card({
      mode: 'HUMAN_AGENT',
      customer_preview: '问题',
      latest_customer_seq: 1,
      unread_count: 0,
    })]);
    const { result } = await openDesk();
    act(() => { result.current.setActiveKey('conversation'); });
    await act(async () => {});

    act(() => { result.current.send('久无回执的消息', false); });
    expect(result.current.messages.find((m) => m.content === '久无回执的消息')?.status).toBe('loading');

    await act(async () => { await vi.advanceTimersByTimeAsync(30_000); });
    expect(result.current.messages.find((m) => m.content === '久无回执的消息')?.status).toBe('error');
  });

  it('列表接口遇到不可恢复 401 时停止后续轮询', async () => {
    const unauthorized = Object.assign(new Error('请先登录'), { status: 401 });
    mock.list.mockRejectedValue(unauthorized);
    await openDesk();
    expect(mock.list).toHaveBeenCalledTimes(1);
    expect(mock.start).not.toHaveBeenCalled();

    await act(async () => { await vi.advanceTimersByTimeAsync(60_000); });
    expect(mock.list).toHaveBeenCalledTimes(1);
  });
});
