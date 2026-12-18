import { wsUrl, type ImEvent, randomId } from './protocol';

export interface ImCommand {
  type: string;
  conversation_id: string;
  payload: Record<string, unknown>;
}

/**
 * 一条浏览器连接。票据用完即弃，断开后重新要票据再连。
 * 业务重试和序号缺口不在这里处理。
 */
export class ImConnection {
  private socket: WebSocket | null = null;
  private stopped = false;
  private attempt = 0;
  private timer = 0;
  private generation = 0;

  constructor(
    private readonly issueTicket: () => Promise<{ ticket: string }>,
    private readonly onEvent: (event: ImEvent) => void,
    private readonly onStatus: (online: boolean) => void,
  ) {}

  start() {
    this.stopped = false;
    void this.open();
  }

  stop() {
    // 1. 先标记停止，避免 onclose 又把连接拉起来
    this.stopped = true;
    this.generation += 1;
    window.clearTimeout(this.timer);
    this.socket?.close();
    this.socket = null;
  }

  /** 返回 request_id。未连接时不缓存重放，由上层在 onStatus(true) 里按业务状态统一重发与同步。 */
  send(command: ImCommand): string {
    const requestId = randomId();
    if (this.socket?.readyState === WebSocket.OPEN) {
      this.socket.send(JSON.stringify({ ...command, request_id: requestId }));
    }
    return requestId;
  }

  private async open() {
    if (this.stopped) return;
    const generation = ++this.generation;
    try {
      // 1. 每次握手都换新票据。旧票据被用过或过期都不能再连
      const issued = await this.issueTicket();
      if (this.stopped || generation !== this.generation) return;
      const socket = new WebSocket(wsUrl(issued.ticket));
      this.socket = socket;
      socket.onopen = () => {
        if (generation !== this.generation) {
          socket.close();
          return;
        }
        this.attempt = 0;
        this.onStatus(true);
      };
      socket.onmessage = (message) => {
        if (typeof message.data !== 'string') return;
        try {
          this.onEvent(JSON.parse(message.data) as ImEvent);
        } catch {
          // 坏帧丢掉。下一次同步会把缺的序号补回来
        }
      };
      socket.onerror = () => socket.close();
      socket.onclose = () => {
        if (generation !== this.generation || this.stopped) return;
        this.onStatus(false);
        this.schedule();
      };
    } catch {
      if (this.stopped || generation !== this.generation) return;
      this.onStatus(false);
      this.schedule();
    }
  }

  private schedule() {
    if (this.stopped) return;
    // 1. 指数退避加上一点抖动，避免所有页面同一秒重连
    const delay = Math.min(10000, 400 * 2 ** this.attempt) + Math.floor(Math.random() * 300);
    this.attempt += 1;
    this.timer = window.setTimeout(() => void this.open(), delay);
  }
}
