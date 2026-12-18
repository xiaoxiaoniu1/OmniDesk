import { render, screen } from '@testing-library/react';
import React from 'react';
import { beforeEach, expect, test, vi } from 'vitest';
import type { ConsultationRow } from '../api';
import ConsultationListPage, { filterConsultations } from './index';

const api = vi.hoisted(() => ({
  listConsultations: vi.fn(),
}));

const router = vi.hoisted(() => ({
  search: '',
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

vi.mock('../api', () => api);
vi.mock('@umijs/max', () => ({
  history: { push: router.push },
  useLocation: () => ({ search: router.search }),
}));
vi.mock('@ant-design/pro-components', () => ({
  PageContainer: ({
    title,
    subTitle,
    extra,
    children,
  }: {
    title?: React.ReactNode;
    subTitle?: React.ReactNode;
    extra?: React.ReactNode;
    children?: React.ReactNode;
  }) => (
    <main>
      <h1>{title}</h1>
      {subTitle ? <span>{subTitle}</span> : null}
      {extra}
      {children}
    </main>
  ),
  ProTable: ({
    columns,
    options,
    search,
    params,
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
    params?: Record<string, unknown>;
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
        void request(params ?? {}).then((res) => setRows(res.data));
      }
    }, [params, request]);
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
            <tr key={String(row.consultation_id ?? rIdx)}>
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
  api.listConsultations.mockReset();
  router.push.mockReset();
  router.search = '';
});

const sampleRows: ConsultationRow[] = [
  {
    consultation_id: 'conv-1001',
    user_id: 'user-2002',
    username: 'alice',
    nickname: 'Alice',
    session_count: 3,
    last_customer_message: '如何申请退款',
    last_reply_message: '请在订单详情页点击退款',
    last_reply_sender_type: 'STAFF',
    updated_at: new Date('2026-11-27T13:32:00+08:00').getTime(),
  },
  {
    consultation_id: 'conv-1002',
    user_id: 'user-3003',
    username: 'bob',
    nickname: 'bob',
    session_count: 1,
    last_customer_message: '怎么导出高清图',
    last_reply_message: '点击右上角导出按钮即可',
    last_reply_sender_type: 'AI',
    updated_at: new Date('2026-11-20T09:15:00+08:00').getTime(),
  },
];

test('咨询列表展示三列与顶部筛选项，并隐藏右上角工具栏图标', async () => {
  api.listConsultations.mockResolvedValue([sampleRows[0]]);

  render(<ConsultationListPage />);

  expect(await screen.findByText('如何申请退款')).toBeInTheDocument();
  expect(screen.getByText('最新内容')).toBeInTheDocument();
  expect(screen.getByText('用户信息')).toBeInTheDocument();
  expect(screen.getByText('设备信息')).toBeInTheDocument();

  expect(capturedTableProps.options).toBe(false);
  expect(capturedTableProps.search).toEqual({
    labelWidth: 'auto',
    defaultCollapsed: false,
  });
  expect(
    capturedTableProps.columns
      .filter((col) => col.hideInTable)
      .map((col) => col.title),
  ).toEqual(['对话时间', 'UID', '用户名', '咨询ID']);

  expect(screen.getByText('用户问：')).toBeInTheDocument();
  expect(screen.getByText('客服回复：')).toBeInTheDocument();
  expect(screen.getByText('请在订单详情页点击退款')).toBeInTheDocument();
  expect(screen.getByText(/对话时间：/)).toBeInTheDocument();

  expect(screen.getByText('conv-1001')).toBeInTheDocument();
  expect(screen.getByText('用户名：alice')).toBeInTheDocument();
  expect(screen.getByText('昵称：Alice')).toBeInTheDocument();
  expect(screen.getByText('user-2002')).toBeInTheDocument();
  expect(screen.getByText('小会话数：3')).toBeInTheDocument();
  expect(screen.getByText('暂无')).toBeInTheDocument();
});

test('支持按对话时间、UID、用户名和咨询ID筛选咨询列表', () => {
  expect(
    filterConsultations(sampleRows, {
      dateRange: ['2026-11-21', '2026-11-27'],
    }).map((item) => item.consultation_id),
  ).toEqual(['conv-1001']);

  expect(
    filterConsultations(sampleRows, {
      uid: 'user-3003',
    }).map((item) => item.consultation_id),
  ).toEqual(['conv-1002']);

  expect(
    filterConsultations(sampleRows, {
      username: 'alice',
    }).map((item) => item.consultation_id),
  ).toEqual(['conv-1001']);

  expect(
    filterConsultations(sampleRows, {
      consultationIdKeyword: '1002',
    }).map((item) => item.consultation_id),
  ).toEqual(['conv-1002']);
});
