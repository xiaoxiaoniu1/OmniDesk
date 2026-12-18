import { fireEvent, render, screen } from '@testing-library/react';
import React from 'react';
import { beforeEach, expect, test, vi } from 'vitest';
import AiSessionListPage from './ai';
import type { SessionRow } from './api';
import { filterSessions } from './SessionListView';
import SessionListPage from './sessions';

const api = vi.hoisted(() => ({
  listHumanSessions: vi.fn(),
  listAiSessions: vi.fn(),
}));

const router = vi.hoisted(() => ({
  push: vi.fn(),
}));

const capturedTableProps = vi.hoisted(() => ({
  options: undefined as unknown,
  search: undefined as unknown,
  columns: [] as Array<{
    title?: React.ReactNode;
    dataIndex?: string;
    hideInTable?: boolean;
  }>,
}));

vi.mock('./api', () => api);
vi.mock('@umijs/max', () => ({
  history: { push: router.push },
}));
vi.mock('@ant-design/pro-components', () => ({
  PageContainer: ({
    title,
    children,
  }: {
    title?: React.ReactNode;
    children?: React.ReactNode;
  }) => (
    <main>
      <h1>{title}</h1>
      {children}
    </main>
  ),
  ProTable: ({
    columns,
    options,
    search,
    request,
  }: {
    columns: Array<{
      title?: React.ReactNode;
      dataIndex?: string;
      hideInTable?: boolean;
      render?: (
        dom: unknown,
        record: Record<string, unknown>,
      ) => React.ReactNode;
    }>;
    options?: unknown;
    search?: unknown;
    request?: (
      p: Record<string, unknown>,
    ) => Promise<{ data: Array<Record<string, unknown>> }>;
  }) => {
    capturedTableProps.options = options;
    capturedTableProps.search = search;
    capturedTableProps.columns = columns;
    const visibleColumns = columns.filter((col) => !col.hideInTable);
    const [rows, setRows] = React.useState<Array<Record<string, unknown>>>([]);
    React.useEffect(() => {
      if (request) {
        void request({}).then((res) => setRows(res.data));
      }
    }, [request]);
    return (
      <table>
        <thead>
          <tr>
            {visibleColumns.map((col, idx) => (
              <th key={String(col.dataIndex ?? idx)}>{col.title}</th>
            ))}
          </tr>
        </thead>
        <tbody>
          {rows.map((row, rIdx) => (
            <tr key={String(row.session_id ?? rIdx)}>
              {visibleColumns.map((col, cIdx) => (
                <td key={String(col.dataIndex ?? cIdx)}>
                  {col.render
                    ? col.render(null, row)
                    : String(row[col.dataIndex ?? ''] ?? '')}
                </td>
              ))}
            </tr>
          ))}
        </tbody>
      </table>
    );
  },
}));

beforeEach(() => {
  api.listHumanSessions.mockReset();
  api.listAiSessions.mockReset();
  router.push.mockReset();
});

const humanRows: SessionRow[] = [
  {
    session_id: 'sess-human-1',
    consultation_id: 'conv-1001',
    user_id: 'user-2002',
    username: 'alice',
    nickname: 'Alice',
    mode: 'HUMAN_AGENT',
    status: 'OPEN',
    last_customer_message: '人工帮我看下订单',
    last_reply_message: '您好，这边马上核实',
    last_reply_sender_type: 'STAFF',
    updated_at: new Date('2026-11-27T14:15:00+08:00').getTime(),
  },
  {
    session_id: 'sess-human-2',
    consultation_id: 'conv-1002',
    user_id: 'user-3003',
    username: 'bob',
    nickname: 'bob',
    mode: 'CLOSED',
    status: 'ENDED',
    last_customer_message: '发票还没收到',
    last_reply_message: '已重发至您邮箱',
    last_reply_sender_type: 'STAFF',
    updated_at: new Date('2026-11-20T10:00:00+08:00').getTime(),
  },
];

const aiRows: SessionRow[] = [
  {
    session_id: 'sess-ai-1',
    consultation_id: 'conv-1001',
    user_id: 'user-2002',
    username: 'alice',
    nickname: 'Alice',
    mode: 'AI_AGENT',
    status: 'OPEN',
    last_customer_message: '怎么创建多维表格',
    last_reply_message: '在云文档右上角点击新建即可',
    last_reply_sender_type: 'AI',
    updated_at: new Date('2026-11-27T15:30:00+08:00').getTime(),
  },
];

test('人工会话列表展示筛选项、会话总结、最新内容、用户信息、设备信息与去大会话操作', async () => {
  api.listHumanSessions.mockResolvedValue([humanRows[0]]);

  render(<SessionListPage />);

  expect(await screen.findByText('人工帮我看下订单')).toBeInTheDocument();
  expect(screen.getByText('会话列表')).toBeInTheDocument();
  expect(screen.getByText('会话总结')).toBeInTheDocument();
  expect(screen.getByText('最新内容')).toBeInTheDocument();
  expect(screen.getByText('用户信息')).toBeInTheDocument();
  expect(screen.getByText('设备信息')).toBeInTheDocument();
  expect(screen.getByText('操作')).toBeInTheDocument();

  expect(capturedTableProps.options).toBe(false);
  expect(capturedTableProps.search).toEqual({
    labelWidth: 'auto',
    defaultCollapsed: false,
  });
  expect(
    capturedTableProps.columns
      .filter((col) => col.hideInTable)
      .map((col) => col.title),
  ).toEqual(['对话时间', 'UID', '用户名', '会话ID', '咨询ID']);

  expect(screen.getByText('用户问：')).toBeInTheDocument();
  expect(screen.getByText('客服回复：')).toBeInTheDocument();
  expect(screen.getByText('您好，这边马上核实')).toBeInTheDocument();
  expect(screen.getByText(/对话时间：/)).toBeInTheDocument();
  expect(screen.getByText('sess-human-1')).toBeInTheDocument();
  expect(screen.getByText('conv-1001')).toBeInTheDocument();
  expect(screen.getByText('用户名：alice')).toBeInTheDocument();
  expect(screen.getByText('昵称：Alice')).toBeInTheDocument();
  expect(screen.getByText('user-2002')).toBeInTheDocument();

  fireEvent.click(screen.getByRole('button', { name: '去大会话' }));
  expect(router.push).toHaveBeenCalledWith(
    '/consult/list?consultationId=conv-1001',
  );
});

test('AI 会话列表拉取助手小会话并支持跳转大会话', async () => {
  api.listAiSessions.mockResolvedValue(aiRows);

  render(<AiSessionListPage />);

  expect(await screen.findByText('怎么创建多维表格')).toBeInTheDocument();
  expect(screen.getByText('AI会话列表')).toBeInTheDocument();
  expect(screen.getByText('AI回复：')).toBeInTheDocument();
  expect(screen.getByText('在云文档右上角点击新建即可')).toBeInTheDocument();
  expect(screen.getByText('sess-ai-1')).toBeInTheDocument();
  expect(screen.getByText('会话总结')).toBeInTheDocument();
  expect(screen.getByText('设备信息')).toBeInTheDocument();

  fireEvent.click(screen.getByRole('button', { name: '去大会话' }));
  expect(router.push).toHaveBeenCalledWith(
    '/consult/list?consultationId=conv-1001',
  );
});

test('支持按对话时间、UID、用户名、会话ID和咨询ID筛选小会话列表', () => {
  expect(
    filterSessions(humanRows, {
      dateRange: ['2026-11-21', '2026-11-27'],
    }).map((item) => item.session_id),
  ).toEqual(['sess-human-1']);

  expect(
    filterSessions(humanRows, {
      uid: 'user-3003',
    }).map((item) => item.session_id),
  ).toEqual(['sess-human-2']);

  expect(
    filterSessions(humanRows, {
      username: 'alice',
    }).map((item) => item.session_id),
  ).toEqual(['sess-human-1']);

  expect(
    filterSessions(humanRows, {
      sessionIdKeyword: 'human-2',
    }).map((item) => item.session_id),
  ).toEqual(['sess-human-2']);

  expect(
    filterSessions(humanRows, {
      consultationIdKeyword: '1001',
    }).map((item) => item.session_id),
  ).toEqual(['sess-human-1']);
});

test('会话列表翻页或筛选复用已缓存列表，不重复全量拉接口', async () => {
  api.listHumanSessions.mockResolvedValue(humanRows);
  const { rerender } = render(<SessionListPage />);
  expect(await screen.findByText('人工帮我看下订单')).toBeInTheDocument();
  expect(api.listHumanSessions).toHaveBeenCalledTimes(1);

  rerender(<SessionListPage />);
  expect(api.listHumanSessions).toHaveBeenCalledTimes(1);
});
