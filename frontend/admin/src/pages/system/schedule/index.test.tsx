import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import SchedulePage from './index';

const { request } = vi.hoisted(() => ({ request: vi.fn() }));
vi.mock('@umijs/max', () => ({ request }));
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
}));

const sampleTask = {
  id: 'task-1',
  cron: '*/30 * * * * *',
  script: 'im_session_maintenance',
  status: 'ENABLED' as const,
  description: '结束到期小会话并清理已完成 Outbox',
  nextRunAt: '2026-11-28T15:00:30',
  lastRunAt: '2026-11-28T15:00:00',
  updatedBy: '系统内置',
  updatedAt: '2026-11-28T14:30:00',
};

const sampleScripts = [
  {
    code: 'im_session_maintenance',
    name: 'IM 到期会话与 Outbox 清理',
    defaultCron: '*/30 * * * * *',
    defaultDescription: '结束到期小会话并清理已完成 Outbox',
  },
  {
    code: 'faq_query_log_cleanup',
    name: 'FAQ 查询日志过期清理',
    defaultCron: '0 * * * *',
    defaultDescription: '按保留期分批清理过期 FAQ 查询日志',
  },
];

const sampleLogs = {
  items: [
    {
      id: 1001,
      taskId: 'task-1',
      script: 'im_session_maintenance',
      pod: 'customer-service-pod-1',
      status: 'SUCCESS',
      result: '15:00:00.215(任务正常结束，未发现error)',
      executedAt: '2026-11-28T15:00:00',
      finishedAt: '2026-11-28T15:00:00.215',
      elapsedMs: 215,
    },
  ],
  total: 1,
  page: 1,
  pageSize: 10,
};

function mockInitial(tasks = [sampleTask]) {
  request.mockImplementation(
    async (
      url: string,
      opts?: { method?: string; params?: Record<string, unknown> },
    ) => {
      if (url === '/api/admin/system/schedules' && !opts?.method) {
        return { data: tasks };
      }
      if (url === '/api/admin/system/schedules/scripts') {
        return { data: sampleScripts };
      }
      if (url === '/api/admin/system/schedules/task-1/logs') {
        return { data: sampleLogs };
      }
      throw new Error(`unexpected request: ${url}`);
    },
  );
}

beforeEach(() => {
  request.mockReset();
});

afterEach(cleanup);

test('加载定时任务列表、支持关键词搜索与查看分页执行记录', async () => {
  mockInitial();
  render(<SchedulePage />);

  expect(screen.getByText('定时任务列表')).toBeTruthy();
  await screen.findByText('im_session_maintenance');

  const table = screen.getByRole('table');
  expect(
    within(table).getByRole('columnheader', { name: '任务时间' }),
  ).toBeTruthy();
  expect(
    within(table).getByRole('columnheader', { name: '任务脚本' }),
  ).toBeTruthy();
  expect(
    within(table).getByRole('columnheader', { name: '状态' }),
  ).toBeTruthy();
  expect(
    within(table).getByRole('columnheader', { name: '任务说明' }),
  ).toBeTruthy();
  expect(
    within(table).getByRole('columnheader', { name: '操作' }),
  ).toBeTruthy();
  expect(
    within(table).getByRole('columnheader', { name: '最近更新' }),
  ).toBeTruthy();

  // 打开任务执行记录弹窗
  const row = within(table).getByText('im_session_maintenance').closest('tr');
  expect(row).toBeTruthy();
  fireEvent.click(
    within(row as HTMLElement).getByRole('button', { name: '[记录]' }),
  );

  const dialog = await screen.findByRole('dialog');
  expect(
    await within(dialog).findByText('customer-service-pod-1'),
  ).toBeTruthy();
  expect(
    within(dialog).getByText('15:00:00.215(任务正常结束，未发现error)'),
  ).toBeTruthy();
});

test('支持编辑任务、切换开关状态与删除任务并调用对应接口', async () => {
  mockInitial();
  render(<SchedulePage />);
  await screen.findByText('im_session_maintenance');

  request.mockImplementation(
    async (
      url: string,
      opts?: { method?: string; data?: Record<string, unknown> },
    ) => {
      if (
        url === '/api/admin/system/schedules/task-1' &&
        opts?.method === 'PUT'
      ) {
        return {
          data: {
            ...sampleTask,
            description: '更新后的维护说明',
          },
        };
      }
      if (
        url === '/api/admin/system/schedules/task-1/status' &&
        opts?.method === 'POST'
      ) {
        return {
          data: {
            ...sampleTask,
            description: '更新后的维护说明',
            status: 'DISABLED',
          },
        };
      }
      if (
        url === '/api/admin/system/schedules/task-1' &&
        opts?.method === 'DELETE'
      ) {
        return { data: null };
      }
      return { data: [] };
    },
  );

  const table = screen.getByRole('table');
  const row = within(table).getByText('im_session_maintenance').closest('tr');
  expect(row).toBeTruthy();

  // 编辑任务
  fireEvent.click(
    within(row as HTMLElement).getByRole('button', { name: /编\s*辑/ }),
  );
  const descInput = await screen.findByPlaceholderText('请输入备注说明');
  fireEvent.change(descInput, { target: { value: '更新后的维护说明' } });
  fireEvent.click(screen.getByRole('button', { name: /保\s*存/ }));

  await waitFor(() =>
    expect(request).toHaveBeenCalledWith(
      '/api/admin/system/schedules/task-1',
      expect.objectContaining({
        method: 'PUT',
        data: expect.objectContaining({ description: '更新后的维护说明' }),
      }),
    ),
  );
  expect(await within(table).findByText('更新后的维护说明')).toBeTruthy();

  // 切换开关状态
  const updatedRow = within(table)
    .getByText('im_session_maintenance')
    .closest('tr');
  fireEvent.click(
    within(updatedRow as HTMLElement).getByRole('button', { name: '[开]' }),
  );
  fireEvent.click(await screen.findByRole('button', { name: /确\s*定/ }));
  await waitFor(() =>
    expect(request).toHaveBeenCalledWith(
      '/api/admin/system/schedules/task-1/status',
      { method: 'POST', data: { status: 'DISABLED' } },
    ),
  );
  expect(
    await within(updatedRow as HTMLElement).findByText('[关]'),
  ).toBeTruthy();

  // 删除任务
  const deleteBtn = within(updatedRow as HTMLElement).getByRole('button', {
    name: /删\s*除/,
  });
  await waitFor(() => expect(deleteBtn).not.toBeDisabled());
  fireEvent.click(deleteBtn);
  const deletePrompt = await screen.findByText(
    '确认删除任务「im_session_maintenance」？',
  );
  const deletePopover = (deletePrompt.closest('.ant-popover-inner') ??
    deletePrompt.closest('[role="tooltip"]') ??
    document.body) as HTMLElement;
  fireEvent.click(
    within(deletePopover).getByRole('button', { name: /确\s*定/ }),
  );
  await waitFor(() =>
    expect(request).toHaveBeenCalledWith('/api/admin/system/schedules/task-1', {
      method: 'DELETE',
    }),
  );
  await waitFor(() =>
    expect(within(table).queryByText('im_session_maintenance')).toBeNull(),
  );
});

test('打开添加任务弹窗校验 crontab 表达式，列表加载失败可重试', async () => {
  request
    .mockRejectedValueOnce(new Error('network'))
    .mockImplementation(async (url: string) => {
      if (url === '/api/admin/system/schedules/scripts') {
        return { data: sampleScripts };
      }
      return { data: [sampleTask] };
    });

  render(<SchedulePage />);
  fireEvent.click(await screen.findByRole('button', { name: /重\s*试/ }));
  await screen.findByText('im_session_maintenance');

  fireEvent.click(screen.getByRole('button', { name: '添加任务' }));
  const cronInput = await screen.findByLabelText('任务时间');
  fireEvent.change(cronInput, { target: { value: '* * *' } });
  fireEvent.click(screen.getByRole('button', { name: /保\s*存/ }));
  expect(
    await screen.findByText(
      '任务时间需为 5 位（分钟）或 6 位（秒）crontab 表达式',
    ),
  ).toBeTruthy();
});
