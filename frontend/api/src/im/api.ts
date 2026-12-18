import { ensureAccess, notifyUnauthorized, refreshAccessToken } from '../auth/session';
import type { ConversationDto, MessageDto, MessageFeedback, TicketDto } from './protocol';

interface ApiBody<T> {
  code?: string;
  msg?: string;
  data?: T;
}

export class ImApiError extends Error {
  status: number;
  code: string;

  constructor(message: string, status: number, code: string) {
    super(message);
    this.status = status;
    this.code = code;
  }
}

async function readBody<T>(response: Response): Promise<T> {
  const body = (await response.json().catch(() => ({}))) as ApiBody<T>;
  if (response.status === 401 || body.code === 'B0002') {
    throw new ImApiError(body.msg || '请先登录', 401, body.code || 'B0002');
  }
  if (!response.ok || body.code !== '0000' || body.data === undefined) {
    throw new ImApiError(body.msg || '请求失败', response.status, body.code || 'B0003');
  }
  return body.data;
}

/** 带客户短令牌。401 时用长令牌换一张再试一次。 */
export async function customerFetch<T>(path: string, init?: RequestInit): Promise<T> {
  const run = async (retried: boolean): Promise<T> => {
    const account = await ensureAccess();
    const response = await fetch(path, {
      ...init,
      credentials: 'include',
      headers: {
        'Content-Type': 'application/json',
        Authorization: `Bearer ${account.accessToken}`,
        ...(init?.headers ?? {}),
      },
    });
    try {
      return await readBody<T>(response);
    } catch (error) {
      if (retried || !(error instanceof ImApiError) || error.status !== 401) throw error;
      // 1. 短令牌作废后，用 Cookie 里的长令牌换一张
      const refreshed = await refreshAccessToken();
      if (!refreshed) {
        notifyUnauthorized();
        throw error;
      }
      // 2. 只重放一次，避免两张令牌互相换乱
      return run(true);
    }
  };
  return run(false);
}

/**
 * 打开这个客户唯一的大会话。
 * 服务端会复用还没到期的小会话，到期了才新建。这里不能再发起一场新的大会话。
 */
export function openConversation() {
  return customerFetch<ConversationDto>('/api/client/im/conversation');
}

export function listMessages(conversationId: string, beforeSeq?: number) {
  const query = new URLSearchParams({ limit: '50' });
  if (beforeSeq != null) query.set('before_seq', String(beforeSeq));
  return customerFetch<MessageDto[]>(
    `/api/client/im/conversations/${conversationId}/messages?${query.toString()}`,
  );
}

export interface FaqSuggestionDto {
  faq_id: string;
  question: string;
  product?: string;
}

/** 常驻快捷条。不写消息，offset 用于换一批，product/keyword 用于分组和搜索。 */
export function listFaqSuggestions(
  conversationId: string,
  options?: { limit?: number; offset?: number; product?: string; keyword?: string },
) {
  const query = new URLSearchParams({
    limit: String(options?.limit ?? 8),
    offset: String(options?.offset ?? 0),
  });
  if (options?.product) query.set('product', options.product);
  if (options?.keyword) query.set('keyword', options.keyword);
  return customerFetch<FaqSuggestionDto[]>(
    `/api/client/im/conversations/${conversationId}/faq-suggestions?${query.toString()}`,
  );
}

/** 输入联想：把输入当正则，在全部可见词条里匹配。 */
export function searchFaqSuggestions(conversationId: string, q: string, limit = 6) {
  const query = new URLSearchParams({ q, limit: String(limit) });
  return customerFetch<FaqSuggestionDto[]>(
    `/api/client/im/conversations/${conversationId}/faq-search?${query.toString()}`,
  );
}

export function transferToHuman(conversationId: string) {
  return customerFetch<ConversationDto>(
    `/api/client/im/conversations/${conversationId}/transfer`,
    { method: 'POST' },
  );
}

/** 评价一条带 faq_id 的 AI 回复。同一消息重复提交会覆盖。 */
export function submitFaqFeedback(messageId: string, helpful: boolean) {
  return customerFetch<null>(`/api/client/im/messages/${messageId}/faq-feedback`, {
    method: 'POST',
    body: JSON.stringify({ helpful }),
  });
}

/** 评价普通 AI 回复，返回服务器首次保留的结果；FAQ 沿用原评价接口。 */
export function submitMessageFeedback(conversationId: string, messageId: string, value: MessageFeedback) {
  return customerFetch<MessageFeedback>(
    `/api/client/im/conversations/${encodeURIComponent(conversationId)}/messages/${encodeURIComponent(messageId)}/feedback`,
    { method: 'POST', body: JSON.stringify({ value }) },
  );
}

export function issueTicket() {
  return customerFetch<TicketDto>('/api/client/im/ws-ticket', { method: 'POST' });
}
