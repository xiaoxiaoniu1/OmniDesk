import { listMessages, mediaPreview, type ConversationDto } from './imClient';

export interface ConversationSummary {
  preview: string;
  latestCustomerSeq: number;
  latestCustomerAt: number;
  unreadCount: number;
  lastSeq: number;
  selfReadSeq: number;
  /** 只缓存未读客户消息的序号，已读推进后即可移除。 */
  unreadSeqs: number[];
}

/** 用现有分页历史计算卡片摘要。增量只查新消息，不把序号差当作未读条数。 */
export async function loadConversationSummary(
  conversation: ConversationDto,
  previous?: ConversationSummary,
): Promise<ConversationSummary> {
  const lastSeq = conversation.last_seq;
  const selfReadSeq = conversation.self_read_seq;
  const cached = previous && previous.lastSeq <= lastSeq && previous.selfReadSeq <= selfReadSeq
    ? previous : undefined;
  const unread = new Set(cached?.unreadSeqs.filter((seq) => seq > selfReadSeq) ?? []);
  let latestCustomerSeq = cached?.latestCustomerSeq ?? 0;
  let latestCustomerAt = cached?.latestCustomerAt ?? 0;
  let preview = cached?.preview ?? '暂无客户消息';
  let beforeSeq = lastSeq + 1;

  // 首次至少找到最新客户消息，并覆盖全部未读范围；之后只补缓存水位以后的消息。
  while (beforeSeq > 1 && (!cached || beforeSeq > cached.lastSeq + 1)) {
    const messages = await listMessages(conversation.conversation_id, beforeSeq);
    if (!messages.length) break;
    let oldestSeq = beforeSeq;
    for (const message of messages) {
      if (message.seq <= 0 || message.seq >= beforeSeq) continue;
      oldestSeq = Math.min(oldestSeq, message.seq);
      if (message.sender_type !== 'CUSTOMER') continue;
      if (message.seq > selfReadSeq) unread.add(message.seq);
      if (message.seq > latestCustomerSeq) {
        latestCustomerSeq = message.seq;
        latestCustomerAt = message.server_time;
        preview = mediaPreview(message.content, message.attachments);
      }
    }
    if (oldestSeq === beforeSeq) throw new Error('消息历史未能继续加载');
    beforeSeq = oldestSeq;
    if (!cached && latestCustomerSeq > 0 && beforeSeq <= selfReadSeq) break;
  }

  return {
    preview, latestCustomerSeq, latestCustomerAt,
    unreadCount: unread.size, unreadSeqs: [...unread], lastSeq, selfReadSeq,
  };
}
