import {
  Bubble,
  Button,
  Card,
  CardActions,
  CardContent,
  CardMedia,
  CardText,
  CardTitle,
  Checkbox,
  Divider,
  Flex,
  FlexItem,
  Goods,
  Input,
  IconButton,
  KvItem,
  KvList,
  List,
  ListItem,
  MessageStatus,
  Price,
  RadioGroup,
  RichText,
  Step,
  Stepper,
  Tag,
  Text,
  Think,
  Typing,
  type RadioValue,
  type TagProps,
} from '@chatui/core';
import { memo, useEffect, useMemo, useRef, useState, type ReactNode } from 'react';
import type { UiMessage } from '../hooks/useHybridChat';
import { submitFaqFeedback } from '../im/api';
import type { MessageFeedback, WorkOrderCardItemDto } from '../im/protocol';
import { cupImage, packageImage, richText, shirtImage } from './media';
import { ChatAttachment } from './ChatAttachment';
import {
  messageMarkdownBlocks,
  messagePlainText,
  stripMessageCitations,
} from './messageMarkdown';

const AI_ERROR_STATUSES = new Set(['MODEL_TIMEOUT', 'MODEL_ERROR', 'RETRIEVAL_ERROR']);
const PROGRESS_STEP_LINE = /^正在.+(?:…|\.{3})$/;

/** 拆分前置 Agent 工具执行进度与后续模型深度思考，避免仅执行工具时误显示「已深度思考」。 */
function splitReasoning(raw?: string): { progressSteps: string[]; deepReasoningLines: string[] } {
  const lines = (raw ?? '')
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean);
  let splitIndex = 0;
  while (splitIndex < lines.length && PROGRESS_STEP_LINE.test(lines[splitIndex])) {
    splitIndex += 1;
  }
  return {
    progressSteps: lines.slice(0, splitIndex),
    deepReasoningLines: lines.slice(splitIndex),
  };
}

function formatCompletedStep(step: string) {
  return step.replace(/^正在/, '').replace(/(?:…|\.{3})$/, '').trim() || step;
}

async function copyPlainText(text: string): Promise<boolean> {
  if (!text) return false;
  if (typeof navigator !== 'undefined' && navigator.clipboard?.writeText) {
    try {
      await navigator.clipboard.writeText(text);
      return true;
    } catch {
      // 非安全上下文或权限受限时降级到临时选区复制
    }
  }
  if (typeof document === 'undefined') return false;
  const textarea = document.createElement('textarea');
  textarea.value = text;
  textarea.setAttribute('readonly', 'true');
  textarea.style.position = 'fixed';
  textarea.style.opacity = '0';
  document.body.appendChild(textarea);
  textarea.select();
  try {
    return document.execCommand('copy');
  } catch {
    return false;
  } finally {
    document.body.removeChild(textarea);
  }
}

/**
 * 流式正文平滑追赶：首包正文零延迟立即上屏，后续 200ms 批量分片按自适应步长逐帧推进，
 * 生成结束或历史消息直接完整返回，兼顾阅读顺滑度与最终零拖尾。
 */
function useSmoothedStreamText(content: string, isStreaming: boolean): string {
  const [shownLength, setShownLength] = useState(() => content.length);
  const hadFirstChunkRef = useRef(content.length > 0);

  useEffect(() => {
    if (!isStreaming) {
      hadFirstChunkRef.current = content.length > 0;
      setShownLength(content.length);
      return;
    }
    if (!hadFirstChunkRef.current && content.length > 0) {
      hadFirstChunkRef.current = true;
      setShownLength(content.length);
      return;
    }
    if (content.length <= shownLength) {
      if (content.length < shownLength) setShownLength(content.length);
      return;
    }
    const backlog = content.length - shownLength;
    const step = Math.max(1, Math.ceil(backlog / 7));
    const timer = window.setTimeout(() => {
      setShownLength((current) => Math.min(content.length, current + step));
    }, 24);
    return () => window.clearTimeout(timer);
  }, [content, isStreaming, shownLength]);

  if (!isStreaming) return content;
  if (!hadFirstChunkRef.current && content.length > 0) return content;
  let end = Math.min(content.length, Math.max(shownLength, 0));
  if (end > 0 && end < content.length) {
    const code = content.charCodeAt(end - 1);
    if (code >= 0xd800 && code <= 0xdbff) end += 1;
  }
  return content.slice(0, end);
}

const MarkdownBlock = memo(function MarkdownBlock({ html }: { html: string }) {
  return <RichText className="ReactMarkdown" content={html} />;
});

/**
 * 分块渲染 Markdown 正文：已闭合的前序段落 HTML 固定不变，流式追加新段时不会重置前文选区，
 * 多段之间通过 Flex 容器留出阅读间距。
 */
function MarkdownBody({ text, streaming = false }: { text: string; streaming?: boolean }) {
  const smoothed = useSmoothedStreamText(text, streaming);
  const isCatchingUp = streaming || smoothed.length < text.length;
  const blocks = useMemo(
    () => messageMarkdownBlocks(smoothed, { streaming: isCatchingUp }),
    [smoothed, isCatchingUp],
  );
  if (blocks.length === 0) return null;
  if (blocks.length === 1) return <MarkdownBlock html={blocks[0]} />;
  return (
    <Flex direction="column" className="cs-md-blocks">
      {blocks.map((html, index) => (
        <MarkdownBlock key={index} html={html} />
      ))}
    </Flex>
  );
}

/**
 * 思考框自动收起包装：思考进行中保持展开；一旦正文开始输出或本轮完成，
 * 若用户未手动点击过折叠头，则自动触发一次原生收起，避免长篇思考把回答正文顶出视口。
 */
function AutoCollapseThink({
  isDone,
  thinkTime,
  children,
}: {
  isDone: boolean;
  thinkTime?: number;
  children: ReactNode;
}) {
  const wrapRef = useRef<HTMLDivElement>(null);
  const userToggledRef = useRef(false);
  const programmaticRef = useRef(false);
  const autoCollapsedRef = useRef(false);

  useEffect(() => {
    if (!isDone) {
      autoCollapsedRef.current = false;
      return;
    }
    if (userToggledRef.current || autoCollapsedRef.current) return;
    const toggle = wrapRef.current?.querySelector<HTMLElement>(
      '.Think[data-collapsed="false"] > .Think-toggle',
    );
    if (!toggle) return;
    autoCollapsedRef.current = true;
    programmaticRef.current = true;
    toggle.click();
    programmaticRef.current = false;
  }, [isDone]);

  return (
    <div
      ref={wrapRef}
      onClickCapture={(event) => {
        if (programmaticRef.current) return;
        const target = event.target;
        if (target instanceof Element && target.closest('.Think-toggle')) {
          userToggledRef.current = true;
        }
      }}
    >
      <Think isDone={isDone} thinkTime={thinkTime}>
        {children}
      </Think>
    </div>
  );
}

export const MessageContent = memo(function MessageContent({
  message,
  allowTransfer,
  transferring = false,
  retryQuestion,
  onTransfer,
  onToast,
  onAsk,
  onRetry,
  onSelectFaq,
  onFeedback,
  onFaqFeedbackSaved,
}: {
  message: UiMessage;
  allowTransfer: boolean;
  transferring?: boolean;
  retryQuestion?: string;
  onTransfer: () => Promise<boolean | void> | void;
  onToast: (content: string, type?: 'success' | 'error') => void;
  onAsk: (text: string) => void;
  onRetry: (id: string) => void;
  onSelectFaq: (question: string, faqId: string) => void;
  onFeedback: (messageId: string, value: MessageFeedback) => Promise<MessageFeedback>;
  onFaqFeedbackSaved?: (messageId: string, value: MessageFeedback) => void;
}) {
  if (message.role === 'user') {
    return <UserMessage message={message} onRetry={onRetry} />;
  }
  if (message.role === 'staff') {
    return <Bubble content={message.content} />;
  }
  if (message.status === 'loading') {
    return <Typing text="正在思考" />;
  }
  const isErrorReply = Boolean(message.aiReplyStatus && AI_ERROR_STATUSES.has(message.aiReplyStatus));
  const { progressSteps, deepReasoningLines } = isErrorReply
    ? { progressSteps: [], deepReasoningLines: [] }
    : splitReasoning(message.reasoning);
  const hasContent = message.content.length > 0;
  const hasOutput = hasContent || Boolean(message.card);
  const isStreaming = message.status === 'updating';
  const isWaitingPlaceholder =
    isStreaming
    && progressSteps.length === 0
    && deepReasoningLines.length === 0
    && !hasOutput;
  if (!isStreaming && !hasOutput && progressSteps.length === 0 && deepReasoningLines.length === 0 && !message.thoughtChain?.length) {
    return null;
  }
  const allStepsDone = !isStreaming || hasOutput || deepReasoningLines.length > 0;
  return (
    <FlexItem className="cs-msg" flex="0 1 auto">
      {isWaitingPlaceholder ? (
        <Typing text="正在思考" />
      ) : (
        <>
          {progressSteps.length > 0 ? (
            <Stepper current={allStepsDone ? progressSteps.length : progressSteps.length - 1}>
              {progressSteps.map((step, index) => (
                <Step key={index} title={!isStreaming ? formatCompletedStep(step) : step} />
              ))}
            </Stepper>
          ) : null}
          {deepReasoningLines.length > 0 ? (
            <AutoCollapseThink isDone={!isStreaming || hasOutput} thinkTime={message.thinkTime}>
              {deepReasoningLines.map((line, index) => (
                <Text key={index}>{line}</Text>
              ))}
            </AutoCollapseThink>
          ) : progressSteps.length === 0 && message.thoughtChain?.length ? (
            <AutoCollapseThink isDone thinkTime={message.thinkTime ?? (message.deep ? 2 : 1)}>
              {message.thoughtChain.map((step) => (
                <Text key={step.key}>{step.title}</Text>
              ))}
            </AutoCollapseThink>
          ) : null}
          {message.card?.type === 'faq_list' ? (
            <FaqListCard message={message} disabled={!allowTransfer} onSelectFaq={onSelectFaq} />
          ) : message.card?.type === 'human_handoff' ? (
            <HumanHandoffCard
              message={message}
              isErrorReply={isErrorReply}
              retryQuestion={retryQuestion}
              allowTransfer={allowTransfer}
              transferring={transferring}
              onTransfer={onTransfer}
              onAsk={onAsk}
            />
          ) : message.card?.type === 'work_order' ? (
            <WorkOrderCard
              message={message}
              allowAsk={allowTransfer}
              onAsk={onAsk}
            />
          ) : message.scene === 'logistics' ? (
            <LogisticsCard
              message={message}
              allowTransfer={allowTransfer}
              transferring={transferring}
              onTransfer={onTransfer}
              onToast={onToast}
              onAsk={onAsk}
            />
          ) : message.scene === 'refund' ? (
            <RefundCard message={message} onToast={onToast} />
          ) : hasContent ? (
            <FaqAnswer
              message={message}
              isErrorReply={isErrorReply}
              retryQuestion={retryQuestion}
              allowTransfer={allowTransfer}
              transferring={transferring}
              onTransfer={onTransfer}
              onAsk={onAsk}
              onToast={onToast}
              onFeedback={onFeedback}
              onFaqFeedbackSaved={onFaqFeedbackSaved}
            />
          ) : null}
        </>
      )}
    </FlexItem>
  );
});

function UserMessage({ message, onRetry }: { message: UiMessage; onRetry: (id: string) => void }) {
  return (
    <Flex align="center">
      <MessageStatusLine status={message.status} onRetry={() => onRetry(message.id)} />
      <Flex direction="column" align="flex-end">
        {message.content ? <Bubble content={message.content} /> : null}
        {message.attachments?.map(file => <ChatAttachment key={file.localKey ?? file.id} file={file} />)}
      </Flex>
    </Flex>
  );
}

// 只有等待确认和失败的消息显示状态，点击失败标记重试。
function MessageStatusLine({ status, onRetry }: { status: UiMessage['status']; onRetry: () => void }) {
  if (status === 'error') {
    return (
      <span className="cs-status">
        <MessageStatus status="fail" onRetry={onRetry} />
      </span>
    );
  }
  if (status === 'loading') {
    return (
      <span className="cs-status">
        <span className="cs-spinner" aria-label="发送中" />
      </span>
    );
  }
  return null;
}

function HumanHandoffCard({
  message,
  isErrorReply,
  retryQuestion,
  allowTransfer,
  transferring,
  onTransfer,
  onAsk,
}: {
  message: UiMessage;
  isErrorReply: boolean;
  retryQuestion?: string;
  allowTransfer: boolean;
  transferring: boolean;
  onTransfer: () => Promise<boolean | void> | void;
  onAsk: (text: string) => void;
}) {
  const title = message.card?.title || '转接人工客服';
  const cardDesc = message.card?.description?.trim() ?? '';
  const body = message.content.trim();
  const cardText = stripMessageCitations(cardDesc).trim();
  const bodyText = stripMessageCitations(body).trim();
  const bodyKey = compactDetailText(bodyText);
  // 服务端也可能从正文里删掉代码中的字面量。比对这份清理结果时仍优先显示卡片原文。
  const hasSeparateBody = Boolean(
    bodyText && cardText && bodyKey !== compactDetailText(cardText)
    && bodyKey !== compactDetailText(stripMessageCitations(cardDesc, { legacy: true })),
  );
  const description = (cardText && cardDesc) || (bodyText && body) || '点击下方按钮即可进入人工排队。';
  const actionText = message.card?.action_text || '转接人工客服';
  const canRetryAsk = Boolean(isErrorReply && retryQuestion?.trim() && allowTransfer);

  const handleTransferClick = () => {
    if (!allowTransfer || transferring) return;
    void onTransfer();
  };

  return (
    <>
      {hasSeparateBody ? (
        <>
          <Bubble type="richtext">
            <MarkdownBody text={body} streaming={message.status === 'updating'} />
          </Bubble>
          <Divider />
        </>
      ) : null}
      <Card size="xl">
        <CardTitle title={title} />
        <CardText>
          <MarkdownBody text={description} />
        </CardText>
        <CardActions>
          <Button
            color="primary"
            loading={transferring}
            disabled={!allowTransfer}
            onClick={handleTransferClick}
          >
            {!allowTransfer ? '已进入人工服务' : transferring ? '正在转接…' : actionText}
          </Button>
          {canRetryAsk ? (
            <Button
              variant="outline"
              icon="refresh"
              onClick={() => onAsk(retryQuestion!.trim())}
            >
              重新提问
            </Button>
          ) : null}
        </CardActions>
      </Card>
    </>
  );
}

function workOrderStatusMeta(status?: string, statusName?: string): {
  label: string;
  color?: TagProps['color'];
} {
  const code = status?.trim().toUpperCase() ?? '';
  if (code === 'SUBMITTED') return { label: statusName || '已提交', color: 'primary' };
  if (code === 'PROCESSING') return { label: statusName || '处理中', color: 'warning' };
  if (code === 'COMPLETED') return { label: statusName || '已完成', color: 'success' };
  if (code === 'CLOSED') return { label: statusName || '已关闭' };
  if (code === 'CANCELLED') return { label: statusName || '已取消' };
  return { label: statusName || '处理中' };
}

function WorkOrderItemView({ item }: { item: WorkOrderCardItemDto }) {
  const statusMeta = workOrderStatusMeta(item.status, item.status_name);
  const timeLabel = item.finished_at ? '完成时间' : item.updated_at ? '更新时间' : '提交时间';
  const timeValue = item.finished_at || item.updated_at || item.created_at;
  return (
    <CardContent>
      <KvList>
        <KvItem title={item.scene_name || '客服工单'} desc={item.title_summary || undefined} ellipsis={false}>
          <Tag color={statusMeta.color}>{statusMeta.label}</Tag>
        </KvItem>
        {item.work_order_id != null ? (
          <KvItem title="工单编号" ellipsis={false}>#{item.work_order_id}</KvItem>
        ) : null}
        {item.progress ? (
          <KvItem title="当前进展" ellipsis={false}>{item.progress}</KvItem>
        ) : null}
        {item.result ? (
          <KvItem title="处理结果" ellipsis={false}>{item.result}</KvItem>
        ) : null}
        {timeValue ? (
          <KvItem title={timeLabel} ellipsis={false}>{timeValue}</KvItem>
        ) : null}
      </KvList>
    </CardContent>
  );
}

/** 展示工单建单、更新、取消回执及近期进度列表，并保留独立说明气泡与一键追问进度入口。 */
function WorkOrderCard({
  message,
  allowAsk,
  onAsk,
}: {
  message: UiMessage;
  allowAsk: boolean;
  onAsk: (text: string) => void;
}) {
  const title = message.card?.title || '工单进度通知';
  const cardDesc = message.card?.description?.trim() ?? '';
  const body = message.content.trim();
  const cardText = stripMessageCitations(cardDesc).trim();
  const bodyText = stripMessageCitations(body).trim();
  const bodyKey = compactDetailText(bodyText);
  const orders = message.card?.work_orders ?? [];
  const hasSeparateBody = Boolean(
    bodyText && (
      orders.length > 0
        ? (!cardText || (
          bodyKey !== compactDetailText(cardText)
          && bodyKey !== compactDetailText(stripMessageCitations(cardDesc, { legacy: true }))
        ))
        : (cardText && bodyKey !== compactDetailText(cardText)
          && bodyKey !== compactDetailText(stripMessageCitations(cardDesc, { legacy: true })))
    ),
  );
  const fallbackDesc = !hasSeparateBody && orders.length === 0
    ? ((cardText && cardDesc) || (bodyText && body) || '暂无符合条件的工单记录。')
    : cardDesc;
  const actionText = message.card?.action_text || '查询工单进度';

  return (
    <>
      {hasSeparateBody ? (
        <>
          <Bubble type="richtext">
            <MarkdownBody text={body} streaming={message.status === 'updating'} />
          </Bubble>
          <Divider />
        </>
      ) : null}
      <Card fluid>
        <CardTitle title={title} subtitle={orders.length > 0 && cardDesc ? cardDesc : undefined} />
        {orders.length > 0 ? (
          orders.map((order, index) => (
            <div key={order.work_order_id ?? `${order.scene_code ?? 'wo'}-${index}`}>
              {index > 0 ? <Divider /> : null}
              <WorkOrderItemView item={order} />
            </div>
          ))
        ) : fallbackDesc ? (
          <CardText>
            <MarkdownBody text={fallbackDesc} />
          </CardText>
        ) : null}
        <CardActions>
          <Button
            color="primary"
            disabled={!allowAsk}
            onClick={() => {
              if (allowAsk) onAsk(actionText);
            }}
          >
            {actionText}
          </Button>
        </CardActions>
      </Card>
    </>
  );
}

function FaqListCard({
  message,
  disabled,
  onSelectFaq,
}: {
  message: UiMessage;
  disabled: boolean;
  onSelectFaq: (question: string, faqId: string) => void;
}) {
  const [pendingId, setPendingId] = useState<string | null>(null);
  const items = message.card?.items ?? [];
  if (!items.length) {
    return (
      <Bubble>
        <RichText content={richText(message.content)} />
      </Bubble>
    );
  }
  const select = (question: string, faqId: string) => {
    if (disabled || pendingId) return;
    setPendingId(faqId);
    onSelectFaq(question, faqId);
    // 服务端只给 accepted/error，这里用一个短窗口防连点；错误时会整体失效，不再重复提交
    window.setTimeout(() => setPendingId((current) => (current === faqId ? null : current)), 1500);
  };
  return (
    <Card fluid className="cs-faq-card">
      <div className="cs-faq-head">
        <span className="cs-faq-badge">问</span>
        <div className="cs-faq-heading">
          <div className="cs-faq-title">猜你想问</div>
          <div className="cs-faq-subtitle">常见问题，点一条直接看答案</div>
        </div>
      </div>
      <List className="cs-faq-list">
        {items.map((item) => (
          <ListItem
            key={item.faq_id}
            className={disabled || pendingId
              ? 'cs-faq-item cs-faq-item--disabled'
              : 'cs-faq-item'}
            content={(
              <span className="cs-faq-question">
                {pendingId === item.faq_id ? '正在打开…' : item.question}
              </span>
            )}
            rightIcon="chevron-right"
            onClick={disabled ? undefined : () => select(item.question, item.faq_id)}
          />
        ))}
      </List>
    </Card>
  );
}

function normalizeFaqBlockMarkdown(lines: string[]) {
  return lines
    .map((line) => {
      if (/^\*[^*\s]/.test(line) && !/^\*\*.*\*\*$/.test(line)) {
        return `- ${line.replace(/^\*+\s*/, '')}`;
      }
      return line;
    })
    .join('\n');
}

function formatFaqDetailMarkdown(text: string) {
  return text
    .split(/\r?\n/)
    .map((line) => line.trim())
    .filter(Boolean)
    .map((line) => {
      const heading = line.length <= 16
        && !/[：:。；;，,]/.test(line)
        && !/^[-*•#\d]/.test(line);
      if (heading) return `**${line}**`;
      if (line.startsWith('•')) return `- ${line.replace(/^•\s*/, '')}`;
      return line;
    })
    .join('\n');
}

/**
 * FAQ 答案里经常有来源表格被抽成一行一个单元格的文本。
 * 先只展示第一段，展开后按空行分组并使用原生 Markdown / Tag 渲染；
 * 若同时带有补充详细步骤（detail），折叠期间一并收起，展开后排在完整答案之后、收起按钮之前。
 */
function FaqAnswerText({ text, detail }: { text: string; detail?: string }) {
  const [expanded, setExpanded] = useState(false);
  const blocks = text
    .split(/\n\s*\n/)
    .map((block) => block.split(/\r?\n/).map((line) => line.trim()).filter(Boolean))
    .filter((lines) => lines.length > 0);
  if (blocks.length <= 1) {
    const singleBlock = blocks[0] ? normalizeFaqBlockMarkdown(blocks[0]) : text;
    return (
      <>
        <MarkdownBody text={singleBlock} />
        {detail ? (
          <>
            <Divider />
            <MarkdownBody text={formatFaqDetailMarkdown(detail)} />
          </>
        ) : null}
      </>
    );
  }
  const visible = expanded ? blocks : blocks.slice(0, 1);
  return (
    <Flex direction="column" align="flex-start" className="cs-md-blocks">
      {visible.map((lines, blockIndex) => {
        const chips = lines.length > 1
          && lines.every((line) => line.replace(/^\*+\s*/, '').length <= 14 && !/[`[\]()]/.test(line));
        if (chips) {
          return (
            <Flex wrap="wrap" key={blockIndex} className="cs-actions">
              {lines.map((line, lineIndex) => (
                <Tag key={lineIndex}>{line.replace(/^\*+\s*/, '')}</Tag>
              ))}
            </Flex>
          );
        }
        return (
          <MarkdownBody
            key={blockIndex}
            text={normalizeFaqBlockMarkdown(lines)}
          />
        );
      })}
      {expanded && detail ? (
        <>
          <Divider />
          <MarkdownBody text={formatFaqDetailMarkdown(detail)} />
        </>
      ) : null}
      <Button size="sm" variant="text" onClick={() => setExpanded((value) => !value)}>
        {expanded ? '收起完整答案' : '展开完整答案'}
      </Button>
    </Flex>
  );
}

/** 去掉标点和空白后比较，避免只差一个句号也弹出「展开讲讲」。 */
function compactDetailText(text: string) {
  return text.replace(/[\s\p{P}\p{S}]+/gu, '');
}

function canRateAnswer(message: UiMessage) {
  if (message.role !== 'ai') return false;
  if (message.id.startsWith('greet_') || message.id.startsWith('delta_')) return false;
  if (message.messageType === 'WELCOME' || message.messageType === 'CARD') return false;
  if (!message.content.trim()) return false;
  if (message.faqId) return true;
  if ((message.seq ?? 0) <= 0) return false;
  return !message.aiReplyStatus || !AI_ERROR_STATUSES.has(message.aiReplyStatus);
}

function FaqAnswer({
  message,
  isErrorReply,
  retryQuestion,
  allowTransfer,
  transferring,
  onTransfer,
  onAsk,
  onToast,
  onFeedback,
  onFaqFeedbackSaved,
}: {
  message: UiMessage;
  isErrorReply: boolean;
  retryQuestion?: string;
  allowTransfer: boolean;
  transferring: boolean;
  onTransfer: () => Promise<boolean | void> | void;
  onAsk: (text: string) => void;
  onToast: (content: string, type?: 'success' | 'error') => void;
  onFeedback: (messageId: string, value: MessageFeedback) => Promise<MessageFeedback>;
  onFaqFeedbackSaved?: (messageId: string, value: MessageFeedback) => void;
}) {
  const content = message.content.trim();
  const rawDetail = message.detail?.trim() ?? '';
  // 详细答案以短答案开头时，只展示新增部分；旧消息也按这个规则兼容
  const displayDetail = rawDetail.startsWith(content)
    ? rawDetail.slice(content.length).trim()
    : rawDetail;
  const hasDetail = Boolean(
    message.faqId
      && displayDetail
      && compactDetailText(displayDetail) !== compactDetailText(content)
      && compactDetailText(displayDetail).length >= 20,
  );
  const copyableText = useMemo(() => {
    const combined = hasDetail ? `${content}\n\n${displayDetail}` : content;
    return messagePlainText(combined);
  }, [content, displayDetail, hasDetail]);
  const showErrorRecovery = isErrorReply && message.status !== 'updating' && allowTransfer;

  return (
    <>
      <Bubble type="richtext">
        {message.faqId
          ? <FaqAnswerText text={message.content} detail={hasDetail ? displayDetail : undefined} />
          : <MarkdownBody text={message.content} streaming={message.status === 'updating'} />}
      </Bubble>
      {/* 欢迎语、卡片、流式占位与系统异常兜底消息均不展示点赞/点踩评价 */}
      {canRateAnswer(message) ? (
        <AnswerFeedback
          key={message.id}
          message={message}
          copyText={copyableText}
          allowTransfer={allowTransfer}
          transferring={transferring}
          onTransfer={onTransfer}
          onFeedback={onFeedback}
          onFaqFeedbackSaved={onFaqFeedbackSaved}
          onToast={onToast}
        />
      ) : showErrorRecovery ? (
        <Flex className="cs-actions" align="center">
          {retryQuestion?.trim() ? (
            <Button
              size="sm"
              variant="outline"
              icon="refresh"
              onClick={() => onAsk(retryQuestion.trim())}
            >
              重新提问
            </Button>
          ) : null}
          <Button
            size="sm"
            variant="text"
            icon="servicer-o"
            loading={transferring}
            onClick={() => void onTransfer()}
          >
            转人工客服
          </Button>
        </Flex>
      ) : null}
    </>
  );
}

/** 统一 FAQ 与普通 AI 回复的操作栏：一键复制、评价防连点锁定，以及点踩/无依据时的转人工补救引导。 */
function AnswerFeedback({
  message,
  copyText,
  allowTransfer,
  transferring,
  onTransfer,
  onFeedback,
  onFaqFeedbackSaved,
  onToast,
}: {
  message: UiMessage;
  copyText: string;
  allowTransfer: boolean;
  transferring: boolean;
  onTransfer: () => Promise<boolean | void> | void;
  onFeedback: (messageId: string, value: MessageFeedback) => Promise<MessageFeedback>;
  onFaqFeedbackSaved?: (messageId: string, value: MessageFeedback) => void;
  onToast: (content: string, type?: 'success' | 'error') => void;
}) {
  const [saving, setSaving] = useState(false);
  const [pendingChoice, setPendingChoice] = useState<MessageFeedback | null>(null);
  const [confirmed, setConfirmed] = useState<MessageFeedback>();
  const selected = message.feedback ?? confirmed;
  const showHandoffRescue = allowTransfer && (
    selected === 'DOWN' || message.aiReplyStatus === 'NO_EVIDENCE'
  );

  const handleCopy = () => {
    void copyPlainText(copyText).then((ok) => {
      onToast(ok ? '已复制回答内容' : '复制失败，请手动选择复制', ok ? 'success' : 'error');
    });
  };

  const submitChoice = (choice: MessageFeedback) => {
    if (saving || selected) return;
    setSaving(true);
    setPendingChoice(choice);
    const request = message.faqId
      ? submitFaqFeedback(message.id, choice === 'UP').then(() => {
          onFaqFeedbackSaved?.(message.id, choice);
          return choice;
        })
      : onFeedback(message.id, choice);
    void request
      .then((saved) => {
        setConfirmed(saved);
        onToast('感谢反馈', 'success');
      })
      .catch(() => {
        setPendingChoice(null);
        onToast('反馈失败，请稍后重试', 'error');
      })
      .finally(() => setSaving(false));
  };

  return (
    <Flex className="cs-actions" align="center">
      {copyText ? (
        <IconButton
          type="button"
          icon="copy"
          title="复制回答"
          aria-label="复制回答"
          onClick={handleCopy}
        />
      ) : null}
      {selected ? (
        <IconButton
          icon={selected === 'UP' ? 'thumbs-up' : 'thumbs-down'}
          title={selected === 'UP' ? '已评价：有用' : '已评价：没用'}
          aria-label={selected === 'UP' ? '已评价：有用' : '已评价：没用'}
          aria-pressed
          color="primary"
          disabled
        />
      ) : (
        <>
          {(!pendingChoice || pendingChoice === 'UP') ? (
            <IconButton
              type="button"
              icon="thumbs-up"
              title="有用"
              aria-label="有用"
              onClick={() => submitChoice('UP')}
            />
          ) : null}
          {(!pendingChoice || pendingChoice === 'DOWN') ? (
            <IconButton
              type="button"
              icon="thumbs-down"
              title="没用"
              aria-label="没用"
              onClick={() => submitChoice('DOWN')}
            />
          ) : null}
        </>
      )}
      {saving ? <Text>正在提交评价</Text> : null}
      {showHandoffRescue ? (
        <Button
          size="sm"
          variant="text"
          icon="servicer-o"
          loading={transferring}
          onClick={() => void onTransfer()}
        >
          未解决？转人工客服
        </Button>
      ) : null}
    </Flex>
  );
}

function LogisticsCard({
  message,
  allowTransfer,
  transferring,
  onTransfer,
  onToast,
  onAsk,
}: {
  message: UiMessage;
  allowTransfer: boolean;
  transferring: boolean;
  onTransfer: () => Promise<boolean | void> | void;
  onToast: (content: string, type?: 'success' | 'error') => void;
  onAsk: (text: string) => void;
}) {
  return (
    <Card fluid>
      <CardMedia aspectRatio="wide" image={packageImage} />
      <CardTitle title="物流进度" subtitle="订单 20260318001" />
      <Flex align="center">
        <Tag color="warning">待揽收</Tag>
        <Text>华东仓 · 预计顺延 24 小时</Text>
      </Flex>
      <CardText>
        <RichText content={richText(message.content)} />
      </CardText>
      <Stepper current={1}>
        <Step title="已下单" desc="03-18 10:20" />
        <Step title="仓库处理" desc="等待揽收" />
        <Step title="运输中" />
        <Step title="已签收" />
      </Stepper>
      <Goods
        type="order"
        img={shirtImage}
        name="纯棉短袖 T 恤"
        desc="白色 / M"
        tags={[{ name: '待揽收' }]}
        price={79}
        originalPrice={99}
        count={1}
        unit="件"
        status="待揽收"
        onClick={() => onAsk('帮我催一下纯棉短袖这单')}
      />
      <CardActions>
        <Button color="primary" onClick={() => onToast('已提交催单', 'success')}>
          催单
        </Button>
        {allowTransfer ? (
          <Button variant="outline" loading={transferring} onClick={() => { void onTransfer(); }}>
            转人工
          </Button>
        ) : null}
      </CardActions>
    </Card>
  );
}

function RefundCard({
  message,
  onToast,
}: {
  message: UiMessage;
  onToast: (content: string, type?: 'success' | 'error') => void;
}) {
  const [reason, setReason] = useState<RadioValue>('');
  const [orderNo, setOrderNo] = useState('');
  const [agreed, setAgreed] = useState(false);

  const submit = () => {
    if (!reason || !orderNo.trim() || !agreed) {
      onToast('请填写订单号、原因，并勾选退换货政策', 'error');
      return;
    }
    onToast('退差价申请已提交', 'success');
  };

  return (
    <Card fluid>
      <CardTitle title="退差价" subtitle="签收 7 天内可申请" />
      <CardText>
        <RichText content={richText(message.content)} />
      </CardText>
      <Goods
        type="goods"
        variant="compact"
        img={cupImage}
        name="运动水杯"
        desc="订单完成后 48 小时内可退差价"
        price={49}
        originalPrice={61.5}
        count={1}
        unit="件"
      />
      <Flex align="center" justify="space-between">
        <Text>预计可退差价</Text>
        <Price price={12.5} currency="¥" />
      </Flex>
      <Text>退款原因</Text>
      <RadioGroup
        name={`reason-${message.id}`}
        value={reason}
        block
        options={[
          { label: '降价了', value: 'price' },
          { label: '少件 / 破损', value: 'damage' },
          { label: '不想要了', value: 'change' },
        ]}
        onChange={setReason}
      />
      <Input
        value={orderNo}
        placeholder="填写订单号"
        onChange={setOrderNo}
      />
      <Checkbox
        checked={agreed}
        label="我已阅读退换货政策"
        onChange={(event) => setAgreed(event.target.checked)}
      />
      <CardActions>
        <Button color="primary" onClick={submit}>
          提交申请
        </Button>
      </CardActions>
    </Card>
  );
}

export function OrderList({ onPick }: { onPick: (text: string) => void }) {
  return (
    <Flex direction="column">
      <Goods
        type="order"
        img={shirtImage}
        name="纯棉短袖 T 恤"
        desc="订单 20260318001"
        price={79}
        count={1}
        unit="件"
        status="待揽收"
        onClick={() => onPick('帮我查一下订单 20260318001 的物流')}
      />
      <Goods
        type="order"
        img={cupImage}
        name="运动水杯"
        desc="订单 20260302018"
        price={49}
        originalPrice={61.5}
        count={1}
        unit="件"
        status="已签收"
        onClick={() => onPick('订单 20260302018 可以退差价吗？')}
      />
    </Flex>
  );
}
