import {
  act,
  cleanup,
  fireEvent,
  render,
  renderHook,
  screen,
  waitFor,
} from '@testing-library/react';
import { useState } from 'react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import { MessageContent } from '../../../../api/src/components/MessageContent';
import {
  type UiMessage,
  useHybridChat,
} from '../../../../api/src/hooks/useHybridChat';
import type { ImEvent } from '../../../../api/src/im/protocol';

const mock = vi.hoisted(() => ({
  submitMessageFeedback: vi.fn(),
  submitFaqFeedback: vi.fn(),
  listMessages: vi.fn(),
  event: (_event: ImEvent) => {},
}));
vi.mock('../../../../api/src/im/api', () => ({
  issueTicket: vi.fn(async () => ({ ticket: 'test' })),
  openConversation: vi.fn(async () => ({
    conversation_id: 'conversation',
    customer_id: 'customer',
    mode: 'AI_AGENT',
    last_seq: 1,
    self_read_seq: 0,
    created_at: 1,
    updated_at: 1,
  })),
  listMessages: mock.listMessages,
  submitMessageFeedback: mock.submitMessageFeedback,
  submitFaqFeedback: mock.submitFaqFeedback,
  transferToHuman: vi.fn(),
}));
vi.mock('../../../../api/src/im/connection', () => ({
  ImConnection: class {
    constructor(_ticket: unknown, event: (value: ImEvent) => void) {
      mock.event = event;
    }
    start() {}
    stop() {}
    send() {
      return 'request';
    }
  },
}));
// 两个前端各有 React 依赖；这里只模拟 ChatUI 的控件契约，避免 CommonJS 加载第二份 React。
vi.mock('../../../../api/node_modules/@chatui/core/lib/index.js', () => {
  const children = ({ children }: { children?: React.ReactNode }) => (
    <div>{children}</div>
  );
  return {
    Bubble: ({
      children,
      content,
    }: {
      children?: React.ReactNode;
      content?: string;
    }) => <div>{children ?? content}</div>,
    RichText: ({ content }: { content: string }) => (
      // biome-ignore lint/security/noDangerouslySetInnerHtml: 模拟真实 ChatUI RichText 渲染 HTML
      <div dangerouslySetInnerHTML={{ __html: content }} />
    ),
    Flex: children,
    FlexItem: children,
    Divider: () => <hr />,
    Card: children,
    CardTitle: ({
      title,
      subtitle,
    }: {
      title?: React.ReactNode;
      subtitle?: React.ReactNode;
    }) => (
      <div>
        <div>{title}</div>
        {subtitle ? <div>{subtitle}</div> : null}
      </div>
    ),
    CardText: children,
    CardContent: children,
    CardActions: children,
    KvList: children,
    KvItem: ({
      title,
      desc,
      children,
    }: {
      title: string;
      desc?: string;
      children?: React.ReactNode;
    }) => (
      <div>
        <span>{title}</span>
        {desc ? <span>{desc}</span> : null}
        <span>{children}</span>
      </div>
    ),
    List: children,
    ListItem: ({
      href,
      content,
      children,
      onClick,
    }: {
      href?: string;
      content?: React.ReactNode;
      children?: React.ReactNode;
      onClick?: (event: React.MouseEvent) => void;
    }) =>
      href ? (
        <a href={href} onClick={onClick}>
          {content ?? children}
        </a>
      ) : (
        <div onClick={onClick}>{content ?? children}</div>
      ),
    Stepper: ({
      current,
      children,
    }: {
      current?: number;
      children?: React.ReactNode;
    }) => (
      <div data-testid="stepper" data-current={String(current ?? 0)}>
        {children}
      </div>
    ),
    Step: ({ title }: { title?: string }) => <div>{title}</div>,
    Tag: ({ children }: { children?: React.ReactNode }) => (
      <span>{children}</span>
    ),
    Text: ({ children }: { children?: React.ReactNode }) => (
      <span>{children}</span>
    ),
    Think: ({
      children,
      isDone,
      thinkTime,
    }: {
      children?: React.ReactNode;
      isDone?: boolean;
      thinkTime?: number;
    }) => {
      const [show, setShow] = useState(true);
      return (
        <div
          className="Think"
          data-testid="think"
          data-collapsed={String(!show)}
          data-done={String(Boolean(isDone))}
          data-think-time={thinkTime == null ? '' : String(thinkTime)}
        >
          <div
            className="Think-toggle"
            onClick={() => setShow((value) => !value)}
          >
            {isDone ? '已深度思考' : '思考中...'}
          </div>
          {show ? <div className="Think-content">{children}</div> : null}
        </div>
      );
    },
    Typing: ({ text }: { text?: string }) => (
      <div data-testid="typing">{text}</div>
    ),
    Button: ({
      children,
      disabled,
      onClick,
    }: {
      children?: React.ReactNode;
      disabled?: boolean;
      onClick?: () => void;
    }) => (
      <button type="button" disabled={disabled} onClick={onClick}>
        {children}
      </button>
    ),
    IconButton: ({
      icon,
      color,
      ...props
    }: React.ButtonHTMLAttributes<HTMLButtonElement> & {
      icon?: string;
      color?: string;
    }) => <button {...props} />,
  };
});

const dto = {
  message_id: 'answer',
  conversation_id: 'conversation',
  seq: 1,
  sender_type: 'AI',
  content: '这是知识库回答',
  server_time: 100,
  source_generation_id: 'generation',
};
const answer: UiMessage = {
  id: 'answer',
  role: 'ai',
  content: '这是知识库回答',
  timestamp: 100,
  seq: 1,
  status: 'success',
};
const props = {
  allowTransfer: true,
  onTransfer: vi.fn(),
  onToast: vi.fn(),
  onAsk: vi.fn(),
  onRetry: vi.fn(),
  onSelectFaq: vi.fn(),
};

beforeEach(() => {
  vi.clearAllMocks();
  mock.submitMessageFeedback.mockReset();
  mock.listMessages.mockReset().mockResolvedValue([dto]);
  mock.submitFaqFeedback.mockResolvedValue(null);
});
afterEach(cleanup);

test('RAG 沿用 FAQ 的评价控件，提交失败可重试，并显示服务器最终保留的选择', async () => {
  const feedback = vi
    .fn()
    .mockRejectedValueOnce(new Error('network'))
    .mockResolvedValueOnce('DOWN');
  render(<MessageContent {...props} message={answer} onFeedback={feedback} />);
  fireEvent.click(screen.getByTitle('有用'));
  await waitFor(() =>
    expect(props.onToast).toHaveBeenCalledWith('反馈失败，请稍后重试', 'error'),
  );
  expect(screen.getByTitle('有用')).toBeTruthy();
  expect(screen.getByTitle('没用')).toBeTruthy();
  fireEvent.click(screen.getByTitle('有用'));
  await screen.findByRole('button', { name: '已评价：没用' });
  expect(feedback).toHaveBeenNthCalledWith(2, 'answer', 'UP');
  expect(screen.queryByTitle('有用')).toBeNull();
  expect(screen.getByRole('button', { name: '已评价：没用' })).toBeDisabled();
  expect(mock.submitFaqFeedback).not.toHaveBeenCalled();
});

test('提交期间重复点击不会重复请求，历史已有评价时直接回显', async () => {
  let complete: (value: 'UP') => void = () => {};
  const feedback = vi.fn(
    () =>
      new Promise<'UP'>((resolve) => {
        complete = resolve;
      }),
  );
  const view = render(
    <MessageContent {...props} message={answer} onFeedback={feedback} />,
  );
  fireEvent.click(screen.getByTitle('有用'));
  fireEvent.click(screen.getByTitle('有用'));
  expect(feedback).toHaveBeenCalledTimes(1);
  await act(async () => complete('UP'));
  view.unmount();
  render(
    <MessageContent
      {...props}
      message={{ ...answer, feedback: 'DOWN' }}
      onFeedback={feedback}
    />,
  );
  expect(screen.getByRole('button', { name: '已评价：没用' })).toBeDisabled();
  expect(screen.queryByTitle('有用')).toBeNull();
  expect(feedback).toHaveBeenCalledTimes(1);
});

test('FAQ 继续调用原评价接口，非答复消息与生成故障不显示评价', async () => {
  const feedback = vi.fn();
  const view = render(
    <MessageContent
      {...props}
      message={{ ...answer, faqId: 'faq' }}
      onFeedback={feedback}
    />,
  );
  fireEvent.click(screen.getByTitle('没用'));
  await waitFor(() =>
    expect(mock.submitFaqFeedback).toHaveBeenCalledWith('answer', false),
  );
  await screen.findByRole('button', { name: '已评价：没用' });
  expect(screen.getByRole('button', { name: '已评价：没用' })).toBeDisabled();
  expect(screen.queryByTitle('有用')).toBeNull();
  expect(feedback).not.toHaveBeenCalled();
  for (const message of [
    { ...answer, id: 'greet_local', seq: undefined },
    { ...answer, id: 'welcome_server', messageType: 'WELCOME' },
    { ...answer, id: 'card_server', messageType: 'CARD' },
    { ...answer, id: 'timeout_err', aiReplyStatus: 'MODEL_TIMEOUT' },
    { ...answer, id: 'model_err', aiReplyStatus: 'MODEL_ERROR' },
    { ...answer, id: 'retrieval_err', aiReplyStatus: 'RETRIEVAL_ERROR' },
    {
      ...answer,
      id: 'delta_generation',
      seq: undefined,
      status: 'updating' as const,
    },
    { ...answer, role: 'staff' as const },
  ]) {
    view.rerender(
      <MessageContent {...props} message={message} onFeedback={feedback} />,
    );
    expect(screen.queryByTitle('有用')).toBeNull();
    expect(screen.queryByTitle('没用')).toBeNull();
  }
});

test('历史里的正常答复引用兜底原文仍可评价，旧实时事件保留已知生成状态', async () => {
  const quoted = { ...dto, content: '系统暂时繁忙，请稍后重试。' };
  mock.listMessages.mockResolvedValue([
    { ...quoted, ai_reply_status: 'GENERATED' },
  ]);
  const { result } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));

  const feedback = vi.fn();
  const view = render(
    <MessageContent
      {...props}
      message={result.current.active!.messages[0]}
      onFeedback={feedback}
    />,
  );
  expect(screen.getByTitle('有用')).toBeTruthy();
  expect(screen.getByTitle('没用')).toBeTruthy();

  const timeout = {
    ...dto,
    message_id: 'timeout',
    seq: 2,
    content: '请重新发起咨询。',
  };
  act(() =>
    mock.event({
      type: 'message.created',
      conversation_id: 'conversation',
      payload: { ...timeout, ai_reply_status: 'MODEL_TIMEOUT' },
    }),
  );
  act(() =>
    mock.event({
      type: 'message.created',
      conversation_id: 'conversation',
      payload: timeout,
    }),
  );
  const message = result.current.active!.messages[1];
  expect(message.aiReplyStatus).toBe('MODEL_TIMEOUT');
  view.rerender(
    <MessageContent {...props} message={message} onFeedback={feedback} />,
  );
  expect(screen.queryByTitle('有用')).toBeNull();
  expect(screen.queryByTitle('没用')).toBeNull();
});

test('FAQ 评价提交中防连点，失败后重置允许重试', async () => {
  let finishFaq: () => void = () => {};
  mock.submitFaqFeedback
    .mockRejectedValueOnce(new Error('network'))
    .mockImplementationOnce(
      () =>
        new Promise<null>((resolve) => {
          finishFaq = () => resolve(null);
        }),
    );
  const feedback = vi.fn();
  render(
    <MessageContent
      {...props}
      message={{ ...answer, id: 'faq_msg', faqId: 'faq_1' }}
      onFeedback={feedback}
    />,
  );
  fireEvent.click(screen.getByTitle('有用'));
  await waitFor(() =>
    expect(props.onToast).toHaveBeenCalledWith('反馈失败，请稍后重试', 'error'),
  );
  expect(screen.getByTitle('有用')).toBeTruthy();
  fireEvent.click(screen.getByTitle('有用'));
  fireEvent.click(screen.getByTitle('有用'));
  expect(mock.submitFaqFeedback).toHaveBeenCalledTimes(2);
  await act(async () => finishFaq());
  expect(screen.getByRole('button', { name: '已评价：有用' })).toBeDisabled();
});

test('流式等待首包显示打字态，无思考直答不显示思考框，多行思考按行展示', () => {
  const feedback = vi.fn();
  const view = render(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'delta_1',
        seq: undefined,
        content: '',
        status: 'updating',
      }}
      onFeedback={feedback}
    />,
  );
  expect(screen.getByTestId('typing').textContent).toBe('正在思考');
  expect(screen.queryByTestId('think')).toBeNull();

  view.rerender(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'delta_1',
        seq: undefined,
        content: '您好，直接为您解答。',
        status: 'updating',
      }}
      onFeedback={feedback}
    />,
  );
  expect(screen.queryByTestId('typing')).toBeNull();
  expect(screen.queryByTestId('think')).toBeNull();
  expect(screen.getByText(/您好，直接为您解答/)).toBeTruthy();

  view.rerender(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'delta_1',
        seq: undefined,
        reasoning: '正在检索相关文档…\n核对权限配置规则',
        content: '步骤如下',
        status: 'updating',
      }}
      onFeedback={feedback}
    />,
  );
  const think = screen.getByTestId('think');
  expect(think.getAttribute('data-done')).toBe('true');
  expect(think.getAttribute('data-collapsed')).toBe('true');
  expect(screen.getByText('正在检索相关文档…')).toBeTruthy();
  fireEvent.click(screen.getByText('已深度思考'));
  expect(screen.getByText('核对权限配置规则')).toBeTruthy();
});

test('多段 FAQ 答案折叠时一并收起详情，展开后按顺序展示完整答案与详情', () => {
  const feedback = vi.fn();
  const { container } = render(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'faq_multi',
        faqId: 'faq_2',
        content: '第一段核心结论。\n\n* 第二段条目一\n* 第二段条目二',
        detail:
          '详细操作步骤\n- 进入管理后台开启多维表格高级权限开关并保存生效',
      }}
      onFeedback={feedback}
    />,
  );
  expect(screen.getByText('第一段核心结论。')).toBeTruthy();
  expect(screen.queryByText('第二段条目一')).toBeNull();
  expect(screen.queryByText('详细操作步骤')).toBeNull();

  fireEvent.click(screen.getByRole('button', { name: '展开完整答案' }));
  expect(screen.getByText('第二段条目一')).toBeTruthy();
  expect(screen.getByText('详细操作步骤')).toBeTruthy();
  const text = container.textContent ?? '';
  expect(text.indexOf('第二段条目二')).toBeLessThan(
    text.indexOf('详细操作步骤'),
  );
  expect(text.indexOf('详细操作步骤')).toBeLessThan(
    text.indexOf('收起完整答案'),
  );
});

test('评价按会话和消息保存，旧实时事件不清空结果，重新进入从历史恢复', async () => {
  mock.submitMessageFeedback.mockResolvedValue('UP');
  const hook = renderHook(() => useHybridChat());
  await waitFor(() =>
    expect(hook.result.current.active?.historyReady).toBe(true),
  );
  await act(async () => {
    await hook.result.current.feedback('answer', 'DOWN');
  });
  expect(mock.submitMessageFeedback).toHaveBeenCalledWith(
    'conversation',
    'answer',
    'DOWN',
  );
  expect(hook.result.current.active?.messages[0].feedback).toBe('UP');
  act(() =>
    mock.event({
      type: 'message.created',
      conversation_id: 'conversation',
      payload: dto,
    }),
  );
  expect(hook.result.current.active?.messages[0].feedback).toBe('UP');
  await act(async () => {
    await hook.result.current.feedback('answer', 'DOWN');
  });
  expect(mock.submitMessageFeedback).toHaveBeenCalledTimes(1);
  hook.unmount();
  mock.listMessages.mockResolvedValue([{ ...dto, feedback: 'UP' }]);
  const restored = renderHook(() => useHybridChat());
  await waitFor(() =>
    expect(restored.result.current.active?.historyReady).toBe(true),
  );
  expect(restored.result.current.active?.messages[0].feedback).toBe('UP');
});

test('纯工具进度仅展示步骤条不显示深度思考，带推理时传递思考用时', () => {
  const feedback = vi.fn();
  const view = render(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'wo_progress_only',
        reasoning: '正在查询您的客服工单进度…',
        content: '已为您查询到近期工单。',
        status: 'success',
      }}
      onFeedback={feedback}
    />,
  );
  expect(screen.getByTestId('stepper')).toBeTruthy();
  expect(screen.getByText('查询您的客服工单进度')).toBeTruthy();
  expect(screen.queryByTestId('think')).toBeNull();

  view.rerender(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'deep_think_msg',
        reasoning: '正在检索相关文档…\n先核对企业版权限边界',
        thinkTime: 3,
        content: '配置步骤如下。',
        status: 'success',
      }}
      onFeedback={feedback}
    />,
  );
  expect(screen.getByTestId('stepper')).toBeTruthy();
  const think = screen.getByTestId('think');
  expect(think.getAttribute('data-think-time')).toBe('3');
  expect(think.getAttribute('data-collapsed')).toBe('true');
  fireEvent.click(screen.getByText('已深度思考'));
  expect(screen.getByText('先核对企业版权限边界')).toBeTruthy();
});

test('工单卡片渲染结构化条目与说明气泡，并支持一键触发进度追问', () => {
  const feedback = vi.fn();
  render(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'wo_card_msg',
        messageType: 'CARD',
        content: '已为您提交发票重开工单，请留意后续进展。',
        card: {
          type: 'work_order',
          title: '工单提交成功',
          action_text: '查询工单进度',
          work_orders: [
            {
              work_order_id: 1024,
              scene_code: 'invoice.reissue',
              scene_name: '发票重开',
              status: 'SUBMITTED',
              status_name: '已提交',
              title_summary: '抬头变更申请',
              progress: '工单已提交，等待客服受理',
              created_at: '2026-12-05 10:00:00',
            },
          ],
        },
      }}
      onFeedback={feedback}
    />,
  );
  expect(screen.getByText('工单提交成功')).toBeTruthy();
  expect(screen.getByText('发票重开')).toBeTruthy();
  expect(screen.getByText('#1024')).toBeTruthy();
  expect(screen.getByText('工单已提交，等待客服受理')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: '查询工单进度' }));
  expect(props.onAsk).toHaveBeenCalledWith('查询工单进度');
});

test.each([undefined, 'faq_src'])('客户回复不展示参考文档，faqId=%s', (faqId) => {
  const feedback = vi.fn();
  render(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'faq_with_sources',
        faqId,
        content: '支持在后台修改企业简称。',
        sources: [
          { key: 'https://example.com/doc-1', title: '企业信息设置指南' },
          { key: 'https://example.com/doc-1', title: '企业信息设置指南' },
        ],
      }}
      onFeedback={feedback}
    />,
  );
  expect(screen.getByText('支持在后台修改企业简称。')).toBeTruthy();
  expect(screen.queryByText('参考文档')).toBeNull();
  expect(screen.queryByRole('link', { name: '企业信息设置指南' })).toBeNull();
});

test('补充消息接力承接在途进度，流式空结束自动清理占位气泡', async () => {
  const { result, unmount } = renderHook(() => useHybridChat());
  await waitFor(() => expect(result.current.active?.historyReady).toBe(true));

  act(() => {
    result.current.send('帮我查发票');
  });
  const firstClientId = result.current.active!.messages.find(
    (item) => item.content === '帮我查发票',
  )!.clientMsgId;
  act(() =>
    mock.event({
      type: 'message.accepted',
      conversation_id: 'conversation',
      payload: {
        client_msg_id: firstClientId,
        message_id: 'u1',
        seq: 2,
        generation_id: 'gen_1',
        server_time: 200,
      },
    }),
  );
  act(() =>
    mock.event({
      type: 'ai.message.delta',
      conversation_id: 'conversation',
      payload: {
        generation_id: 'gen_1',
        reasoning: '正在检索相关文档…',
        text: '',
      },
    }),
  );

  // 用户在思考中途补发新消息触发 gen_2，新占位应承接上一轮进度
  act(() => {
    result.current.send('补充：是增值税专票');
  });
  const secondClientId = result.current.active!.messages.find(
    (item) => item.content === '补充：是增值税专票',
  )!.clientMsgId;
  act(() =>
    mock.event({
      type: 'message.accepted',
      conversation_id: 'conversation',
      payload: {
        client_msg_id: secondClientId,
        message_id: 'u2',
        seq: 3,
        generation_id: 'gen_2',
        server_time: 300,
      },
    }),
  );
  const relayed = result.current.active!.messages.find(
    (item) => item.id === 'delta_gen_2',
  );
  expect(relayed?.reasoning).toBe('正在检索相关文档…');

  // 若本轮因抢占作废收到空 finish，不残留空白“正在思考”气泡
  act(() =>
    mock.event({
      type: 'ai.message.finish',
      conversation_id: 'conversation',
      payload: { generation_id: 'gen_2', seq: 3 },
    }),
  );
  expect(
    result.current.active!.messages.some((item) => item.id === 'delta_gen_2'),
  ).toBe(false);
  unmount();
});

test('回答操作栏支持去除资料标签一键复制，点踩或无依据时展示转人工补救按钮', async () => {
  const writeText = vi.fn().mockResolvedValue(undefined);
  Object.defineProperty(navigator, 'clipboard', {
    configurable: true,
    value: { writeText },
  });
  const feedback = vi.fn().mockResolvedValue('DOWN');
  const view = render(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'copy_and_rescue',
        content:
          '请在后台开启单点登录开关。[资料1][资料 2](https://example.com/sso)',
      }}
      onFeedback={feedback}
    />,
  );
  fireEvent.click(screen.getByTitle('复制回答'));
  await waitFor(() =>
    expect(writeText).toHaveBeenCalledWith('请在后台开启单点登录开关。'),
  );
  expect(props.onToast).toHaveBeenCalledWith('已复制回答内容', 'success');
  expect(
    screen.queryByRole('button', { name: '未解决？转人工客服' }),
  ).toBeNull();

  fireEvent.click(screen.getByTitle('没用'));
  const rescue = await screen.findByRole('button', {
    name: '未解决？转人工客服',
  });
  fireEvent.click(rescue);
  expect(props.onTransfer).toHaveBeenCalledTimes(1);

  view.rerender(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'no_evidence_msg',
        aiReplyStatus: 'NO_EVIDENCE',
        content: '暂未检索到对应说明。',
      }}
      onFeedback={feedback}
    />,
  );
  expect(
    screen.getByRole('button', { name: '未解决？转人工客服' }),
  ).toBeTruthy();

  view.rerender(
    <MessageContent
      {...props}
      allowTransfer={false}
      message={{
        ...answer,
        id: 'no_evidence_human_mode',
        aiReplyStatus: 'NO_EVIDENCE',
        content: '暂未检索到对应说明。',
      }}
      onFeedback={feedback}
    />,
  );
  expect(
    screen.queryByRole('button', { name: '未解决？转人工客服' }),
  ).toBeNull();
});

test('模型超时与检索异常在转人工卡片和普通兜底气泡均提供一键重新提问', () => {
  const feedback = vi.fn();
  const view = render(
    <MessageContent
      {...props}
      retryQuestion="企业版如何配置单点登录？"
      message={{
        ...answer,
        id: 'err_handoff_card',
        messageType: 'CARD',
        aiReplyStatus: 'MODEL_TIMEOUT',
        content: '当前咨询人数较多，响应超时。',
        card: {
          type: 'human_handoff',
          title: '系统繁忙',
          description: '您可以重新提问或转接人工客服。',
          action_text: '转接人工客服',
        },
      }}
      onFeedback={feedback}
    />,
  );
  fireEvent.click(screen.getByRole('button', { name: '重新提问' }));
  expect(props.onAsk).toHaveBeenCalledWith('企业版如何配置单点登录？');

  view.rerender(
    <MessageContent
      {...props}
      retryQuestion="企业版如何配置单点登录？"
      message={{
        ...answer,
        id: 'err_plain_bubble',
        aiReplyStatus: 'RETRIEVAL_ERROR',
        content: '检索服务暂时不可用，请稍后再试。',
      }}
      onFeedback={feedback}
    />,
  );
  fireEvent.click(screen.getByRole('button', { name: '重新提问' }));
  expect(props.onAsk).toHaveBeenCalledTimes(2);
  fireEvent.click(screen.getByRole('button', { name: '转人工客服' }));
  expect(props.onTransfer).toHaveBeenCalledTimes(1);
});

test('FAQ 评价成功后同步写入会话本地缓存，旧事件回放不丢失评价态', async () => {
  mock.listMessages.mockResolvedValue([
    { ...dto, message_id: 'faq_m1', faq_id: 'faq_01' },
  ]);
  const hook = renderHook(() => useHybridChat());
  await waitFor(() =>
    expect(hook.result.current.active?.historyReady).toBe(true),
  );
  const feedback = vi.fn();
  const faqMessage = hook.result.current.active?.messages[0] ?? answer;
  render(
    <MessageContent
      {...props}
      message={faqMessage}
      onFeedback={feedback}
      onFaqFeedbackSaved={hook.result.current.cacheFaqFeedback}
    />,
  );
  fireEvent.click(screen.getByTitle('有用'));
  await waitFor(() =>
    expect(mock.submitFaqFeedback).toHaveBeenCalledWith('faq_m1', true),
  );
  await waitFor(() =>
    expect(hook.result.current.active?.messages[0].feedback).toBe('UP'),
  );
  act(() =>
    mock.event({
      type: 'message.created',
      conversation_id: 'conversation',
      payload: { ...dto, message_id: 'faq_m1', faq_id: 'faq_01' },
    }),
  );
  expect(hook.result.current.active?.messages[0].feedback).toBe('UP');
  hook.unmount();
});

test('深度思考进行中保持展开，正文到达后自动收起，但尊重用户手动操作', () => {
  const feedback = vi.fn();
  const view = render(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'delta_think_auto',
        seq: undefined,
        reasoning: '先分析发票抬头规则',
        content: '',
        status: 'updating',
      }}
      onFeedback={feedback}
    />,
  );
  const think = screen.getByTestId('think');
  expect(think.getAttribute('data-done')).toBe('false');
  expect(think.getAttribute('data-collapsed')).toBe('false');
  expect(screen.getByText('先分析发票抬头规则')).toBeTruthy();

  view.rerender(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'delta_think_auto',
        seq: undefined,
        reasoning: '先分析发票抬头规则',
        content: '可以按以下步骤重开：',
        status: 'updating',
      }}
      onFeedback={feedback}
    />,
  );
  expect(think.getAttribute('data-done')).toBe('true');
  expect(think.getAttribute('data-collapsed')).toBe('true');
  view.unmount();

  const manual = render(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'delta_think_manual',
        seq: undefined,
        reasoning: '人工展开查看推理细节',
        content: '',
        status: 'updating',
      }}
      onFeedback={feedback}
    />,
  );
  const manualThink = screen.getByTestId('think');
  const toggle = screen.getByText('思考中...');
  fireEvent.click(toggle);
  fireEvent.click(toggle);
  expect(manualThink.getAttribute('data-collapsed')).toBe('false');

  manual.rerender(
    <MessageContent
      {...props}
      message={{
        ...answer,
        id: 'delta_think_manual',
        seq: undefined,
        reasoning: '人工展开查看推理细节',
        content: '正文开始输出',
        status: 'updating',
      }}
      onFeedback={feedback}
    />,
  );
  expect(manualThink.getAttribute('data-done')).toBe('true');
  expect(manualThink.getAttribute('data-collapsed')).toBe('false');
});
