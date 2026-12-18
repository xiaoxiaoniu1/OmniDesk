import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
} from '@testing-library/react';
import type React from 'react';
import { useEffect, useState } from 'react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import FaqAdminPage, { toFaqSavePayload } from './index';

const api = vi.hoisted(() => ({
  batchReviewFaq: vi.fn(),
  changeFaqStatus: vi.fn(),
  createFaqItem: vi.fn(),
  getFaqItem: vi.fn(),
  importFaq: vi.fn(),
  listFaqFeedback: vi.fn(),
  listFaqItems: vi.fn(),
  listFaqProducts: vi.fn(),
  listFaqQueryLogs: vi.fn(),
  previewFaqImport: vi.fn(),
  rebuildFaqIndex: vi.fn(),
  updateFaqItem: vi.fn(),
}));

vi.mock('./api', () => api);

vi.mock('@ant-design/pro-components', () => {
  const ProForm = ({ children }: { children?: React.ReactNode }) => (
    <form>{children}</form>
  );
  ProForm.Group = ({ children }: { children?: React.ReactNode }) => (
    <div>{children}</div>
  );
  ProForm.Item = ({ children }: { children?: React.ReactNode }) => (
    <div>{children}</div>
  );

  function MockProTable<T extends Record<string, unknown>>({
    actionRef,
    headerTitle,
    request,
    rowKey,
  }: {
    actionRef?: React.MutableRefObject<{ reload: () => Promise<void> } | null>;
    headerTitle?: React.ReactNode;
    request?: (params: { current: number; pageSize: number }) => Promise<{
      data: T[];
      success: boolean;
      total: number;
    }>;
    rowKey: string;
  }) {
    const [rows, setRows] = useState<T[]>([]);

    useEffect(() => {
      let active = true;
      const load = async () => {
        if (!request) return;
        const result = await request({ current: 1, pageSize: 20 });
        if (active) {
          setRows(result.data ?? []);
        }
      };
      if (actionRef) {
        actionRef.current = { reload: load };
      }
      void load();
      return () => {
        active = false;
        if (actionRef) {
          actionRef.current = null;
        }
      };
    }, []);

    return (
      <section aria-label={String(headerTitle ?? '')}>
        {rows.map((row) => (
          <div key={String(row[rowKey])}>
            {String(
              row.question ?? row.rawQuestion ?? row.faqQuestion ?? row[rowKey],
            )}
          </div>
        ))}
      </section>
    );
  }

  return {
    ModalForm: () => null,
    PageContainer: ({ children }: { children: React.ReactNode }) => (
      <main>{children}</main>
    ),
    ProForm,
    ProFormDigit: () => null,
    ProFormSelect: () => null,
    ProFormText: () => null,
    ProFormTextArea: () => null,
    ProTable: MockProTable,
  };
});

beforeEach(() => {
  Object.values(api).forEach((mock) => {
    mock.mockReset();
  });
  api.listFaqProducts.mockResolvedValue(['飞书文档']);
  api.listFaqItems.mockImplementation(
    async (params?: { needReview?: boolean }) =>
      params?.needReview
        ? {
            items: [
              {
                faqId: 'review-1',
                question: '待复核问题',
                status: 'DISABLED',
                priority: 10,
              },
            ],
            total: 1,
          }
        : {
            items: [
              {
                faqId: 'item-1',
                question: '词条问题',
                status: 'ENABLED',
                priority: 50,
              },
            ],
            total: 1,
          },
  );
  api.listFaqQueryLogs.mockResolvedValue({
    items: [
      {
        queryId: 'log-1',
        rawQuestion: '第一次查询日志',
        matchType: 'EXACT',
        latencyMs: 12,
        createdAt: '2026-11-28T00:00:00',
      },
    ],
    total: 1,
  });
  api.listFaqFeedback.mockResolvedValue({
    items: [
      {
        feedbackId: 'fb-1',
        faqId: 'item-1',
        faqQuestion: '反馈词条一',
        customerId: 'u1',
        helpful: true,
        createdAt: '2026-11-28T00:00:00',
      },
    ],
    total: 1,
  });
});

afterEach(cleanup);

test('FAQ 四个页签来回切换时自动刷新最新数据，首次打开不重复请求', async () => {
  render(<FaqAdminPage />);

  await screen.findByText('词条问题');
  expect(api.listFaqItems).toHaveBeenCalledTimes(1);
  expect(api.listFaqQueryLogs).not.toHaveBeenCalled();

  // 1. 首次切到「查询日志」，只由挂载触发一次加载
  fireEvent.click(screen.getByRole('tab', { name: '查询日志' }));
  await screen.findByText('第一次查询日志');
  expect(api.listFaqQueryLogs).toHaveBeenCalledTimes(1);

  // 2. 切回「词条管理」，触发刷新拿到最新词条
  api.listFaqItems.mockResolvedValueOnce({
    items: [
      {
        faqId: 'item-2',
        question: '最新词条问题',
        status: 'ENABLED',
        priority: 50,
      },
    ],
    total: 1,
  });
  fireEvent.click(screen.getByRole('tab', { name: '词条管理' }));
  await screen.findByText('最新词条问题');
  expect(api.listFaqItems).toHaveBeenCalledTimes(2);

  // 3. 再次切到「查询日志」，触发刷新拿到最新查询日志
  api.listFaqQueryLogs.mockResolvedValueOnce({
    items: [
      {
        queryId: 'log-2',
        rawQuestion: '最新查询日志',
        matchType: 'BM25',
        latencyMs: 8,
        createdAt: '2026-11-28T00:05:00',
      },
    ],
    total: 1,
  });
  fireEvent.click(screen.getByRole('tab', { name: '查询日志' }));
  await screen.findByText('最新查询日志');
  expect(api.listFaqQueryLogs).toHaveBeenCalledTimes(2);

  // 4. 「待复核」和「用户反馈」首次打开各拉一次，来回切时自动刷新
  fireEvent.click(screen.getByRole('tab', { name: '待复核' }));
  await screen.findByText('待复核问题');
  expect(api.listFaqItems).toHaveBeenCalledTimes(3);

  fireEvent.click(screen.getByRole('tab', { name: '用户反馈' }));
  await screen.findByText('反馈词条一');
  expect(api.listFaqFeedback).toHaveBeenCalledTimes(1);

  fireEvent.click(screen.getByRole('tab', { name: '待复核' }));
  await waitFor(() => expect(api.listFaqItems).toHaveBeenCalledTimes(4));

  fireEvent.click(screen.getByRole('tab', { name: '用户反馈' }));
  await waitFor(() => expect(api.listFaqFeedback).toHaveBeenCalledTimes(2));
});

test('编辑 FAQ 未展示 sourceVersion 表单项时保留原 sourceVersion 不被清空', () => {
  const payload = toFaqSavePayload(
    {
      product: '飞书文档',
      module: '权限',
      question: '如何开启外部共享',
      answerShort: '在右上角分享设置中开启',
      status: 'ENABLED',
      priority: 50,
    },
    false,
    'v2026.11',
  );
  expect(payload.sourceVersion).toBe('v2026.11');
});
