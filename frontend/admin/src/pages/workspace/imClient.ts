import { redirectToLogin, refreshAccessToken } from '@/requestErrorConfig';
import { readAccessToken } from '@/utils/authToken';
import type { MessageRole, SessionMode } from './types';

/** 坐席 IM 的 HTTP 和 WebSocket。字段名跟服务端的下划线保持一致。 */

export interface ConversationDto {
  conversation_id: string;
  /** 当前小会话。会话页里叫会话 ID */
  session_id?: string | null;
  customer_id: string;
  mode: SessionMode;
  assigned_staff_id?: string | null;
  /** 接待客服昵称。其他人接待时显示在列表右下角 */
  assigned_staff_name?: string | null;
  last_seq: number;
  self_read_seq: number;
  /** 客户已读到的序号。没有这条字段的旧响应按 0。 */
  peer_read_seq?: number;
  title?: string | null;
  preview?: string | null;
  /** 服务端批量返回的最新客户消息摘要 */
  customer_preview?: string | null;
  /** 服务端批量返回的最新客户消息序号 */
  latest_customer_seq?: number;
  /** 服务端批量返回的最新客户消息时间（毫秒） */
  latest_customer_at?: number;
  /** 服务端批量返回的客户未读条数 */
  unread_count?: number;
  created_at: number;
  updated_at: number;
}

export interface AttachmentDto {
  id: string;
  name: string;
  mime: string;
  size: number;
}

export type MessageFeedback = 'UP' | 'DOWN';

export interface MessageSourceDto {
  title: string;
  url: string;
}

export interface FaqCardItemDto {
  faq_id: string;
  question: string;
  product?: string;
}

export interface WorkOrderCardItemDto {
  work_order_id?: number;
  scene_code?: string;
  scene_name?: string;
  status?: string;
  status_name?: string;
  title_summary?: string;
  progress?: string;
  created_at?: string;
  updated_at?: string;
  finished_at?: string;
  result?: string;
}

export interface MessageCardDto {
  type: string;
  title?: string;
  description?: string;
  action_text?: string;
  items?: FaqCardItemDto[];
  work_orders?: WorkOrderCardItemDto[];
}

export interface MessageDto {
  message_id: string;
  conversation_id: string;
  seq: number;
  sender_type: string;
  sender_id?: string | null;
  client_msg_id?: string | null;
  source_generation_id?: string | null;
  message_type?: string | null;
  ai_reply_status?: string | null;
  feedback?: MessageFeedback | null;
  content: string;
  attachments?: AttachmentDto[];
  detail?: string | null;
  sources?: MessageSourceDto[];
  card?: MessageCardDto;
  faq_id?: string | null;
  server_time: number;
}

export interface NoteDto {
  note_id: string;
  conversation_id: string;
  staff_id: string;
  content: string;
  attachments?: AttachmentDto[];
  server_time: number;
}

export interface ImEvent {
  type: string;
  request_id?: string;
  conversation_id?: string;
  event_id?: string;
  payload?: Record<string, unknown>;
}

interface ApiBody<T> {
  code?: string;
  msg?: string;
  data?: T;
}

export class ImApiError extends Error {
  status: number;

  constructor(message: string, status: number) {
    super(message);
    this.status = status;
  }
}

export function randomId() {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  return Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
}

export function roleOf(senderType: string): MessageRole {
  if (senderType === 'CUSTOMER') return 'user';
  if (senderType === 'STAFF') return 'staff';
  if (senderType === 'AI') return 'ai';
  return 'system';
}

export function textOf(value: unknown) {
  return typeof value === 'string' ? value : '';
}

export function numberOf(value: unknown) {
  return typeof value === 'number' && Number.isFinite(value) ? value : 0;
}

export function payloadOf(event: ImEvent): Record<string, unknown> {
  return event.payload && typeof event.payload === 'object' ? event.payload : {};
}

/** 一页里连续的最大 seq。前面没拉到的历史不算缺口。 */
export function cursorAfter(seqs: number[]) {
  if (!seqs.length) return 0;
  let cursor = seqs[0] - 1;
  for (const seq of seqs) {
    if (seq === cursor + 1) cursor = seq;
    else if (seq > cursor + 1) break;
  }
  return cursor;
}

async function readBody<T>(response: Response): Promise<T> {
  const body = (await response.json().catch(() => ({}))) as ApiBody<T>;
  if (response.status === 401 || body.code === 'B0002') {
    throw new ImApiError(body.msg || '请先登录', 401);
  }
  if (!response.ok || body.code !== '0000' || body.data === undefined) {
    throw new ImApiError(body.msg || '请求失败', response.status);
  }
  return body.data;
}

/** 用后台短令牌。过期时复用登录页那一次刷新；刷新失败或重放仍 401 时立即跳转登录页，避免轮询死循环。 */
export async function staffFetch<T>(path: string, init?: RequestInit): Promise<T> {
  const run = async (retried: boolean): Promise<T> => {
    let token = readAccessToken();
    if (!token) token = await refreshAccessToken();
    if (!token) {
      redirectToLogin();
      throw new ImApiError('请先登录', 401);
    }
    const response = await fetch(path, {
      ...init,
      credentials: 'include',
      headers: {
        'Content-Type': 'application/json',
        Authorization: `Bearer ${token}`,
        ...(init?.headers ?? {}),
      },
    });
    try {
      return await readBody<T>(response);
    } catch (error) {
      if (!(error instanceof ImApiError) || error.status !== 401) throw error;
      if (retried) {
        redirectToLogin();
        throw error;
      }
      const refreshed = await refreshAccessToken();
      if (!refreshed) {
        redirectToLogin();
        throw error;
      }
      return run(true);
    }
  };
  return run(false);
}

export function listConversations() {
  return staffFetch<ConversationDto[]>('/api/admin/im/conversations');
}

export function listMessages(conversationId: string, beforeSeq?: number) {
  const before = beforeSeq == null ? '' : `&before_seq=${beforeSeq}`;
  return staffFetch<MessageDto[]>(
    `/api/admin/im/conversations/${conversationId}/messages?limit=50${before}`,
  );
}

export function listNotes(conversationId: string) {
  return staffFetch<NoteDto[]>(
    `/api/admin/im/conversations/${conversationId}/notes?limit=50`,
  );
}

export function claimConversation(conversationId: string) {
  return staffFetch<ConversationDto>(`/api/admin/im/conversations/${conversationId}/claim`, {
    method: 'POST',
  });
}

export function requeueConversation(conversationId: string) {
  return staffFetch<ConversationDto>(`/api/admin/im/conversations/${conversationId}/transfer`, {
    method: 'POST',
    body: JSON.stringify({}),
  });
}

export function closeConversation(conversationId: string) {
  return staffFetch<ConversationDto>(`/api/admin/im/conversations/${conversationId}/close`, {
    method: 'POST',
  });
}

/** 坐席自己的工作状态。只影响要不要派新会话，连接不受影响。 */
export type StaffStatus = 'AVAILABLE' | 'BUSY' | 'AWAY' | 'OFFLINE';

export interface StaffStatusDto {
  staff_id: string;
  status: StaffStatus;
}

export interface StaffOverviewDto {
  staff_id: string;
  nickname: string;
  email: string;
  status: StaffStatus;
  online: boolean;
  active_count: number;
  capacity: number;
  assignable: boolean;
}

export function listStaff() {
  return staffFetch<StaffOverviewDto[]>('/api/admin/im/staff');
}

export function getStaffStatus() {
  return staffFetch<StaffStatusDto>('/api/admin/im/staff/status');
}

export function updateStaffStatus(status: StaffStatus) {
  return staffFetch<StaffStatusDto>('/api/admin/im/staff/status', {
    method: 'PUT',
    body: JSON.stringify({ status }),
  });
}

/** 客服配置页的一行。压力值是同时能接待的用户数。 */
export interface StaffConfigDto {
  staff_id: string;
  nickname: string;
  email: string;
  priority: number;
  capacity: number;
  skill_group: string;
  enabled: boolean;
}

export function listStaffConfigs() {
  return staffFetch<StaffConfigDto[]>('/api/admin/im/staff/configs');
}

export function updateStaffConfig(
  staffId: string,
  body: Pick<StaffConfigDto, 'nickname' | 'priority' | 'capacity' | 'skill_group' | 'enabled'>,
) {
  return staffFetch<StaffConfigDto>(`/api/admin/im/staff/configs/${staffId}`, {
    method: 'PUT',
    body: JSON.stringify(body),
  });
}

export function issueTicket() {
  return staffFetch<{ ticket: string }>('/api/admin/im/ws-ticket', { method: 'POST' });
}

export interface ImCommand {
  type: string;
  conversation_id: string;
  payload: Record<string, unknown>;
}

/** 坐席的一条连接。票据一次性，断开后重新申请。 */
export class ImConnection {
  private socket: WebSocket | null = null;
  private stopped = false;
  private attempt = 0;
  private timer = 0;
  private generation = 0;

  constructor(
    private readonly onEvent: (event: ImEvent) => void,
    private readonly onStatus: (online: boolean) => void,
  ) {}

  start() {
    this.stopped = false;
    void this.open();
  }

  stop() {
    this.stopped = true;
    this.generation += 1;
    window.clearTimeout(this.timer);
    this.socket?.close();
    this.socket = null;
  }

  /** 返回 request_id。未连接时不缓存重放，由上层在 onStatus(true) 里按业务状态统一重发与同步。 */
  send(command: ImCommand) {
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
      const issued = await issueTicket();
      if (this.stopped || generation !== this.generation) return;
      const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
      const socket = new WebSocket(
        `${proto}//${window.location.host}/ws/im?ticket=${encodeURIComponent(issued.ticket)}`,
      );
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
          // 无法解析的帧丢掉，缺口靠同步补
        }
      };
      socket.onerror = () => socket.close();
      socket.onclose = () => {
        if (generation !== this.generation || this.stopped) return;
        this.onStatus(false);
        this.schedule();
      };
    } catch (error) {
      if (this.stopped || generation !== this.generation) return;
      this.onStatus(false);
      // 不可恢复的 401 登录失效停止自动重连，避免死循环打 /api/login/refresh
      if (error instanceof ImApiError && error.status === 401) {
        this.stopped = true;
        return;
      }
      this.schedule();
    }
  }

  private schedule() {
    if (this.stopped) return;
    const delay = Math.min(10000, 400 * 2 ** this.attempt) + Math.floor(Math.random() * 300);
    this.attempt += 1;
    this.timer = window.setTimeout(() => void this.open(), delay);
  }
}


// 纯媒体消息也提供可读摘要，列表不显示空白内容。
export function mediaPreview(content: string, attachments?: AttachmentDto[]) {
  if (content) return content;
  return attachments?.map(file => file.mime.startsWith('image/') ? '[图片]' : '[视频]').join(' ') ?? '';
}
