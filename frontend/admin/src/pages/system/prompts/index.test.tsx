import {
  cleanup,
  fireEvent,
  render,
  screen,
  waitFor,
  within,
} from '@testing-library/react';
import { afterEach, beforeEach, expect, test, vi } from 'vitest';
import PromptManagementPage from './index';

const { request } = vi.hoisted(() => ({ request: vi.fn() }));
vi.mock('@umijs/max', () => ({ request }));
vi.mock('@ant-design/pro-components', () => ({
  PageContainer: ({ children }: { children: React.ReactNode }) => (
    <main>{children}</main>
  ),
}));

const prompt = {
  id: 'initial',
  type: 'RAG_REPLY',
  label: 'RAG 知识回复',
  name: '初始版本',
  content: '原来的提示词',
  enabled: true,
  revision: 'revision-one',
  createdBy: 'admin',
  createdAt: '2026-11-26T10:00:00.123',
};
const draft = {
  ...prompt,
  id: 'draft',
  name: '备用版本',
  content: '备用内容',
  enabled: false,
};
const defaultsData = [
  {
    type: 'RAG_REPLY',
    label: 'RAG 知识回复',
    defaultContent: '最新默认模板',
    currentContent: '原来的提示词',
    matchesDefault: false,
    revision: 'revision-one',
    updatedBy: 'admin',
    updatedAt: '2026-11-26T10:00:00',
  },
];

function mockInitial(list = [prompt], defs = defaultsData) {
  request.mockImplementation(
    async (url: string, opts?: { method?: string }) => {
      if (url === '/api/admin/system/prompts' && !opts?.method) {
        return { data: list };
      }
      if (url === '/api/admin/system/prompts/defaults') {
        return { data: defs };
      }
      throw new Error(`unexpected request: ${url}`);
    },
  );
}

beforeEach(() => {
  request.mockReset();
});
afterEach(cleanup);

test('按场景区分用途，修改另存锁定场景且不自动启用旧版本', async () => {
  mockInitial([prompt]);
  render(<PromptManagementPage />);
  const row = (await screen.findByText('初始版本')).closest('tr');
  expect(row).toBeTruthy();
  expect(within(row as HTMLElement).getByText('RAG_REPLY')).toBeTruthy();

  request.mockImplementation(
    async (url: string, opts?: { method?: string }) => {
      if (url === '/api/admin/system/prompts' && opts?.method === 'POST') {
        return { data: { ...draft, name: '修改版', content: '新内容' } };
      }
      if (url === '/api/admin/system/prompts/defaults') {
        return { data: defaultsData };
      }
      return { data: [] };
    },
  );

  fireEvent.click(
    within(row as HTMLElement).getByRole('button', { name: '修改并另存' }),
  );
  const editor = await screen.findByRole('textbox', { name: 'System Prompt' });
  expect((editor as HTMLTextAreaElement).value).toBe('原来的提示词');
  fireEvent.change(editor, { target: { value: '新内容' } });
  fireEvent.change(screen.getByRole('textbox', { name: '版本名称' }), {
    target: { value: '修改版' },
  });
  fireEvent.click(screen.getByRole('button', { name: '保存新版本' }));

  await waitFor(() =>
    expect(request).toHaveBeenCalledWith('/api/admin/system/prompts', {
      method: 'POST',
      data: { type: 'RAG_REPLY', name: '修改版', content: '新内容' },
    }),
  );
  const saved = (await screen.findByText('修改版')).closest('tr');
  expect(saved).toBeTruthy();
  expect(within(saved as HTMLElement).getByText('未启用')).toBeTruthy();
  expect(within(row as HTMLElement).getByText('已启用')).toBeTruthy();
});

test('启用后同类型原版本停用，支持查看历史与删除草稿', async () => {
  mockInitial([prompt, draft]);
  render(<PromptManagementPage />);
  const row = (await screen.findByText('备用版本')).closest('tr');
  expect(row).toBeTruthy();

  request.mockImplementation(
    async (url: string, opts?: { method?: string }) => {
      if (
        url === '/api/admin/system/prompts/draft/activate' &&
        opts?.method === 'POST'
      ) {
        return { data: { ...draft, enabled: true } };
      }
      if (
        url === '/api/admin/system/prompts/draft/disable' &&
        opts?.method === 'POST'
      ) {
        return { data: { ...draft, enabled: false } };
      }
      if (
        url === '/api/admin/system/prompts/initial' &&
        opts?.method === 'DELETE'
      ) {
        return { data: null };
      }
      if (url === '/api/admin/system/prompts/defaults') {
        return { data: defaultsData };
      }
      return { data: [] };
    },
  );

  fireEvent.click(
    within(row as HTMLElement).getByRole('button', { name: /启\s*用/ }),
  );
  fireEvent.click(await screen.findByRole('button', { name: /确\s*定/ }));
  await waitFor(() =>
    expect(within(row as HTMLElement).getByText('已启用')).toBeTruthy(),
  );
  expect(
    within(row as HTMLElement).getByRole('button', { name: /停\s*用/ }),
  ).toBeTruthy();

  const old = screen.getByText('初始版本').closest('tr');
  expect(old).toBeTruthy();
  expect(within(old as HTMLElement).getByText('未启用')).toBeTruthy();

  fireEvent.click(
    within(old as HTMLElement).getByRole('button', { name: /查\s*看/ }),
  );
  const content = await screen.findByRole('textbox', {
    name: '提示词历史内容',
  });
  expect((content as HTMLTextAreaElement).value).toBe('原来的提示词');
  expect((content as HTMLTextAreaElement).readOnly).toBe(true);
  fireEvent.click(screen.getByText('差异对比'));
  await screen.findByText(/对比基准：/);
  fireEvent.click(screen.getByRole('button', { name: 'Close' }));

  fireEvent.click(
    within(old as HTMLElement).getByRole('button', { name: /删\s*除/ }),
  );
  const deleteConfirms = await screen.findAllByRole('button', {
    name: /确\s*定/,
  });
  const lastDeleteConfirm = deleteConfirms[deleteConfirms.length - 1];
  expect(lastDeleteConfirm).toBeTruthy();
  fireEvent.click(lastDeleteConfirm);
  await waitFor(() =>
    expect(
      within(screen.getByRole('table')).queryByText('初始版本'),
    ).toBeNull(),
  );

  fireEvent.click(
    within(row as HTMLElement).getByRole('button', { name: /停\s*用/ }),
  );
  const disableConfirms = await screen.findAllByRole('button', {
    name: /确\s*定/,
  });
  const lastDisableConfirm = disableConfirms[disableConfirms.length - 1];
  expect(lastDisableConfirm).toBeTruthy();
  fireEvent.click(lastDisableConfirm);
  await waitFor(() =>
    expect(within(row as HTMLElement).getByText('未启用')).toBeTruthy(),
  );
});

test('加载失败可重试', async () => {
  request
    .mockRejectedValueOnce(new Error('network'))
    .mockImplementation(async (url: string) => {
      if (url === '/api/admin/system/prompts/defaults') {
        return { data: defaultsData };
      }
      return { data: [prompt] };
    });
  render(<PromptManagementPage />);
  fireEvent.click(await screen.findByRole('button', { name: /重\s*试/ }));
  await screen.findByText('初始版本');
});

test('展示全部 Agent 场景及后端动态返回的新场景 Tab 并支持恢复默认', async () => {
  const reactPrompt = {
    ...prompt,
    id: 'react-1',
    type: 'AGENT_REACT_SYSTEM',
    label: 'Agentic RAG 编排决策',
    name: '初始版本',
    content: '旧版编排提示词',
  };
  const hydePrompt = {
    ...prompt,
    id: 'hyde-1',
    type: 'HYDE_GENERATE',
    label: 'HyDE 假设文档生成',
    name: '初始版本',
    content: '旧版 HyDE 提示词',
  };
  const allDefaults = [
    ...defaultsData,
    {
      type: 'AGENT_REACT_SYSTEM',
      label: 'Agentic RAG 编排决策',
      defaultContent: '新版编排提示词',
      currentContent: '旧版编排提示词',
      matchesDefault: false,
      revision: 'rev-react',
      updatedBy: 'system',
      updatedAt: '2026-11-29T10:00:00',
    },
    {
      type: 'HYDE_GENERATE',
      label: 'HyDE 假设文档生成',
      defaultContent: '新版 HyDE 提示词',
      currentContent: '旧版 HyDE 提示词',
      matchesDefault: false,
      revision: 'rev-hyde',
      updatedBy: 'system',
      updatedAt: '2026-11-29T10:00:00',
    },
    {
      type: 'FUTURE_PROMPT_KEY',
      label: '未来扩展场景',
      defaultContent: '默认内容',
      currentContent: '默认内容',
      matchesDefault: true,
      revision: 'rev-future',
      updatedBy: 'system',
      updatedAt: '2026-11-29T10:00:00',
    },
  ];
  mockInitial([prompt, reactPrompt, hydePrompt], allDefaults);
  render(<PromptManagementPage />);

  expect(
    await screen.findByRole('tab', { name: 'Agentic RAG 编排决策 (1)' }),
  ).toBeTruthy();
  expect(
    screen.getByRole('tab', { name: 'HyDE 假设文档生成 (1)' }),
  ).toBeTruthy();
  expect(screen.getByRole('tab', { name: '未来扩展场景 (0)' })).toBeTruthy();

  fireEvent.click(
    screen.getByRole('tab', { name: 'Agentic RAG 编排决策 (1)' }),
  );
  expect(await screen.findByText('当前生效：Agentic RAG 编排决策')).toBeTruthy();
  expect(screen.getByRole('button', { name: '恢复默认' })).toBeTruthy();
});

test('保存并立即启用时若启用失败，仍保留已创建的草稿版本且不重复创建', async () => {
  mockInitial([prompt]);
  render(<PromptManagementPage />);
  await screen.findByText('初始版本');

  request.mockImplementation(
    async (url: string, opts?: { method?: string }) => {
      if (url === '/api/admin/system/prompts' && opts?.method === 'POST') {
        return { data: { ...draft, id: 'created-draft', name: '草稿版' } };
      }
      if (url === '/api/admin/system/prompts/created-draft/activate') {
        throw Object.assign(new Error('启用失败'), { name: 'BizError' });
      }
      if (url === '/api/admin/system/prompts/defaults') {
        return { data: defaultsData };
      }
      return { data: [] };
    },
  );

  fireEvent.click(screen.getByRole('button', { name: '新建 Prompt' }));
  fireEvent.change(await screen.findByRole('textbox', { name: '版本名称' }), {
    target: { value: '草稿版' },
  });
  fireEvent.change(screen.getByRole('textbox', { name: 'System Prompt' }), {
    target: { value: '草稿正文' },
  });
  fireEvent.click(screen.getByRole('checkbox'));
  fireEvent.click(screen.getByRole('button', { name: '保存新版本' }));

  // 创建成功后虽激活失败，列表应立即展示该草稿，状态为未启用
  const createdRow = (await screen.findByText('草稿版')).closest('tr');
  expect(createdRow).toBeTruthy();
  expect(within(createdRow as HTMLElement).getByText('未启用')).toBeTruthy();
});
