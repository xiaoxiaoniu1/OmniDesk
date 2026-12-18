/** 和后端 IM 协议对齐的类型。字段名保持下划线，因为服务端 DTO 用了 @JsonProperty。 */

export type SessionMode = 'AI_AGENT' | 'QUEUEING' | 'HUMAN_AGENT' | 'CLOSED';

export type SenderType = 'CUSTOMER' | 'STAFF' | 'AI' | 'SYSTEM';

export type MessageFeedback = 'UP' | 'DOWN';

/** WebSocket 外层。服务端推送会多一个 event_id，客户端命令带 request_id。 */
export interface ImEvent {
  type: string;
  request_id?: string;
  conversation_id?: string;
  event_id?: string;
  payload?: Record<string, unknown>;
}

export interface ConversationDto {
  conversation_id: string;
  /** 当前小会话。助手和人工各有一条，到期后会换成新的 */
  session_id?: string;
  session_kind?: string;
  session_expires_at?: number;
  customer_id: string;
  mode: SessionMode;
  assigned_staff_id?: string | null;
  last_seq: number;
  self_read_seq: number;
  title?: string | null;
  preview?: string | null;
  created_at: number;
  updated_at: number;
}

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

export interface FaqCardDto {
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
  sender_type: SenderType | string;
  sender_id?: string | null;
  client_msg_id?: string | null;
  source_generation_id?: string | null;
  ai_reply_status?: string | null;
  /** 非 FAQ 的 AI 回复评价，以服务器保存的首次选择为准。 */
  feedback?: MessageFeedback | null;
  message_type?: string;
  content: string;
  attachments?: import('./attachments').Attachment[];
  /** FAQ 答案的详细步骤；普通消息为空 */
  detail?: string | null;
  sources?: MessageSourceDto[];
  card?: FaqCardDto;
  faq_id?: string;
  server_time: number;
}

export interface TicketDto {
  ticket: string;
  expires_at: number;
  ws_path: string;
}

/** 32 位十六进制。满足 client_msg_id 和 request_id 的字符限制。 */
export function randomId(): string {
  const bytes = crypto.getRandomValues(new Uint8Array(16));
  return Array.from(bytes, (byte) => byte.toString(16).padStart(2, '0')).join('');
}

/** 开发时走当前页面的 /ws 代理，票据只放在查询参数里。 */
export function wsUrl(ticket: string): string {
  const proto = window.location.protocol === 'https:' ? 'wss:' : 'ws:';
  return `${proto}//${window.location.host}/ws/im?ticket=${encodeURIComponent(ticket)}`;
}

export function textOf(value: unknown): string {
  return typeof value === 'string' ? value : '';
}

export function numberOf(value: unknown): number {
  return typeof value === 'number' && Number.isFinite(value) ? value : 0;
}

export function payloadOf(event: ImEvent): Record<string, unknown> {
  return event.payload && typeof event.payload === 'object' ? event.payload : {};
}

/** 一页历史里连续的最大 seq。页首可以不是 1，更早的历史不在这次游标里。 */
export function cursorAfter(seqs: number[]): number {
  if (!seqs.length) return 0;
  let cursor = seqs[0] - 1;
  for (const seq of seqs) {
    if (seq === cursor + 1) cursor = seq;
    else if (seq > cursor + 1) break;
  }
  return cursor;
}
