import { useEffect, useRef, useState } from 'react';
import type { ChatMessage, SessionMode } from './types';
import { loadConversationSummary, type ConversationSummary } from './conversationSummary';
import {
  claimConversation,
  closeConversation,
  ImConnection,
  listConversations,
  listMessages,
  listNotes,
  numberOf,
  payloadOf,
  randomId,
  requeueConversation,
  roleOf,
  textOf,
  type ConversationDto,
  type ImEvent,
  type MessageCardDto,
  type MessageDto,
  type MessageFeedback,
  type MessageSourceDto,
  type NoteDto,
} from './imClient';

export type QueueTab = 'active' | 'queue' | 'others' | 'closed';

export interface SeatConversation {
  key: string;
  /** 当前小会话 ID */
  sessionId: string;
  name: string;
  customerId: string;
  assignedStaffId: string;
  assignedStaffName: string;
  /** 已经点过接入，可以回复。待接入的还在接待中，但不能发消息 */
  accepted: boolean;
  preview: string;
  latestCustomerSeq: number;
  latestCustomerAt: number;
  unreadCount: number;
  tab: QueueTab;
  mode: SessionMode;
  modeLabel: string;
  lastSeq: number;
  selfReadSeq: number;
  /** 客户已读到的序号，用来给坐席自己发出的消息标已读或未读 */
  customerReadSeq: number;
  updatedAt: number;
}

export interface DeskMessage extends ChatMessage {
  attachments?: import('./imClient').AttachmentDto[];
  seq?: number;
  clientMsgId?: string;
  noteId?: string;
  messageType?: string;
  aiReplyStatus?: string;
  feedback?: MessageFeedback;
  detail?: string;
  faqId?: string;
  card?: MessageCardDto;
}

const MODE_LABEL: Record<SessionMode, string> = {
  AI_AGENT: '智能助手',
  QUEUEING: '排队中',
  HUMAN_AGENT: '接待中',
  CLOSED: '已结束',
};

/** 坐席去重集合上限，按插入顺序淘汰最旧项，防止长驻工作台内存持续增长。 */
const MAX_SEEN_EVENTS = 2000;
/** 坐席发送消息/备注超时时间，超时后标记失败而不是永久卡“发送中”。 */
const SEND_TIMEOUT_MS = 30_000;
/** 断线时 4 秒兜底轮询；WebSocket 在线时拉长至 30 秒，减少高频空刷。 */
const POLL_TICK_MS = 4000;
const ONLINE_FALLBACK_POLL_MS = 30_000;

function isUnauthorizedError(error: unknown): boolean {
  return (
    typeof error === 'object' &&
    error !== null &&
    'status' in error &&
    (error as { status?: unknown }).status === 401
  );
}

function hasServerSummary(item: ConversationDto): boolean {
  return (
    typeof item.latest_customer_seq === 'number' &&
    typeof item.unread_count === 'number'
  );
}

function customerName(customerId: string) {
  return `客户 ${customerId.slice(0, 8)}`;
}

/**
 * 没指定客服的排队进排队中。分给自己但还没接入的进接待中。
 * 别人已经接入的进其他人接待。没有接待人的旧数据仍算自己的接待中。
 */
function placeOf(item: ConversationDto, staffId?: string): { tab: QueueTab; accepted: boolean } | null {
  if (item.mode === 'CLOSED') return { tab: 'closed', accepted: false };
  if (item.mode === 'QUEUEING') {
    if (item.assigned_staff_id && staffId && item.assigned_staff_id === staffId) {
      return { tab: 'active', accepted: false };
    }
    if (item.assigned_staff_id) return null;
    return { tab: 'queue', accepted: false };
  }
  if (item.mode === 'HUMAN_AGENT') {
    const mine = !item.assigned_staff_id || !staffId || item.assigned_staff_id === staffId;
    return mine ? { tab: 'active', accepted: true } : { tab: 'others', accepted: false };
  }
  return null;
}

function toConversation(
  item: ConversationDto,
  staffId: string | undefined,
  summary?: ConversationSummary,
): SeatConversation | null {
  const place = placeOf(item, staffId);
  if (!place) return null;
  const serverSummary = hasServerSummary(item);
  const latestCustomerSeq = serverSummary
    ? (item.latest_customer_seq ?? 0)
    : (summary?.latestCustomerSeq ?? 0);
  const latestCustomerAt = serverSummary
    ? (item.latest_customer_at ?? 0)
    : (summary?.latestCustomerAt ?? 0);
  const preview = serverSummary
    ? latestCustomerSeq > 0
      ? (item.customer_preview || '暂无客户消息')
      : '暂无客户消息'
    : (summary?.preview ?? '消息加载中');
  const unreadCount = serverSummary
    ? item.self_read_seq >= latestCustomerSeq
      ? 0
      : Math.max(0, item.unread_count ?? 0)
    : (summary?.unreadSeqs.filter((seq) => seq > item.self_read_seq).length ?? 0);
  return {
    key: item.conversation_id,
    sessionId: item.session_id ?? '',
    name: customerName(item.customer_id),
    customerId: item.customer_id,
    assignedStaffId: item.assigned_staff_id ?? '',
    assignedStaffName: item.assigned_staff_name ?? '',
    accepted: place.accepted,
    tab: place.tab,
    preview,
    latestCustomerSeq,
    latestCustomerAt,
    unreadCount,
    mode: item.mode,
    modeLabel: MODE_LABEL[item.mode],
    lastSeq: item.last_seq,
    selfReadSeq: item.self_read_seq,
    customerReadSeq: item.peer_read_seq ?? 0,
    updatedAt: item.updated_at,
  };
}

/** HTTP 只更新会话状态，实时消息摘要和双方游标始终保留较新的值。 */
function mergeConversation(card: SeatConversation, previous?: SeatConversation): SeatConversation {
  if (!previous) return card;
  const selfReadSeq = Math.max(card.selfReadSeq, previous.selfReadSeq);
  const preferPrevious = previous.latestCustomerSeq > card.latestCustomerSeq
    || (previous.latestCustomerSeq === card.latestCustomerSeq
      && previous.latestCustomerSeq > 0
      && card.preview === '消息加载中');
  const latest = preferPrevious ? previous : card;
  const unreadCount = selfReadSeq >= latest.latestCustomerSeq
    ? 0
    : preferPrevious
      ? previous.unreadCount
      : card.unreadCount;
  return {
    ...card,
    preview: latest.preview,
    latestCustomerSeq: latest.latestCustomerSeq,
    latestCustomerAt: latest.latestCustomerAt,
    unreadCount,
    selfReadSeq,
    customerReadSeq: Math.max(card.customerReadSeq, previous.customerReadSeq),
    lastSeq: Math.max(card.lastSeq, previous.lastSeq),
  };
}

function toMessage(item: MessageDto): DeskMessage {
  return {
    id: item.message_id,
    role: roleOf(item.sender_type),
    content: item.content,
    attachments: 'attachments' in item ? item.attachments : undefined,
    timestamp: item.server_time,
    status: 'success',
    seq: item.seq,
    clientMsgId: item.client_msg_id || undefined,
    messageType: item.message_type || undefined,
    aiReplyStatus: item.ai_reply_status || undefined,
    feedback: item.feedback === 'UP' || item.feedback === 'DOWN' ? item.feedback : undefined,
    detail: item.detail || undefined,
    faqId: item.faq_id || undefined,
    sources: item.sources?.map((source) => ({
      key: source.url,
      title: source.title,
      description: source.url,
    })),
    card: item.card,
  };
}

function toNote(item: NoteDto): DeskMessage {
  return {
    id: item.note_id,
    noteId: item.note_id,
    role: 'staff',
    internal: true,
    content: item.content,
    attachments: 'attachments' in item ? item.attachments : undefined,
    timestamp: item.server_time,
    status: 'success',
  };
}

function mergeMessage(messages: DeskMessage[], incoming: DeskMessage): DeskMessage[] {
  const match = (message: DeskMessage) => message.id === incoming.id || !!(incoming.clientMsgId && message.clientMsgId === incoming.clientMsgId);
  const existing = messages.find(match);
  return [
    ...messages.filter((message) => !match(message)),
    {
      ...existing,
      ...incoming,
      internal: existing?.internal ?? incoming.internal,
      aiReplyStatus: incoming.aiReplyStatus ?? existing?.aiReplyStatus,
      feedback: incoming.feedback ?? existing?.feedback,
      sources: incoming.sources ?? existing?.sources,
      card: incoming.card ?? existing?.card,
      detail: incoming.detail ?? existing?.detail,
      faqId: incoming.faqId ?? existing?.faqId,
      messageType: incoming.messageType ?? existing?.messageType,
    },
  ];
}

function orderMessages(messages: DeskMessage[]): DeskMessage[] {
  const confirmed = messages.filter((message) => message.seq != null).sort((left, right) => left.seq! - right.seq!);
  const notes = messages.filter((message) => message.internal && message.seq == null).sort((left, right) => left.timestamp - right.timestamp);
  for (const note of notes) {
    const index = confirmed.findIndex((message) => message.timestamp > note.timestamp);
    confirmed.splice(index < 0 ? confirmed.length : index, 0, note);
  }
  return [...confirmed, ...messages.filter((message) => !message.internal && message.seq == null).sort((left, right) => left.timestamp - right.timestamp)];
}

/**
 * 坐席工作台的数据。列表来自 HTTP，消息和备注走同一条 WebSocket。
 * 排队会话谁都可以看，只有领取之后才能回复和写备注。
 */
export function useSeatDesk(staffId: string | undefined) {
  const conversationsRef = useRef<SeatConversation[]>([]);
  const bundlesRef = useRef<Record<string, DeskMessage[]>>({});
  const cursorRef = useRef<Record<string, number>>({});
  const readyRef = useRef(new Set<string>());
  const connectionRef = useRef<ImConnection | null>(null);
  const seenEvents = useRef(new Set<string>());
  const buffers = useRef(new Map<string, Map<number, DeskMessage>>());
  const syncing = useRef(new Map<string, number>());
  const syncRounds = useRef(new Map<string, number>());
  const syncCursors = useRef(new Map<string, number>());
  const delivered = useRef(new Map<string, number>());
  const readSent = useRef(new Map<string, number>());
  const pendingSend = useRef(new Map<string, { key: string; clientMsgId?: string; note?: boolean; noteContent?: string }>());
  const sendTimers = useRef(new Map<string, number>());
  const activeKeyRef = useRef('');
  const onlineRef = useRef(false);
  const authLostRef = useRef(false);
  const lastListSyncAt = useRef(0);
  const loadingHistory = useRef(new Set<string>());
  const listRefreshTimer = useRef(0);
  const listRevision = useRef(0);
  const listRequest = useRef<Promise<void> | null>(null);
  const actionRevisions = useRef(new Map<string, number>());
  const summaryCache = useRef(new Map<string, ConversationSummary>());
  const summaryQueue = useRef(new Map<string, ConversationDto>());
  const loadingSummaries = useRef(new Set<string>());
  const requestGeneration = useRef(0);

  const [conversations, setConversations] = useState<SeatConversation[]>([]);
  const [bundles, setBundles] = useState<Record<string, DeskMessage[]>>({});
  const [activeKey, setActiveKeyState] = useState('');
  const [online, setOnline] = useState(false);
  const [loading, setLoading] = useState(true);
  const [fault, setFault] = useState<string | null>(null);

  const commitConversations = (next: SeatConversation[]) => {
    conversationsRef.current = next;
    setConversations(next);
  };

  const commitBundles = (next: Record<string, DeskMessage[]>) => {
    bundlesRef.current = next;
    setBundles(next);
  };

  const setActiveKey = (key: string) => {
    activeKeyRef.current = key;
    setActiveKeyState(key);
    if (!readyRef.current.has(key)) void loadHistory(key);
    else scheduleRead(key);
  };

  const applySummary = (key: string, summary: ConversationSummary) => {
    commitConversations(conversationsRef.current.map((card) => {
      if (card.key !== key) return card;
      const selfReadSeq = Math.max(card.selfReadSeq, summary.selfReadSeq);
      const latest = summary.latestCustomerSeq >= card.latestCustomerSeq ? summary : card;
      // 每批先应用已经统计到的未读数，持续来消息时也能推进角标，再补新增范围。
      const unreadCount = summary.unreadSeqs.filter((seq) => seq > selfReadSeq).length;
      return {
        ...card,
        preview: latest.preview,
        latestCustomerSeq: latest.latestCustomerSeq,
        latestCustomerAt: latest.latestCustomerAt,
        unreadCount: selfReadSeq >= latest.latestCustomerSeq ? 0 : unreadCount,
        selfReadSeq,
        lastSeq: Math.max(card.lastSeq, summary.lastSeq),
      };
    }));
  };

  const drainSummaries = () => {
    // 每条会话只跑一个摘要请求，最多同时跑四条；慢会话不阻塞其他卡片。
    while (loadingSummaries.current.size < 4) {
      const entry = [...summaryQueue.current].find(([key]) => !loadingSummaries.current.has(key));
      if (!entry) return;
      const [key, item] = entry;
      summaryQueue.current.delete(key);
      const card = conversationsRef.current.find((row) => row.key === key);
      if (!card) continue;
      const previous = summaryCache.current.get(key);
      const snapshot = {
        ...item,
        last_seq: Math.max(item.last_seq, card.lastSeq, previous?.lastSeq ?? 0),
        self_read_seq: Math.max(item.self_read_seq, card.selfReadSeq, previous?.selfReadSeq ?? 0),
      };
      if (previous?.lastSeq === snapshot.last_seq && previous.selfReadSeq === snapshot.self_read_seq) {
        applySummary(key, previous);
        continue;
      }
      const generation = requestGeneration.current;
      loadingSummaries.current.add(key);
      void loadConversationSummary(snapshot, previous).then((summary) => {
        if (generation !== requestGeneration.current) return;
        const current = conversationsRef.current.find((row) => row.key === key);
        const selfReadSeq = Math.max(summary.selfReadSeq, current?.selfReadSeq ?? 0);
        const unreadSeqs = summary.unreadSeqs.filter((seq) => seq > selfReadSeq);
        const next = { ...summary, selfReadSeq, unreadSeqs, unreadCount: unreadSeqs.length };
        summaryCache.current.set(key, next);
        // 仅回写摘要，不恢复已经移除的会话，也不覆盖操作后的接待状态。
        if (!current) return;
        applySummary(key, next);
        if (current.lastSeq > next.lastSeq) summaryQueue.current.set(key, item);
      }).catch((error: unknown) => {
        if (generation !== requestGeneration.current) return;
        setFault(error instanceof Error ? error.message : '加载会话摘要失败');
        if (!previous) {
          commitConversations(conversationsRef.current.map((card) =>
            card.key === key && card.latestCustomerSeq === 0 ? { ...card, preview: '消息加载失败' } : card));
        }
      }).finally(() => {
        if (generation !== requestGeneration.current) return;
        loadingSummaries.current.delete(key);
        drainSummaries();
      });
    }
  };

  const rememberEvent = (id: string) => {
    if (seenEvents.current.has(id)) return false;
    seenEvents.current.add(id);
    if (seenEvents.current.size > MAX_SEEN_EVENTS) {
      const oldest = seenEvents.current.values().next().value;
      if (oldest !== undefined) seenEvents.current.delete(oldest);
    }
    return true;
  };

  const clearPendingSend = (requestId?: string) => {
    if (!requestId) return;
    pendingSend.current.delete(requestId);
    const timer = sendTimers.current.get(requestId);
    if (timer) window.clearTimeout(timer);
    sendTimers.current.delete(requestId);
  };

  const clearPendingByClientMsg = (key: string, clientMsgId?: string) => {
    if (!clientMsgId) return;
    for (const [requestId, job] of pendingSend.current) {
      if (job.key === key && job.clientMsgId === clientMsgId) {
        clearPendingSend(requestId);
      }
    }
  };

  const handleAuthFailure = (error: unknown) => {
    if (!isUnauthorizedError(error)) return false;
    authLostRef.current = true;
    connectionRef.current?.stop();
    return true;
  };

  const queueSummaries = (list: ConversationDto[]) => {
    // 服务端已直接带出客户最新摘要与未读数时跳过前端翻页扫描，仅兼容未带字段的旧响应。
    let enqueued = false;
    for (const item of list) {
      if (hasServerSummary(item)) continue;
      summaryQueue.current.set(item.conversation_id, item);
      enqueued = true;
    }
    if (enqueued) drainSummaries();
  };

  const upsertConversation = (item: ConversationDto) => {
    listRevision.current += 1;
    actionRevisions.current.set(item.conversation_id, listRevision.current);
    const card = toConversation(item, staffId, summaryCache.current.get(item.conversation_id));
    if (!card) {
      commitConversations(conversationsRef.current.filter((conversation) => conversation.key !== item.conversation_id));
      return;
    }
    const existing = conversationsRef.current.find((conversation) => conversation.key === card.key);
    const next = mergeConversation(card, existing);
    commitConversations(
      existing
        ? conversationsRef.current.map((conversation) => (conversation.key === next.key ? next : conversation))
        : [next, ...conversationsRef.current],
    );
    queueSummaries([item]);
    if (next.tab === 'active' && activeKeyRef.current === next.key) scheduleRead(next.key);
  };

  const loadHistory = async (key: string) => {
    if (!key || readyRef.current.has(key) || loadingHistory.current.has(key)) return;
    loadingHistory.current.add(key);
    try {
      // 备注单独降级：读不到就按空处理，不能把消息历史一起带崩
      const notesPromise = listNotes(key).catch(() => [] as NoteDto[]);
      const [messages, notes] = await Promise.all([listMessages(key), notesPromise]);
      const sequenced = messages.map(toMessage);
      sequenced.forEach((message) => {
        if (message.clientMsgId) rememberEvent(message.clientMsgId);
      });
      // 坐席历史接口在 SQL 中排除了客户专属系统提示，页内 seq 合法存在空洞，取页内最大 seq 作为当前游标。
      const cursor = sequenced.reduce((max, message) => Math.max(max, message.seq ?? 0), 0);
      cursorRef.current[key] = Math.max(cursorRef.current[key] ?? 0, cursor);
      const noteMessages = notes.map(toNote);
      const kept = (bundlesRef.current[key] ?? []).filter(
        (message) =>
          (message.clientMsgId && message.seq == null && !sequenced.some((saved) => saved.clientMsgId === message.clientMsgId)) ||
          (message.internal && !message.noteId && !noteMessages.some((note) => note.content === message.content)),
      );
      commitBundles({
        ...bundlesRef.current,
        [key]: kept.reduce(mergeMessage, [...sequenced, ...noteMessages]),
      });
      readyRef.current.add(key);
      ackDelivered(key, cursorRef.current[key] ?? 0);
      if (activeKeyRef.current === key) scheduleRead(key);
      if (onlineRef.current) beginSync(key);
    } catch (error) {
      setFault(error instanceof Error ? error.message : '加载消息失败');
    } finally {
      loadingHistory.current.delete(key);
    }
  };

  const refreshList = async () => {
    // 每轮先应用列表，期间到达的新事件另排下一轮，不能一直等待全局静默。
    if (listRequest.current) return listRequest.current;
    const revision = listRevision.current;
    const generation = requestGeneration.current;
    const request = async () => {
      if (authLostRef.current) return;
      lastListSyncAt.current = Date.now();
      const list = await listConversations();
      if (generation !== requestGeneration.current) return;
      const previous = new Map(conversationsRef.current.map((item) => [item.key, item]));
      const listed = new Set(list.map((item) => item.conversation_id));
      const cards: SeatConversation[] = [];
      for (const item of list) {
        const old = previous.get(item.conversation_id);
        // 请求发出后的本地操作优先，旧列表不能撤销领取或结束状态。
        if ((actionRevisions.current.get(item.conversation_id) ?? 0) > revision) {
          if (old) cards.push(old);
          continue;
        }
        const card = toConversation(item, staffId, summaryCache.current.get(item.conversation_id));
        if (card) cards.push(mergeConversation(card, old));
      }
      for (const old of previous.values()) {
        if (!listed.has(old.key) && (actionRevisions.current.get(old.key) ?? 0) > revision) cards.push(old);
      }
      commitConversations(cards);
      queueSummaries(list);
      if (onlineRef.current) {
        for (const card of cards) {
          if (card.lastSeq > (cursorRef.current[card.key] ?? 0)) beginSync(card.key);
        }
      }
      // 没点开的会话保持空白。当前选中的已经不在列表里，就收回，不改去打开另一条。
      if (activeKeyRef.current && !cards.some((card) => card.key === activeKeyRef.current)) {
        setActiveKey('');
      } else if (previous.get(activeKeyRef.current)?.tab !== 'active'
        && cards.find((card) => card.key === activeKeyRef.current)?.tab === 'active') {
        scheduleRead(activeKeyRef.current);
      }
    };
    const pending = request();
    listRequest.current = pending;
    try {
      await pending;
    } finally {
      if (listRequest.current === pending) listRequest.current = null;
      if (generation === requestGeneration.current && !authLostRef.current && revision !== listRevision.current) scheduleListRefresh();
    }
  };

  const scheduleListRefresh = () => {
    if (authLostRef.current) return;
    listRevision.current += 1;
    if (listRefreshTimer.current) return;
    listRefreshTimer.current = window.setTimeout(() => {
      listRefreshTimer.current = 0;
      if (authLostRef.current) return;
      void refreshList().catch((error: unknown) => {
        if (handleAuthFailure(error)) return;
        setFault(error instanceof Error ? error.message : '刷新会话失败');
      });
    }, 150);
  };

  const patchBundle = (key: string, recipe: (messages: DeskMessage[]) => DeskMessage[]) => {
    commitBundles({ ...bundlesRef.current, [key]: recipe(bundlesRef.current[key] ?? []) });
  };

  const advance = (key: string, seq: number) => {
    if (seq !== (cursorRef.current[key] ?? 0) + 1) return;
    let cursor = seq;
    const buffer = buffers.current.get(key);
    const extra: DeskMessage[] = [];
    while (buffer?.has(cursor + 1)) {
      const next = buffer.get(cursor + 1)!;
      buffer.delete(cursor + 1);
      extra.push(next);
      cursor += 1;
    }
    cursorRef.current[key] = cursor;
    if (extra.length) patchBundle(key, (messages) => extra.reduce(mergeMessage, messages));
    syncRounds.current.set(key, 0);
    ackDelivered(key, cursor);
    if (activeKeyRef.current === key) scheduleRead(key);
  };

  /** 同步完成后推进游标到服务端确认的已同步水位，跳过客户专属隐藏消息造成的序号空洞并释放缓冲消息。 */
  const advanceThrough = (key: string, targetSeq: number) => {
    const currentCursor = cursorRef.current[key] ?? 0;
    if (targetSeq <= currentCursor) return;
    let cursor = targetSeq;
    const buffer = buffers.current.get(key);
    const ready: DeskMessage[] = [];
    if (buffer) {
      const bufferedSeqs = [...buffer.keys()].sort((left, right) => left - right);
      for (const seq of bufferedSeqs) {
        if (seq <= cursor) {
          ready.push(buffer.get(seq)!);
          buffer.delete(seq);
        } else if (seq === cursor + 1) {
          ready.push(buffer.get(seq)!);
          buffer.delete(seq);
          cursor = seq;
        } else {
          break;
        }
      }
    }
    cursorRef.current[key] = cursor;
    if (ready.length) patchBundle(key, (messages) => ready.reduce(mergeMessage, messages));
    syncRounds.current.set(key, 0);
    ackDelivered(key, cursor);
    if (activeKeyRef.current === key) scheduleRead(key);
  };

  const takeMessage = (key: string, incoming: DeskMessage) => {
    if (incoming.seq == null) return;
    const current = bundlesRef.current[key] ?? [];
    const exists = current.some(
      (message) => message.id === incoming.id || (incoming.clientMsgId && message.clientMsgId === incoming.clientMsgId),
    );
    if (exists) {
      patchBundle(key, (messages) => mergeMessage(messages, incoming));
      if (incoming.seq === (cursorRef.current[key] ?? 0) + 1) advance(key, incoming.seq);
      else if (incoming.seq > (cursorRef.current[key] ?? 0)) beginSync(key);
      return;
    }
    const cursor = cursorRef.current[key] ?? 0;
    if (incoming.seq <= cursor) return;
    if (incoming.seq > cursor + 1) {
      const buffer = buffers.current.get(key) ?? new Map<number, DeskMessage>();
      buffer.set(incoming.seq, incoming);
      buffers.current.set(key, buffer);
      beginSync(key);
      return;
    }
    patchBundle(key, (messages) => mergeMessage(messages, incoming));
    advance(key, incoming.seq);
  };

  const beginSync = (key: string) => {
    if (!key || !onlineRef.current || !readyRef.current.has(key) || syncing.current.has(key)) return;
    const rounds = (syncRounds.current.get(key) ?? 0) + 1;
    syncRounds.current.set(key, rounds);
    syncCursors.current.set(key, cursorRef.current[key] ?? 0);
    const timer = window.setTimeout(() => {
      syncing.current.delete(key);
      retrySync(key);
    }, 8000);
    syncing.current.set(key, timer);
    connectionRef.current?.send({
      type: 'conversation.sync',
      conversation_id: key,
      payload: { last_received_seq: cursorRef.current[key] ?? 0 },
    });
  };

  const endSync = (key: string) => {
    const timer = syncing.current.get(key);
    if (timer) window.clearTimeout(timer);
    syncing.current.delete(key);
  };

  const retrySync = (key: string) => {
    if (syncing.current.has(key)) return;
    const rounds = syncRounds.current.get(key) ?? 1;
    const delay = Math.min(1000 * 2 ** Math.min(rounds - 1, 5), 30000);
    syncing.current.set(key, window.setTimeout(() => {
      syncing.current.delete(key);
      beginSync(key);
    }, delay));
  };

  const ackDelivered = (key: string, seq: number) => {
    if (!onlineRef.current || seq <= 0 || (delivered.current.get(key) ?? 0) >= seq) return;
    delivered.current.set(key, seq);
    connectionRef.current?.send({
      type: 'message.delivery_ack',
      conversation_id: key,
      payload: { delivered_seq: seq },
    });
  };

  const readTimer = useRef(0);
  const bumpRead = (key: string, actor: string, seq: number) => {
    if (seq <= 0) return;
    commitConversations(
      conversationsRef.current.map((conversation) => {
        if (conversation.key !== key) return conversation;
        if (actor === 'CUSTOMER') {
          return { ...conversation, customerReadSeq: Math.max(conversation.customerReadSeq, seq) };
        }
        if (actor === 'STAFF') {
          return {
            ...conversation,
            selfReadSeq: Math.max(conversation.selfReadSeq, seq),
            unreadCount: seq >= conversation.latestCustomerSeq ? 0 : conversation.unreadCount,
          };
        }
        return conversation;
      }),
    );
  };

  const scheduleRead = (key: string) => {
    window.clearTimeout(readTimer.current);
    readTimer.current = window.setTimeout(() => {
      if (!onlineRef.current || !readyRef.current.has(key) || document.visibilityState !== 'visible' || !document.hasFocus() || activeKeyRef.current !== key) return;
      const conversation = conversationsRef.current.find((item) => item.key === key);
      // 还没领取的坐席不是成员，服务端不会推进已读。排队里保持未读
      if (!conversation || conversation.tab !== 'active') return;
      const seq = cursorRef.current[key] ?? 0;
      if (seq <= 0 || (readSent.current.get(key) ?? 0) >= seq) return;
      readSent.current.set(key, seq);
      bumpRead(key, 'STAFF', seq);
      connectionRef.current?.send({
        type: 'conversation.read',
        conversation_id: key,
        payload: { read_seq: seq },
      });
    }, 300);
  };

  const failSend = (requestId: string | undefined, reason?: string) => {
    const job = requestId ? pendingSend.current.get(requestId) : undefined;
    if (requestId) clearPendingSend(requestId);
    if (job?.clientMsgId) {
      patchBundle(job.key, (messages) =>
        messages.map((message) =>
          message.clientMsgId === job.clientMsgId && message.seq == null
            ? { ...message, status: 'error' }
            : message,
        ),
      );
    }
    if (job?.note && requestId) {
      patchBundle(job.key, (messages) => messages.filter((message) => message.id !== requestId));
    }
    if (reason) setFault(reason);
  };

  const clearPendingNoteByContent = (key: string, noteContent?: string) => {
    if (!noteContent) return;
    for (const [requestId, job] of pendingSend.current) {
      if (job.note && job.key === key && job.noteContent === noteContent) {
        clearPendingSend(requestId);
        return;
      }
    }
  };

  const trackPendingSend = (
    requestId: string,
    job: { key: string; clientMsgId?: string; note?: boolean; noteContent?: string },
  ) => {
    pendingSend.current.set(requestId, job);
    const timer = window.setTimeout(() => failSend(requestId, '发送超时，请稍后重试'), SEND_TIMEOUT_MS);
    sendTimers.current.set(requestId, timer);
  };

  const onEvent = (event: ImEvent) => {
    if (event.event_id && !rememberEvent(event.event_id)) {
      return;
    }
    const payload = payloadOf(event);
    const key = event.conversation_id || '';
    if (event.type === 'error') {
      failSend(event.request_id, textOf(payload.msg) || '操作失败');
      if (key && textOf(payload.msg).includes('重新同步')) {
        endSync(key);
        beginSync(key);
      }
      return;
    }
    if (event.type === 'message.accepted' || event.type === 'message.created') {
      scheduleListRefresh();
      const clientMsgId = textOf(payload.client_msg_id);
      if (event.type === 'message.accepted') {
        clearPendingSend(event.request_id);
      }
      if (clientMsgId) {
        clearPendingByClientMsg(key, clientMsgId);
      }
      if (event.type === 'message.accepted' && !(bundlesRef.current[key] ?? []).some((message) => message.clientMsgId === clientMsgId)) {
        if (readyRef.current.has(key)) beginSync(key);
        else if (activeKeyRef.current === key) void loadHistory(key);
        return;
      }
      const incoming = toMessage({
        message_id: textOf(payload.message_id) || randomId(),
        conversation_id: key,
        seq: numberOf(payload.seq),
        sender_type: event.type === 'message.accepted' ? 'STAFF' : textOf(payload.sender_type),
        attachments: Array.isArray(payload.attachments) ? payload.attachments as import('./imClient').AttachmentDto[] : undefined,
        client_msg_id: clientMsgId || null,
        message_type: textOf(payload.message_type) || null,
        ai_reply_status: textOf(payload.ai_reply_status) || null,
        feedback: payload.feedback === 'UP' || payload.feedback === 'DOWN' ? payload.feedback : null,
        detail: textOf(payload.detail) || null,
        faq_id: textOf(payload.faq_id) || null,
        sources: Array.isArray(payload.sources) ? payload.sources as MessageSourceDto[] : undefined,
        card: payload.card && typeof payload.card === 'object' ? payload.card as MessageCardDto : undefined,
        content: event.type === 'message.accepted'
          ? (bundlesRef.current[key] ?? []).find((message) => message.clientMsgId === clientMsgId)?.content || ''
          : textOf(payload.content),
        server_time: numberOf(payload.server_time) || Date.now(),
      });
      // 即使尚未打开会话，也立即更新客户摘要；历史与备注仅在坐席点开当前会话时懒加载。
      commitConversations(conversationsRef.current.map((conversation) => {
        if (conversation.key !== key) return conversation;
        const latest = incoming.role === 'user' && (incoming.seq ?? 0) > conversation.latestCustomerSeq;
        return {
          ...conversation,
          lastSeq: Math.max(conversation.lastSeq, incoming.seq ?? 0),
          ...(latest ? {
            preview: incoming.content || incoming.attachments?.map(file => file.mime.startsWith('image/') ? '[图片]' : '[视频]').join(' ') || '',
            latestCustomerSeq: incoming.seq!,
            latestCustomerAt: incoming.timestamp,
            unreadCount: incoming.seq! > conversation.selfReadSeq ? conversation.unreadCount + 1 : conversation.unreadCount,
          } : {}),
        };
      }));
      if (!conversationsRef.current.some((conversation) => conversation.key === key)) {
        void refreshList().catch((error: unknown) => {
          if (handleAuthFailure(error)) return;
          setFault(error instanceof Error ? error.message : '刷新会话失败');
        });
      }
      if (!readyRef.current.has(key)) {
        if (activeKeyRef.current === key) void loadHistory(key);
        return;
      }
      takeMessage(key, incoming);
      return;
    }
    if (event.type === 'staff.note.created') {
      const note = toNote({
        note_id: textOf(payload.note_id) || randomId(),
        conversation_id: key,
        staff_id: textOf(payload.staff_id),
        content: textOf(payload.content),
        server_time: numberOf(payload.server_time) || Date.now(),
      });
      if (event.request_id) clearPendingSend(event.request_id);
      else clearPendingNoteByContent(key, note.content);
      const current = bundlesRef.current[key] ?? [];
      if (current.some((message) => message.noteId === note.noteId)) return;
      const pendingId = event.request_id;
      patchBundle(key, (messages) => {
        const withoutPending = pendingId ? messages.filter((message) => message.id !== pendingId) : messages;
        return [...withoutPending.filter((message) => !(message.internal && !message.noteId && message.content === note.content)), note];
      });
      return;
    }
    if (event.type === 'conversation.read') {
      bumpRead(key, textOf(payload.actor_type), numberOf(payload.read_seq));
      scheduleListRefresh();
      return;
    }
    if (event.type === 'conversation.updated') {
      // 状态广播不带查看者的未读数，重新读取本人有权限的列表。
      scheduleListRefresh();
      return;
    }
    if (event.type === 'conversation.sync.complete') {
      endSync(key);
      const watermark = numberOf(payload.watermark);
      const hasMore = payload.has_more === true;
      const syncedSeq = numberOf(payload.synced_seq);
      const syncedTo = hasMore ? syncedSeq : watermark;
      if (syncedTo > (cursorRef.current[key] ?? 0)) {
        advanceThrough(key, syncedTo);
      }
      const nextCursor = cursorRef.current[key] ?? 0;
      const hasRemainingGap = (buffers.current.get(key)?.size ?? 0) > 0;
      if (hasMore || nextCursor < watermark || hasRemainingGap) {
        if (nextCursor > (syncCursors.current.get(key) ?? 0)) beginSync(key);
        else retrySync(key);
      }
      else syncRounds.current.set(key, 0);
    }
  };

  const onStatus = (next: boolean) => {
    onlineRef.current = next;
    setOnline(next);
    if (!next) {
      for (const key of syncing.current.keys()) endSync(key);
      // 断线前的已读请求可能未到服务端，重连后允许幂等重报。
      readSent.current.clear();
      return;
    }
    scheduleRead(activeKeyRef.current);
    syncRounds.current.clear();
    for (const conversation of conversationsRef.current) {
      const messages = bundlesRef.current[conversation.key] ?? [];
      for (const message of messages) {
        if (message.role === 'staff' && !message.internal && message.clientMsgId && message.seq == null && message.status !== 'error') {
          clearPendingByClientMsg(conversation.key, message.clientMsgId);
          const requestId = connectionRef.current?.send({
            type: 'message.send',
            conversation_id: conversation.key,
            payload: { client_msg_id: message.clientMsgId, content: message.content },
          });
          if (requestId) trackPendingSend(requestId, { key: conversation.key, clientMsgId: message.clientMsgId });
        }
      }
      beginSync(conversation.key);
    }
    void refreshList().catch((error: unknown) => {
      handleAuthFailure(error);
    });
  };

  useEffect(() => {
    if (!staffId) return;
    authLostRef.current = false;
    requestGeneration.current += 1;
    const connection = new ImConnection(onEvent, onStatus);
    connectionRef.current = connection;
    let stopped = false;
    void (async () => {
      try {
        await refreshList();
      } catch (error) {
        if (handleAuthFailure(error)) return;
        if (!stopped) setFault(error instanceof Error ? error.message : '加载会话失败');
      } finally {
        if (!stopped) setLoading(false);
      }
      if (!stopped && !authLostRef.current) connection.start();
    })();
    const poll = window.setInterval(() => {
      if (authLostRef.current) return;
      // WebSocket 在线时退避至 30s 兜底刷新；断线期保持 4s 轮询。
      if (onlineRef.current && Date.now() - lastListSyncAt.current < ONLINE_FALLBACK_POLL_MS) {
        return;
      }
      void refreshList().catch((error: unknown) => {
        handleAuthFailure(error);
      });
    }, POLL_TICK_MS);
    // 切回工作台时只补查当前接待会话的已读水位线。
    const resumeRead = () => {
      if (document.visibilityState === 'visible') scheduleRead(activeKeyRef.current);
    };
    document.addEventListener('visibilitychange', resumeRead);
    window.addEventListener('focus', resumeRead);
    return () => {
      stopped = true;
      requestGeneration.current += 1;
      summaryQueue.current.clear();
      loadingSummaries.current.clear();
      listRequest.current = null;
      window.clearInterval(poll);
      window.clearTimeout(readTimer.current);
      window.clearTimeout(listRefreshTimer.current);
      listRefreshTimer.current = 0;
      document.removeEventListener('visibilitychange', resumeRead);
      window.removeEventListener('focus', resumeRead);
      connection.stop();
      for (const key of syncing.current.keys()) endSync(key);
      sendTimers.current.forEach((timer) => window.clearTimeout(timer));
      sendTimers.current.clear();
      pendingSend.current.clear();
    };
    // 只跟登录坐席绑定一次。事件处理读 ref。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [staffId]);

  const current = conversations.find((conversation) => conversation.key === activeKey);
  const messages = orderMessages(bundles[activeKey] ?? []);

  const send = (content: string, internal: boolean) => {
    const text = content.trim();
    const conversation = conversationsRef.current.find((item) => item.key === activeKeyRef.current);
    // 回复和备注都只给已经接入的客服。待接入、排队和其他人接待都不能写
    if (!text || !conversation || !conversation.accepted) return;
    if (internal) {
      if (!onlineRef.current) {
        setFault('连接已断开，请稍后重试');
        return;
      }
      const tempId = randomId();
      patchBundle(conversation.key, (items) => [
        ...items,
        { id: tempId, role: 'staff', internal: true, content: text, timestamp: Date.now(), status: 'loading' },
      ]);
      const requestId = connectionRef.current?.send({
        type: 'staff.note.add',
        conversation_id: conversation.key,
        payload: { content: text },
      });
      if (requestId) {
        trackPendingSend(requestId, { key: conversation.key, note: true, noteContent: text });
        patchBundle(conversation.key, (items) => items.map((item) => (item.id === tempId ? { ...item, id: requestId } : item)));
      }
      return;
    }
    const clientMsgId = randomId();
    patchBundle(conversation.key, (items) => [
      ...items,
      {
        id: clientMsgId,
        clientMsgId,
        role: 'staff',
        content: text,
        timestamp: Date.now(),
        status: 'loading',
      },
    ]);
    const requestId = connectionRef.current?.send({
      type: 'message.send',
      conversation_id: conversation.key,
      payload: { client_msg_id: clientMsgId, content: text },
    });
    if (requestId) trackPendingSend(requestId, { key: conversation.key, clientMsgId });
  };

  const runAction = async (task: () => Promise<ConversationDto>) => {
    const updated = await task();
    upsertConversation(updated);
    return updated;
  };

  return {
    online,
    loading,
    fault,
    clearFault: () => setFault(null),
    conversations,
    activeKey,
    setActiveKey,
    current,
    messages,
    send,
    claim: () => runAction(() => claimConversation(activeKeyRef.current)),
    requeue: () => runAction(() => requeueConversation(activeKeyRef.current)),
    close: () => runAction(() => closeConversation(activeKeyRef.current)),
  };
}
