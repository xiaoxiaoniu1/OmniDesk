import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import { ImConnection as CustomerImConnection } from '../../../../api/src/im/connection';
import { ImConnection as StaffImConnection } from './imClient';
import { saveAccessToken, clearAccessToken } from '@/utils/authToken';

class FakeWebSocket {
  static readonly CONNECTING = 0;
  static readonly OPEN = 1;
  static readonly CLOSING = 2;
  static readonly CLOSED = 3;
  static instances: FakeWebSocket[] = [];

  readyState = FakeWebSocket.CONNECTING;
  sent: string[] = [];
  onopen: (() => void) | null = null;
  onmessage: ((event: { data: string }) => void) | null = null;
  onerror: (() => void) | null = null;
  onclose: (() => void) | null = null;

  constructor(public readonly url: string) {
    FakeWebSocket.instances.push(this);
  }

  send(body: string) {
    this.sent.push(body);
  }

  close() {
    this.readyState = FakeWebSocket.CLOSED;
  }

  openNow() {
    this.readyState = FakeWebSocket.OPEN;
    this.onopen?.();
  }
}

describe('ImConnection 断线重连不重复发送离线帧', () => {
  const OriginalWebSocket = globalThis.WebSocket;

  beforeEach(() => {
    FakeWebSocket.instances = [];
    // @ts-expect-error 测试用轻量 WebSocket 替身
    globalThis.WebSocket = FakeWebSocket;
    saveAccessToken('staff-token');
  });

  afterEach(() => {
    globalThis.WebSocket = OriginalWebSocket;
    clearAccessToken();
    vi.restoreAllMocks();
  });

  it('客户端连接重连时只发送 onStatus(true) 触发的命令，不把离线期间发送调用再 flush 一遍', async () => {
    let conn!: CustomerImConnection;
    conn = new CustomerImConnection(
      async () => ({ ticket: 'customer-ticket' }),
      () => {},
      (online) => {
        if (!online) return;
        conn.send({
          type: 'message.send',
          conversation_id: 'conv-1',
          payload: { client_msg_id: 'msg-1', content: 'hello' },
        });
        conn.send({
          type: 'conversation.sync',
          conversation_id: 'conv-1',
          payload: { last_received_seq: 1 },
        });
      },
    );

    // 断线期间业务层调用过 send，连接层不缓存重放
    conn.send({
      type: 'message.send',
      conversation_id: 'conv-1',
      payload: { client_msg_id: 'msg-1', content: 'hello' },
    });
    conn.send({
      type: 'conversation.sync',
      conversation_id: 'conv-1',
      payload: { last_received_seq: 1 },
    });

    conn.start();
    await vi.waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    const socket = FakeWebSocket.instances[0];
    socket.openNow();

    const types = socket.sent.map((raw) => JSON.parse(raw).type);
    expect(types).toEqual(['message.send', 'conversation.sync']);
    conn.stop();
  });

  it('坐席端连接重连时只发送 onStatus(true) 触发的命令，不重复 flush 离线帧', async () => {
    vi.spyOn(globalThis, 'fetch').mockResolvedValueOnce(
      new Response(JSON.stringify({ code: '0000', data: { ticket: 'staff-ticket' } }), {
        status: 200,
        headers: { 'Content-Type': 'application/json' },
      }),
    );

    let conn!: StaffImConnection;
    conn = new StaffImConnection(
      () => {},
      (online) => {
        if (!online) return;
        conn.send({
          type: 'message.send',
          conversation_id: 'conv-1',
          payload: { client_msg_id: 'staff-msg-1', content: 'hi' },
        });
        conn.send({
          type: 'conversation.sync',
          conversation_id: 'conv-1',
          payload: { last_received_seq: 2 },
        });
      },
    );

    conn.send({
      type: 'message.send',
      conversation_id: 'conv-1',
      payload: { client_msg_id: 'staff-msg-1', content: 'hi' },
    });
    conn.send({
      type: 'conversation.sync',
      conversation_id: 'conv-1',
      payload: { last_received_seq: 2 },
    });

    conn.start();
    await vi.waitFor(() => expect(FakeWebSocket.instances).toHaveLength(1));
    const socket = FakeWebSocket.instances[0];
    socket.openNow();

    const types = socket.sent.map((raw) => JSON.parse(raw).type);
    expect(types).toEqual(['message.send', 'conversation.sync']);
    conn.stop();
  });

  it('坐席端申请票据遇到不可恢复 401 时停止重连循环且清空令牌', async () => {
    vi.useFakeTimers();
    try {
      clearAccessToken();
      const fetchSpy = vi.spyOn(globalThis, 'fetch').mockResolvedValue(
        new Response(JSON.stringify({ code: 'B0002', msg: '未登录' }), {
          status: 401,
          headers: { 'Content-Type': 'application/json' },
        }),
      );
      const axiosMod = await import('axios');
      const postSpy = vi.spyOn(axiosMod.default, 'post').mockRejectedValue(new Error('401'));

      const statuses: boolean[] = [];
      const conn = new StaffImConnection(() => {}, (online) => statuses.push(online));
      conn.start();
      await vi.advanceTimersByTimeAsync(100);
      expect(statuses).toEqual([false]);
      const callsAfterFirst = postSpy.mock.calls.length;

      // 等待多个退避周期，不得继续死循环打刷新接口
      await vi.advanceTimersByTimeAsync(30_000);
      expect(postSpy.mock.calls.length).toBe(callsAfterFirst);
      expect(fetchSpy).not.toHaveBeenCalled();
      conn.stop();
    } finally {
      vi.useRealTimers();
    }
  });
});
