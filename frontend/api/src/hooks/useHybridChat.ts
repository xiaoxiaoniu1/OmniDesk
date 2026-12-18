import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  issueTicket,
  listMessages,
  openConversation,
  submitMessageFeedback,
  transferToHuman as requestTransfer,
} from '../im/api';
import {
  completeUpload,
  initiateUpload,
  MAX_IMAGE_COUNT,
  MAX_VIDEO_COUNT,
  uploadFile,
  validateMediaFile,
  type Attachment,
  type UploadGrant,
} from '../im/attachments';
import { ImConnection } from '../im/connection';
import {
  cursorAfter,
  numberOf,
  payloadOf,
  randomId,
  textOf,
  type ConversationDto,
  type FaqCardDto,
  type ImEvent,
  type MessageDto,
  type MessageFeedback,
} from '../im/protocol';
import type { ChatMessage, MessageRole, SessionMode } from '../types/chat';

export type ReplyScene = 'logistics' | 'refund' | 'faq';

export type UiAttachment = Attachment;

interface DirectUploadTask {
  conversationId: string;
  clientMsgId: string;
  localKey: string;
  previewUrl: string;
  file: File;
  grant?: UploadGrant;
  attachment?: UiAttachment;
  /** 是否已按选图顺序轮到提交。未轮到前遇重连不得抢发，避免乱序或重复提交。 */
  dispatched: boolean;
  controller: AbortController;
}

/** 只在前台渲染使用。seq 和 clientMsgId 用来和服务器去重，不展示。 */
export interface UiMessage extends ChatMessage {
  scene?: ReplyScene;
  attachments?: UiAttachment[];
  seq?: number;
  clientMsgId?: string;
  generationId?: string;
  /** 当轮模型生成的累计思考。服务端不落库，当前页面会话内由流式占位继承保留 */
  reasoning?: string;
  /** 当轮流式生成起始时间戳，仅在前台内存计算思考用时 */
  thinkStartedAt?: number;
  /** 当轮思考耗时（秒），在首个正文分片到达或生成结束时锁定 */
  thinkTime?: number;
  /** 服务端下发的 FAQ 列表卡片 */
  card?: FaqCardDto;
  /** 服务端消息类型（例如 WELCOME、CARD、TEXT），用于区分欢迎语与普通 AI 回复 */
  messageType?: string;
  /** 助手回复的生成状态，用于识别系统异常兜底。 */
  aiReplyStatus?: string;
  /** 用户点的是哪个 FAQ；重连重发时用它发 faq.select 而不是 message.send */
  faqId?: string;
  /** FAQ 答案的详细步骤；“展开讲讲”用 */
  detail?: string;
  /** 普通 AI 回复的评价；历史、实时事件与提交结果都以服务器为准。 */
  feedback?: MessageFeedback;
}

/**
 * 客户只有一个对话框，对应服务端的一场大会话。
 * 没有会话列表，也不能新建。上滑用 before_seq 把更早的历史接在前面。
 */
export interface ChatThread {
  key: string;
  mode: SessionMode;
  sessionId?: string;
  messages: UiMessage[];
  /** 已经连续落到本地的最大 seq。同步命令把它当作 last_received_seq。 */
  lastSeq: number;
  /** 本次打开对话后，新入列的助手和人工客服消息总数。 */
  incomingReplyCount: number;
  /** 大会话里还有更早的消息。上滑加载用它决定要不要再请求。 */
  hasMore: boolean;
  historyReady: boolean;
  generationId?: string;
}

/** 本地兜底欢迎语，仅在服务端会话初始化失败时展示；正常情况下由服务端先下发 WELCOME 消息，再下发 FAQ 卡片。 */
const GREETING =
  '您好，欢迎使用飞书智能客服！我可以为您解答飞书消息沟通、云文档协作、日历与视频会议、多维表格、审批流程等产品使用与账号配置问题。请直接输入您的问题或点击下方常见问题，如需人工协助也可随时转接人工客服。';
const PAGE_SIZE = 50;
/** 初始化失败或断线时 8 秒重试/刷新；WebSocket 在线且历史就绪后拉长兜底轮询周期至 60 秒 */
const POLL_TICK_MS = 8000;
const ONLINE_FALLBACK_POLL_MS = 60000;
const AI_ERROR_STATUSES = new Set(['MODEL_TIMEOUT', 'MODEL_ERROR', 'RETRIEVAL_ERROR']);

function roleOf(senderType: string): MessageRole {
  if (senderType === 'CUSTOMER') return 'user';
  if (senderType === 'STAFF') return 'staff';
  if (senderType === 'AI') return 'ai';
  return 'system';
}

/**
 * 人工小会话被坐席结束或到期后，服务端会把模式报成 CLOSED。
 * 大会话还在，输入要回到助手，不能停在“会话已结束”。
 */
function customerMode(mode: SessionMode): SessionMode {
  return mode === 'CLOSED' ? 'AI_AGENT' : mode;
}

function greeting(): UiMessage {
  return {
    id: 'greet_local',
    role: 'ai',
    content: GREETING,
    timestamp: Date.now(),
    status: 'success',
  };
}

type IncomingMessage = Pick<MessageDto, 'message_id' | 'sender_type' | 'content' | 'server_time'> & Partial<MessageDto>;

function fromDto(message: IncomingMessage): UiMessage {
  return {
    id: message.message_id,
    role: roleOf(message.sender_type),
    content: message.content,
    attachments: message.attachments,
    timestamp: message.server_time,
    status: 'success',
    seq: message.seq ?? undefined,
    clientMsgId: message.client_msg_id || undefined,
    generationId: message.source_generation_id || undefined,
    faqId: message.faq_id || undefined,
    detail: message.detail || undefined,
    aiReplyStatus: message.ai_reply_status ?? undefined,
    feedback: message.feedback === 'UP' || message.feedback === 'DOWN' ? message.feedback : undefined,
    sources: message.sources?.map((source) => ({
      key: source.url,
      title: source.title,
      description: source.url,
    })),
    card: message.card,
    messageType: message.message_type || undefined,
  };
}

function withoutDeltas(messages: UiMessage[]) {
  return messages.filter((message) => !message.id.startsWith('delta_'));
}

function oldestSeq(messages: UiMessage[]) {
  const seqs = messages.map((message) => message.seq).filter((seq): seq is number => seq != null && seq > 0);
  if (!seqs.length) return 0;
  return Math.min(...seqs);
}

/** 这一页如果满了，并且最老的序号还不是 1，大会话里就还有更早的记录。 */
function pageHasMore(messages: UiMessage[]) {
  const oldest = oldestSeq(messages);
  return messages.filter((message) => message.seq != null).length >= PAGE_SIZE && oldest > 1;
}

function mergeAttachments(existing?: UiAttachment[], incoming?: UiAttachment[]): UiAttachment[] | undefined {
  if (!incoming) return existing;
  if (!existing?.length) return incoming;
  return incoming.map((att, index) => {
    const prev = existing.find((item) => item.id === att.id) ?? existing[index];
    if (!prev || (!prev.localKey && !prev.previewUrl)) return att;
    return {
      ...att,
      ...(prev.localKey ? { localKey: prev.localKey } : {}),
      ...(prev.previewUrl ? { previewUrl: prev.previewUrl } : {}),
    };
  });
}

function computeThinkSeconds(startedAt?: number): number | undefined {
  if (!startedAt) return undefined;
  return Math.max(1, Math.round((Date.now() - startedAt) / 1000));
}

function mergeMessage(messages: UiMessage[], incoming: UiMessage): UiMessage[] {
  const match = (message: UiMessage) =>
    message.id === incoming.id
    || !!(incoming.clientMsgId && message.clientMsgId === incoming.clientMsgId)
    || !!(incoming.generationId && message.id === `delta_${incoming.generationId}`);
  const existing = messages.find(match);
  const keepReasoning = !incoming.aiReplyStatus || !AI_ERROR_STATUSES.has(incoming.aiReplyStatus);
  const reasoning = keepReasoning ? (incoming.reasoning ?? existing?.reasoning) : undefined;
  const thinkTime = keepReasoning
    ? (incoming.thinkTime ?? existing?.thinkTime ?? (reasoning ? computeThinkSeconds(existing?.thinkStartedAt) : undefined))
    : undefined;
  return [...messages.filter((message) => !match(message)), { ...existing, ...incoming,
    attachments: mergeAttachments(existing?.attachments, incoming.attachments),
    reasoning,
    thinkStartedAt: keepReasoning ? existing?.thinkStartedAt : undefined,
    thinkTime,
    aiReplyStatus: incoming.aiReplyStatus ?? existing?.aiReplyStatus,
    feedback: incoming.feedback ?? existing?.feedback,
  }];
}

function compareMessageOrder(left: UiMessage, right: UiMessage) {
  return left.seq != null && right.seq != null
    ? left.seq - right.seq
    : left.seq != null ? -1 : right.seq != null ? 1 : left.timestamp - right.timestamp;
}

function orderMessages(messages: UiMessage[]): UiMessage[] {
  for (let index = 1; index < messages.length; index += 1) {
    if (compareMessageOrder(messages[index - 1], messages[index]) > 0) {
      return [...messages].sort(compareMessageOrder);
    }
  }
  return messages;
}

/**
 * 客户聊天。进来就是这一场大会话，上滑加载更早的消息。
 * 实时消息按 seq 接上；断线后用 conversation.sync 从 lastSeq 补。
 */
export function useHybridChat() {
  const threadRef = useRef<ChatThread | null>(null);
  const connectionRef = useRef<ImConnection | null>(null);
  const onlineRef = useRef(false);
  const lastOpenSyncAt = useRef(0);
  const seenEvents = useRef(new Set<string>());
  const buffer = useRef(new Map<number, UiMessage>());
  const syncing = useRef(0);
  const syncRounds = useRef(0);
  const syncCursor = useRef(0);
  const delivered = useRef(0);
  const readSent = useRef(0);
  const readTimer = useRef(0);
  const pendingSend = useRef(new Map<string, string>());
  const sendTimers = useRef(new Map<string, number>());
  const directUploads = useRef(new Map<string, DirectUploadTask>());
  const blobUrls = useRef(new Set<string>());
  const loadingOlder = useRef(false);
  const transferringRef = useRef(false);
  const [thread, setThread] = useState<ChatThread | null>(null);
  const [online, setOnline] = useState(false);
  const [transferring, setTransferring] = useState(false);

  const commit = (next: ChatThread) => {
    threadRef.current = next;
    setThread(next);
  };

  const patch = (recipe: (current: ChatThread) => ChatThread) => {
    if (!threadRef.current) return;
    commit(recipe(threadRef.current));
  };

  const advance = (seq: number, incoming?: UiMessage) => {
    const current = threadRef.current;
    if (!current || seq !== current.lastSeq + 1) return;
    let cursor = seq;
    const received = incoming ? [incoming] : [];
    while (buffer.current.has(cursor + 1)) {
      const next = buffer.current.get(cursor + 1)!;
      buffer.current.delete(cursor + 1);
      received.push(next);
      cursor += 1;
    }
    patch((item) => {
      const finishedCurrentGen = received.some(
        (message) => message.role === 'ai' && message.generationId && message.generationId === item.generationId,
      );
      return {
        ...item,
        lastSeq: cursor,
        generationId: finishedCurrentGen ? undefined : item.generationId,
        incomingReplyCount: item.incomingReplyCount + received.filter(
          (message) => message.role === 'ai' || message.role === 'staff',
        ).length,
        messages: received.reduce(
          (messages, next) => mergeMessage(messages, next),
          incoming ? item.messages.filter((message) => message.id !== 'greet_local') : item.messages,
        ),
      };
    });
    syncRounds.current = 0;
    ackDelivered(cursor);
    scheduleRead();
  };

  const takeMessage = (incoming: UiMessage) => {
    const current = threadRef.current;
    if (!current || incoming.seq == null) return;
    const seq = incoming.seq;
    const exists = current.messages.some(
      (message) => message.id === incoming.id || (incoming.clientMsgId && message.clientMsgId === incoming.clientMsgId),
    );
    if (exists) {
      patch((item) => ({
        ...item,
        messages: mergeMessage(item.messages, incoming),
      }));
      if (seq === current.lastSeq + 1) advance(seq);
      else if (seq > current.lastSeq) beginSync();
      return;
    }
    if (seq <= current.lastSeq) {
      return;
    }
    if (seq > current.lastSeq + 1) {
      buffer.current.set(seq, incoming);
      beginSync();
      return;
    }
    advance(seq, incoming);
  };

  const beginSync = () => {
    const current = threadRef.current;
    if (!current?.historyReady || !onlineRef.current || syncing.current) return;
    syncRounds.current += 1;
    syncCursor.current = current.lastSeq;
    const timer = window.setTimeout(() => {
      syncing.current = 0;
      retrySync();
    }, 8000);
    syncing.current = timer;
    connectionRef.current?.send({
      type: 'conversation.sync',
      conversation_id: current.key,
      payload: { last_received_seq: current.lastSeq },
    });
  };

  const endSync = () => {
    if (syncing.current) window.clearTimeout(syncing.current);
    syncing.current = 0;
  };

  const retrySync = () => {
    if (syncing.current) return;
    const delay = Math.min(1000 * 2 ** Math.min(syncRounds.current - 1, 5), 30000);
    syncing.current = window.setTimeout(() => {
      syncing.current = 0;
      beginSync();
    }, delay);
  };

  const ackDelivered = (seq: number) => {
    const current = threadRef.current;
    if (!current || !onlineRef.current || seq <= 0 || delivered.current >= seq) return;
    delivered.current = seq;
    connectionRef.current?.send({
      type: 'message.delivery_ack',
      conversation_id: current.key,
      payload: { delivered_seq: seq },
    });
  };

  const scheduleRead = () => {
    window.clearTimeout(readTimer.current);
    readTimer.current = window.setTimeout(() => {
      if (!onlineRef.current || document.visibilityState !== 'visible' || !document.hasFocus()) return;
      const current = threadRef.current;
      if (!current?.historyReady) return;
      const seq = current.lastSeq;
      if (seq <= 0 || readSent.current >= seq) return;
      readSent.current = seq;
      connectionRef.current?.send({
        type: 'conversation.read',
        conversation_id: current.key,
        payload: { read_seq: seq },
      });
    }, 300);
  };

  const failSend = (requestId: string | undefined, message = '发送失败') => {
    const clientMsgId = requestId ? pendingSend.current.get(requestId) : undefined;
    if (!requestId || !clientMsgId) return;
    pendingSend.current.delete(requestId);
    window.clearTimeout(sendTimers.current.get(requestId));
    sendTimers.current.delete(requestId);
    const failed = threadRef.current?.messages.find((item) => item.clientMsgId === clientMsgId);
    const failedFaqId = failed?.faqId;
    const faqStale = message.includes('问题已更新') && Boolean(failedFaqId);
    patch((current) => {
      let marked = false;
      const messages = current.messages.map((item) => {
        if (item.clientMsgId !== clientMsgId || item.seq != null) return item;
        marked = true;
        return { ...item, status: 'error' as const };
      });
      if (!marked) return current;
      // FAQ 已下架/更新：把卡片里这一条一并拿掉，常驻快捷条也会重新拉取，并给出系统提示。
      // 普通发送失败仅通过消息自身的 error 状态与重试按钮提示，不额外插入残留系统消息。
      if (faqStale && failedFaqId) {
        for (let index = 0; index < messages.length; index++) {
          const card = messages[index].card;
          if (!card || !Array.isArray(card.items)) continue;
          messages[index] = {
            ...messages[index],
            card: { ...card, items: card.items.filter((item) => item.faq_id !== failedFaqId) },
          };
        }
        messages.push({
          id: `err_${randomId()}`,
          role: 'system',
          content: message || '该问题已更新，请重新选择',
          timestamp: Date.now(),
        });
      }
      return { ...current, messages };
    });
  };

  const applyConversation = (conversation: ConversationDto, keepMessages: boolean) => {
    const mode = customerMode(conversation.mode);
    if (!keepMessages || !threadRef.current) {
      return;
    }
    patch((current) => ({
      ...current,
      mode,
      sessionId: conversation.session_id,
      generationId: mode === 'AI_AGENT' ? current.generationId : undefined,
      messages: mode === 'AI_AGENT' ? current.messages : withoutDeltas(current.messages),
    }));
    if (conversation.last_seq > threadRef.current.lastSeq) beginSync();
  };

  const onEvent = (event: ImEvent) => {
    if (event.event_id) {
      if (seenEvents.current.has(event.event_id)) return;
      seenEvents.current.add(event.event_id);
      if (seenEvents.current.size > 2000) seenEvents.current.clear();
    }
    const payload = payloadOf(event);
    const current = threadRef.current;
    const key = event.conversation_id || '';
    if (event.type === 'error') {
      const message = textOf(payload.msg) || '发送失败';
      failSend(event.request_id, message);
      if (key && current && key === current.key && message.includes('重新同步')) {
        endSync();
        beginSync();
      }
      return;
    }
    if (!current || (key && key !== current.key)) return;
    if (event.type === 'message.accepted') {
      const clientMsgId = textOf(payload.client_msg_id);
      const messageId = textOf(payload.message_id);
      for (const [requestId, id] of pendingSend.current) {
        if (id !== clientMsgId) continue;
        pendingSend.current.delete(requestId);
        window.clearTimeout(sendTimers.current.get(requestId));
        sendTimers.current.delete(requestId);
      }
      if (clientMsgId) directUploads.current.delete(clientMsgId);
      const seq = numberOf(payload.seq);
      const generationId = textOf(payload.generation_id);
      const matched = current.messages.some((message) => message.clientMsgId === clientMsgId);
      patch((item) => {
        const messages = item.messages.map((message) =>
          message.clientMsgId === clientMsgId
            ? {
                ...message,
                id: messageId || message.id,
                seq,
                status: 'success' as const,
                timestamp: numberOf(payload.server_time) || message.timestamp,
              }
            : message,
        );
        const alreadyReplied = messages.some(
          (message) => message.role === 'ai' && message.generationId === generationId && message.seq != null,
        );
        // 用户在助手思考中途补充消息触发新 generation_id 时，平滑承接上一轮已展示的进度与起始时间
        const previousDelta = generationId
          ? messages.find((message) => message.id.startsWith('delta_') && message.id !== `delta_${generationId}` && message.status === 'updating')
          : undefined;
        const cleanedMessages = generationId
          ? messages.filter((message) => !message.id.startsWith('delta_') || message.id === `delta_${generationId}`)
          : messages;
        if (
          generationId &&
          item.mode === 'AI_AGENT' &&
          !alreadyReplied &&
          !cleanedMessages.some((message) => message.id === `delta_${generationId}`)
        ) {
          cleanedMessages.push({
            id: `delta_${generationId}`,
            role: 'ai',
            content: '',
            reasoning: previousDelta?.reasoning,
            thinkStartedAt: previousDelta?.thinkStartedAt ?? Date.now(),
            timestamp: Date.now(),
            status: 'updating',
            generationId,
          });
        }
        return { ...item, messages: cleanedMessages, generationId: generationId || item.generationId };
      });
      if (matched && seq === (threadRef.current?.lastSeq ?? 0) + 1) advance(seq);
      else if (seq > (threadRef.current?.lastSeq ?? 0)) beginSync();
      return;
    }
    if (event.type === 'message.created') {
      takeMessage(fromDto(payload as unknown as MessageDto));
      return;
    }
    if (event.type === 'ai.message.delta') {
      const generationId = textOf(payload.generation_id);
      if (current.mode !== 'AI_AGENT' || !generationId) return;
      const text = textOf(payload.text);
      const reasoning = textOf(payload.reasoning);
      patch((item) => {
        if (item.mode !== 'AI_AGENT') return item;
        // 已有另一轮进行中的生成时忽略旧分片；若刷新/重连后尚未记录 generationId，则按当前分片补建占位气泡
        if (item.generationId && item.generationId !== generationId) return item;
        const alreadyReplied = item.messages.some(
          (message) => message.role === 'ai' && message.generationId === generationId && message.seq != null,
        );
        if (alreadyReplied) return item;
        const deltaId = `delta_${generationId}`;
        const hasPlaceholder = item.messages.some((message) => message.id === deltaId);
        if (hasPlaceholder) {
          return {
            ...item,
            generationId: item.generationId || generationId,
            messages: item.messages.map((message) => {
              if (message.id !== deltaId) return message;
              const nextContent = text || message.content;
              const nextReasoning = reasoning || message.reasoning;
              const nextThinkTime = message.thinkTime ?? (
                nextContent && nextReasoning ? computeThinkSeconds(message.thinkStartedAt) : undefined
              );
              return {
                ...message,
                content: nextContent,
                reasoning: nextReasoning,
                thinkTime: nextThinkTime,
                status: 'updating',
              };
            }),
          };
        }
        const cleaned = item.messages.filter(
          (message) => !message.id.startsWith('delta_') && message.id !== 'greet_local',
        );
        const now = Date.now();
        return {
          ...item,
          generationId: item.generationId || generationId,
          messages: [
            ...cleaned,
            {
              id: deltaId,
              role: 'ai',
              content: text,
              reasoning: reasoning || undefined,
              thinkStartedAt: now,
              timestamp: now,
              status: 'updating',
              generationId,
            },
          ],
        };
      });
      return;
    }
    if (event.type === 'ai.message.finish') {
      const generationId = textOf(payload.generation_id);
      const finishSeq = numberOf(payload.seq);
      const awaitingMessage = finishSeq > current.lastSeq;
      patch((item) => ({
        ...item,
        generationId: !awaitingMessage && item.generationId === generationId ? undefined : item.generationId,
        messages: item.messages.flatMap((message) => {
          if (message.id !== `delta_${generationId}`) return [message];
          const thinkTime = message.thinkTime ?? (
            message.reasoning ? computeThinkSeconds(message.thinkStartedAt) : undefined
          );
          // Outbox 重试可能先投递 finish；正式消息补齐前保留占位、进度和生成 ID，由 message.created 合并。
          if (awaitingMessage) return [{ ...message, thinkTime }];
          // 没有待补齐的正式消息时，才清理已结束的空占位。
          if (!message.content.trim() && !message.card) return [];
          return [{ ...message, status: 'success' as const, thinkTime }];
        }),
      }));
      if (awaitingMessage) beginSync();
      return;
    }
    if (event.type === 'conversation.updated') {
      const mode = customerMode(textOf(payload.mode) as SessionMode);
      patch((item) => ({
        ...item,
        mode: mode || item.mode,
        sessionId: textOf(payload.session_id) || item.sessionId,
        generationId: mode === 'AI_AGENT' ? item.generationId : undefined,
        messages: mode === 'AI_AGENT' ? item.messages : withoutDeltas(item.messages),
      }));
      return;
    }
    if (event.type === 'conversation.sync.complete') {
      endSync();
      const watermark = numberOf(payload.watermark);
      const hasMore = payload.has_more === true;
      const latest = threadRef.current;
      if (latest && (hasMore || latest.lastSeq < watermark)) {
        if (latest.lastSeq > syncCursor.current) beginSync();
        else retrySync();
      } else {
        syncRounds.current = 0;
      }
    }
  };

  const onStatus = (nextOnline: boolean) => {
    onlineRef.current = nextOnline;
    setOnline(nextOnline);
    if (!nextOnline) {
      endSync();
      // 断线前的已读请求可能未到服务端，重连后允许幂等重报。
      readSent.current = 0;
      return;
    }
    const current = threadRef.current;
    if (!current?.historyReady) return;
    syncRounds.current = 0;
    scheduleRead();
    // 1. 重连后把还没拿到 seq 的自己的消息用同一个 client_msg_id 再发一次（直传中或尚未按序轮到提交的文件等批次自行提交）
    for (const message of current.messages) {
      if (message.role === 'user' && message.clientMsgId && message.seq == null && message.status !== 'error') {
        const direct = directUploads.current.get(message.clientMsgId);
        if (direct && (!direct.attachment || !direct.dispatched)) continue;
        submit(message);
      }
    }
    beginSync();
    lastOpenSyncAt.current = Date.now();
    void openConversation()
      .then((conversation) => applyConversation(conversation, true))
      .catch(() => undefined);
  };

  useEffect(() => {
    const connection = new ImConnection(issueTicket, (event) => onEvent(event), onStatus);
    connectionRef.current = connection;
    let stopped = false;
    let hydrating = false;
    // 打开唯一的大会话，再拉最新一页。更早的等上滑。失败时 historyReady 仍是 false，轮询会再试。
    const hydrate = async () => {
      if (hydrating) return;
      hydrating = true;
      try {
        lastOpenSyncAt.current = Date.now();
        const conversation = await openConversation();
        const page = await listMessages(conversation.conversation_id);
        if (stopped) return;
        const messages = page.map(fromDto);
        const lastSeq = cursorAfter(messages.map((message) => message.seq ?? 0).filter((seq) => seq > 0));
        commit({
          key: conversation.conversation_id,
          mode: customerMode(conversation.mode),
          sessionId: conversation.session_id,
          messages: messages.length ? messages : [greeting()],
          lastSeq,
          incomingReplyCount: 0,
          hasMore: messages.length ? pageHasMore(messages) : false,
          historyReady: true,
        });
        readSent.current = Math.max(readSent.current, conversation.self_read_seq);
        scheduleRead();
        if (onlineRef.current) beginSync();
      } finally {
        hydrating = false;
      }
    };
    const poll = window.setInterval(() => {
      // 1. 第一次没打开成功时整页重试。已经有历史时只刷新模式和小会话，不把上滑加载的记录清掉
      if (!threadRef.current?.historyReady) {
        void hydrate().catch(() => undefined);
        return;
      }
      // 2. WebSocket 在线时实时推送已覆盖模式变更，拉长 HTTP 兜底轮询周期，减轻后端压力
      if (onlineRef.current && Date.now() - lastOpenSyncAt.current < ONLINE_FALLBACK_POLL_MS) {
        return;
      }
      lastOpenSyncAt.current = Date.now();
      void openConversation()
        .then((conversation) => applyConversation(conversation, true))
        .catch(() => undefined);
    }, POLL_TICK_MS);
    // 切回聊天页时补查已读水位线，避免等到下一条消息才上报。
    const resumeRead = () => {
      if (document.visibilityState === 'visible') scheduleRead();
    };
    document.addEventListener('visibilitychange', resumeRead);
    window.addEventListener('focus', resumeRead);
    void (async () => {
      try {
        await hydrate();
      } catch (error) {
        const message = error instanceof Error ? error.message : '暂时连不上客服';
        commit({
          key: '',
          mode: 'AI_AGENT',
          messages: [
            greeting(),
            { id: `err_${randomId()}`, role: 'system', content: message, timestamp: Date.now() },
          ],
          lastSeq: 0,
          incomingReplyCount: 0,
          hasMore: false,
          historyReady: false,
        });
      }
      if (!stopped) connection.start();
    })();
    return () => {
      stopped = true;
      window.clearInterval(poll);
      window.clearTimeout(readTimer.current);
      endSync();
      document.removeEventListener('visibilitychange', resumeRead);
      window.removeEventListener('focus', resumeRead);
      connection.stop();
      sendTimers.current.forEach(timer => window.clearTimeout(timer));
      sendTimers.current.clear();
      directUploads.current.forEach(task => task.controller.abort());
      directUploads.current.clear();
      blobUrls.current.forEach(url => URL.revokeObjectURL(url));
      blobUrls.current.clear();
    };
    // 连接只建一次。事件处理读的是 ref，不需要跟着渲染重建。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, []);

  const loadOlder = useCallback(async () => {
    const current = threadRef.current;
    if (!current?.historyReady || !current.hasMore || loadingOlder.current) return;
    const before = oldestSeq(current.messages);
    if (before <= 1) {
      patch((item) => ({ ...item, hasMore: false }));
      return;
    }
    loadingOlder.current = true;
    try {
      // 1. before_seq 不含本身。服务端返回的这一页仍然按 seq 从小到大
      const page = await listMessages(current.key, before);
      const older = page.map(fromDto);
      patch((item) => {
        const rest = item.messages.filter((message) => message.id !== 'greet_local');
        return {
          ...item,
          messages: older.reduce(mergeMessage, rest),
          hasMore: pageHasMore(older),
        };
      });
    } finally {
      loadingOlder.current = false;
    }
  }, []);

  const submit = (message: UiMessage) => {
    const current = threadRef.current;
    if (!current || !message.clientMsgId) return;
    for (const [requestId, clientMsgId] of pendingSend.current) {
      if (clientMsgId !== message.clientMsgId) continue;
      pendingSend.current.delete(requestId);
      window.clearTimeout(sendTimers.current.get(requestId));
      sendTimers.current.delete(requestId);
    }
    const requestId = connectionRef.current?.send(
      message.faqId
        ? {
            type: 'faq.select',
            conversation_id: current.key,
            payload: { faq_id: message.faqId, client_msg_id: message.clientMsgId },
          }
        : {
            type: 'message.send',
            conversation_id: current.key,
            payload: {
              client_msg_id: message.clientMsgId,
              content: message.content,
              attachment_ids: message.attachments?.map(file => file.id),
            },
          },
    );
    if (requestId) {
      pendingSend.current.set(requestId, message.clientMsgId);
      sendTimers.current.set(requestId, window.setTimeout(() => failSend(requestId), 30000));
    }
  };

  const send = useCallback((text: string, options?: { deep?: boolean; attachments?: UiAttachment[] }) => {
    const content = text.trim();
    const current = threadRef.current;
    if ((!content && !options?.attachments?.length) || !current?.historyReady || current.mode === 'CLOSED') return false;
    const clientMsgId = randomId();
    const optimistic: UiMessage = {
      id: clientMsgId, clientMsgId, role: 'user', content, timestamp: Date.now(),
      status: 'loading', attachments: options?.attachments,
    };
    patch(item => ({ ...item, messages: [...item.messages.filter(message => message.id !== 'greet_local'), optimistic] }));
    submit(optimistic);
    return true;
  }, []);

  const uploadDirectTask = async (task: DirectUploadTask): Promise<UiAttachment | null> => {
    if (task.attachment) return task.attachment;
    const controller = new AbortController();
    task.controller = controller;
    try {
      const hadGrant = Boolean(task.grant);
      const grant = task.grant ?? await initiateUpload(task.conversationId, task.file);
      if (controller.signal.aborted) return null;
      task.grant = grant;
      // 重试时先核实七牛云是否已收到对象，避免重复上传大文件。
      let uploaded = hadGrant ? await completeUpload(grant.id).catch(() => undefined) : undefined;
      if (!uploaded) {
        try {
          await uploadFile(grant, task.file, () => undefined, controller.signal);
          uploaded = await completeUpload(grant.id);
        } catch (error) {
          // 上传响应丢失时仅核实一次对象状态，成功则直接复用结果，避免重复调用 completeUpload
          uploaded = await completeUpload(grant.id).catch(() => {
            throw error;
          });
        }
      }
      if (controller.signal.aborted) return null;
      const readyAttachment: UiAttachment = {
        ...uploaded,
        localKey: task.localKey,
        previewUrl: task.previewUrl,
      };
      task.attachment = readyAttachment;
      patch((item) => ({
        ...item,
        messages: item.messages.map((message) =>
          message.clientMsgId === task.clientMsgId
            ? { ...message, attachments: [readyAttachment] }
            : message,
        ),
      }));
      return readyAttachment;
    } catch {
      if (!controller.signal.aborted) {
        patch((item) => ({
          ...item,
          messages: item.messages.map((message) =>
            message.clientMsgId === task.clientMsgId && message.seq == null
              ? { ...message, status: 'error' as const }
              : message,
          ),
        }));
      }
      return null;
    }
  };

  /** 选完图片/视频后直接上屏并发送：每个文件拆为独立消息，并行直传七牛云，按选择顺序依次发 WebSocket。 */
  const sendFiles = useCallback((files: File[]) => {
    if (!files.length) return false;
    const current = threadRef.current;
    if (!current?.historyReady || current.mode === 'CLOSED') return false;
    let imageCount = 0;
    let videoCount = 0;
    for (const file of files) {
      validateMediaFile(file);
      if (file.type.startsWith('image/')) imageCount += 1;
      else if (file.type.startsWith('video/')) videoCount += 1;
    }
    if (imageCount > MAX_IMAGE_COUNT) {
      throw new Error(`每次最多发送 ${MAX_IMAGE_COUNT} 张图片`);
    }
    if (videoCount > MAX_VIDEO_COUNT) {
      throw new Error(`每次最多发送 ${MAX_VIDEO_COUNT} 个视频`);
    }
    const now = Date.now();
    const tasks: DirectUploadTask[] = [];
    const optimisticMessages: UiMessage[] = [];
    files.forEach((file, index) => {
      const clientMsgId = randomId();
      const localKey = randomId();
      const previewUrl = URL.createObjectURL(file) || '';
      if (previewUrl) blobUrls.current.add(previewUrl);
      const task: DirectUploadTask = {
        conversationId: current.key,
        clientMsgId,
        localKey,
        previewUrl,
        file,
        dispatched: false,
        controller: new AbortController(),
      };
      directUploads.current.set(clientMsgId, task);
      tasks.push(task);
      optimisticMessages.push({
        id: clientMsgId,
        clientMsgId,
        role: 'user',
        content: '',
        timestamp: now + index,
        status: 'loading',
        attachments: [{
          id: localKey,
          localKey,
          previewUrl,
          name: file.name,
          mime: file.type,
          size: file.size,
        }],
      });
    });
    patch((item) => ({
      ...item,
      messages: [
        ...item.messages.filter((message) => message.id !== 'greet_local'),
        ...optimisticMessages,
      ],
    }));
    const uploads = tasks.map((task) => uploadDirectTask(task));
    void (async () => {
      for (let index = 0; index < tasks.length; index += 1) {
        const task = tasks[index];
        const attachment = await uploads[index];
        if (!attachment) continue;
        const latest = threadRef.current?.messages.find(
          (item) => item.clientMsgId === task.clientMsgId,
        );
        if (latest && latest.seq == null && latest.status !== 'error') {
          task.dispatched = true;
          submit(latest);
        }
      }
    })();
    return true;
  }, []);

  // 重试沿用原幂等号；若直发文件尚未上传成功则先补传，已上传的文件直接重发命令。
  const retrySend = useCallback((id: string) => {
    const message = threadRef.current?.messages.find(item => item.id === id);
    if (!message || message.status !== 'error') return;
    patch(item => ({ ...item, messages: item.messages.map(value => value.id === id ? { ...value, status: 'loading' } : value) }));
    const direct = message.clientMsgId ? directUploads.current.get(message.clientMsgId) : undefined;
    if (direct && !direct.attachment) {
      void uploadDirectTask(direct).then((attachment) => {
        if (!attachment) return;
        const latest = threadRef.current?.messages.find(item => item.clientMsgId === direct.clientMsgId);
        if (latest && latest.seq == null && latest.status !== 'error') {
          direct.dispatched = true;
          submit(latest);
        }
      });
      return;
    }
    if (direct) direct.dispatched = true;
    submit(message);
  }, []);

  /** 点击 FAQ 词条。客户问题先乐观上屏，服务端按 faq_id 取固定答案。 */
  const selectFaq = useCallback((question: string, faqId: string) => {
    const current = threadRef.current;
    if (!current?.historyReady || current.mode !== 'AI_AGENT') return false;
    const clientMsgId = randomId();
    const optimistic: UiMessage = {
      id: clientMsgId,
      clientMsgId,
      faqId,
      role: 'user',
      content: question,
      timestamp: Date.now(),
      status: 'loading',
    };
    patch((item) => ({
      ...item,
      messages: [...item.messages.filter((message) => message.id !== 'greet_local'), optimistic],
    }));
    submit(optimistic);
    return true;
  }, []);

  const transferToHuman = useCallback(async () => {
    const current = threadRef.current;
    if (!current?.historyReady || current.mode !== 'AI_AGENT' || transferringRef.current) return false;
    transferringRef.current = true;
    setTransferring(true);
    try {
      const updated = await requestTransfer(current.key);
      patch((item) => ({
        ...item,
        mode: customerMode(updated.mode),
        sessionId: updated.session_id || item.sessionId,
        generationId: undefined,
        messages: withoutDeltas(item.messages),
      }));
      return true;
    } catch (error) {
      const message = error instanceof Error ? error.message : '暂时无法转接';
      patch((item) => ({
        ...item,
        messages: [...item.messages, { id: `err_${randomId()}`, role: 'system', content: message, timestamp: Date.now() }],
      }));
      return false;
    } finally {
      transferringRef.current = false;
      setTransferring(false);
    }
  }, []);

  const feedback = useCallback(async (messageId: string, value: MessageFeedback) => {
    const current = threadRef.current;
    const message = current?.messages.find(item => item.id === messageId);
    if (!current || !message || message.role !== 'ai' || !message.seq || message.faqId || message.messageType === 'WELCOME') {
      throw new Error('只能评价已保存的智能助手回复');
    }
    if (message.feedback) return message.feedback;
    const saved = await submitMessageFeedback(current.key, messageId, value);
    if (saved !== 'UP' && saved !== 'DOWN') throw new Error('评价结果无效，请稍后重试');
    patch(item => item.key !== current.key ? item : ({
      ...item,
      messages: item.messages.map(row => row.id === messageId ? { ...row, feedback: saved } : row),
    }));
    return saved;
  }, []);

  /** FAQ 评价成功后同步回写本地消息态，避免列表重绘或上滑翻页后丢失当次评价图标。 */
  const cacheFaqFeedback = useCallback((messageId: string, value: MessageFeedback) => {
    patch(item => ({
      ...item,
      messages: item.messages.map(row => row.id === messageId ? { ...row, feedback: value } : row),
    }));
  }, []);

  const active = useMemo(
    () => (thread ? { ...thread, messages: orderMessages(thread.messages) } : null),
    [thread],
  );

  return {
    active,
    online,
    hasMore: thread?.hasMore ?? false,
    loadOlder,
    send,
    sendFiles,
    retrySend,
    selectFaq,
    transferring,
    transferToHuman,
    feedback,
    cacheFaqFeedback,
  };
}
