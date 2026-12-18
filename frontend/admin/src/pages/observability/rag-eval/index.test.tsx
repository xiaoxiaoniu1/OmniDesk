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
import RagEvalPage from './index';

const api = vi.hoisted(() => ({
  bootstrapDefaultDataset: vi.fn(),
  cancelRun: vi.fn(),
  compareRuns: vi.fn(),
  createDataset: vi.fn(),
  deleteCase: vi.fn(),
  deleteDataset: vi.fn(),
  getEvalHealth: vi.fn(),
  getEvalOverview: vi.fn(),
  getResult: vi.fn(),
  getRun: vi.fn(),
  importCases: vi.fn(),
  listCases: vi.fn(),
  listDatasets: vi.fn(),
  listResults: vi.fn(),
  listRuns: vi.fn(),
  listTraces: vi.fn(),
  promoteTrace: vi.fn(),
  reviewResult: vi.fn(),
  saveCase: vi.fn(),
  startOfflineRun: vi.fn(),
  startOnlineSample: vi.fn(),
}));

vi.mock('./api', () => ({
  ...api,
  RAGAS_METRICS: [
    'faithfulness',
    'response_relevancy',
    'context_precision',
    'context_recall',
    'factual_correctness',
  ],
}));

vi.mock('@ant-design/charts', () => ({
  Line: ({ data }: { data: unknown[] }) => (
    <div data-testid="line-chart">{data.length}</div>
  ),
  Column: ({ data }: { data: unknown[] }) => (
    <div data-testid="column-chart">{data.length}</div>
  ),
  Pie: ({ data }: { data: unknown[] }) => (
    <div data-testid="pie-chart">{data.length}</div>
  ),
}));

vi.mock('@ant-design/pro-components', () => {
  function MockProTable<T extends Record<string, unknown>>({
    actionRef,
    columns,
    headerTitle,
    onRow,
    request,
  }: {
    actionRef?: React.MutableRefObject<{ reload: () => Promise<void> } | null>;
    columns?: Array<{
      dataIndex?: string;
      title?: React.ReactNode;
      render?: (dom: unknown, row: T) => React.ReactNode;
    }>;
    headerTitle?: React.ReactNode;
    onRow?: (row: T) => { onClick?: () => void };
    request?: (params: { current: number; pageSize: number }) => Promise<{
      data: T[];
      success: boolean;
      total: number;
    }>;
  }) {
    const [rows, setRows] = useState<T[]>([]);
    useEffect(() => {
      let active = true;
      const load = async () => {
        if (!request) return;
        const result = await request({ current: 1, pageSize: 20 });
        if (active) setRows(result.data ?? []);
      };
      if (actionRef) actionRef.current = { reload: load };
      void load();
      return () => {
        active = false;
      };
    }, []);
    return (
      <section aria-label={String(headerTitle ?? '')}>
        {rows.map((row) => (
          <div key={String(row.resultId ?? row.caseId ?? row.traceId)}>
            <button type="button" onClick={() => onRow?.(row).onClick?.()}>
              {String(
                row.userInput ??
                  row.question ??
                  row.userQuestion ??
                  row.resultId,
              )}
            </button>
            {columns?.map((column) => (
              <span key={String(column.dataIndex ?? column.title)}>
                {column.render?.(null, row)}
              </span>
            ))}
          </div>
        ))}
      </section>
    );
  }

  const StatisticCard = ({
    statistic,
  }: {
    statistic?: {
      title?: React.ReactNode;
      value?: unknown;
      description?: React.ReactNode;
    };
  }) => (
    <div>
      {statistic?.title}
      {String(statistic?.value ?? '')}
      {statistic?.description}
    </div>
  );
  StatisticCard.Group = ({ children }: { children?: React.ReactNode }) => (
    <div>{children}</div>
  );
  StatisticCard.Statistic = ({
    title,
    value,
    trend,
  }: {
    title?: string;
    value?: unknown;
    trend?: 'up' | 'down';
  }) => (
    <span data-testid="delta-stat" data-trend={trend ?? 'none'}>
      {title}
      {String(value ?? '')}
    </span>
  );

  return {
    PageContainer: ({ children }: { children: React.ReactNode }) => (
      <main>{children}</main>
    ),
    ProTable: MockProTable,
    StatisticCard,
  };
});

const summary = {
  metrics: {
    faithfulness: { mean: 0.8, scored: 1, errors: 0 },
    response_relevancy: { mean: 0.7, scored: 1, errors: 0 },
    context_precision: { mean: 0.6, scored: 1, errors: 0 },
    context_recall: { mean: 0.5, scored: 1, errors: 0 },
    factual_correctness: { mean: 0.9, scored: 1, errors: 0 },
  },
  routing: { faqDirectRate: 0.4, faqBridgedRate: 0.2, accuracy: 0.75 },
  sourceEvidence: { passRate: 0.66 },
  rerank: { okRate: 1 },
  elapsedMs: { p50: 100, p95: 400 },
};

beforeEach(() => {
  for (const mock of Object.values(api)) {
    mock.mockReset();
  }
  api.getEvalHealth.mockResolvedValue({
    reachable: true,
    judgeConfigured: true,
    judgeModel: 'doubao-seed-2-1-pro-260915',
    embeddingReachable: true,
    message: '裁判引擎在线',
    judgeFingerprint: 'fp-1',
  });
  api.getEvalOverview.mockResolvedValue({
    latestRun: {
      runId: 'run-new',
      name: '新批次',
      status: 'SUCCEEDED',
      summary,
    },
    runningCount: 0,
    datasetCount: 1,
    trends: [
      { runId: 'run-bad', name: '失败批次', status: 'PARTIAL_FAILED', summary },
      { runId: 'run-old', name: '旧批次', status: 'SUCCEEDED', summary },
      { runId: 'run-new', name: '新批次', status: 'SUCCEEDED', summary },
    ],
    onlineChannelDistribution: [
      { name: 'FAQ_DIRECT', cnt: 3 },
      { name: 'RAG_DOC', cnt: 2 },
      { name: 'RAG_FAQ_BRIDGE', cnt: 1 },
      { name: 'NO_EVIDENCE', cnt: 1 },
    ],
    onlineFeedbackDistribution: [{ name: 'DOWN', cnt: 1 }],
  });
  api.listRuns.mockResolvedValue({
    total: 2,
    page: 1,
    size: 20,
    items: [
      {
        runId: 'run-new',
        name: '新批次',
        status: 'SUCCEEDED',
        totalCases: 2,
        generatedCases: 2,
        scoredCases: 2,
        failedCases: 0,
        summary,
        judgeConfig: {
          model: 'doubao-seed-2-1-pro-260915',
          fingerprint: 'fp-1',
        },
        configSnapshot: { indexSignature: 'idx', faqIndexVersion: 3 },
        channelMode: 'DUAL_CHANNEL',
        includeFaqBridge: true,
      },
      {
        runId: 'run-old',
        name: '旧批次',
        status: 'SUCCEEDED',
        totalCases: 2,
        generatedCases: 2,
        scoredCases: 2,
        failedCases: 0,
        summary,
        judgeConfig: { fingerprint: 'fp-1' },
        configSnapshot: {},
        channelMode: 'DUAL_CHANNEL',
        includeFaqBridge: true,
      },
    ],
  });
  api.listDatasets.mockResolvedValue([
    { datasetId: 'ds-1', name: '核心回归', caseCount: 2 },
  ]);
  api.listResults.mockResolvedValue({
    total: 1,
    items: [
      {
        resultId: 'result-1',
        userInput: '如何导出多维表格',
        actualChannel: 'RAG_DOC',
        reviewStatus: 'PENDING',
      },
    ],
  });
  api.getResult.mockResolvedValue({
    resultId: 'result-1',
    userInput: '如何导出多维表格',
    answerText: '可以从菜单导出。',
    referenceAnswer: '使用菜单导出。',
    rewrittenQueries: ['如何导出多维表格'],
    retrievedContexts: [{ docId: 'doc:help#0', text: '导出步骤', score: 0.9 }],
    usedSourceIds: ['doc:help#0'],
    missingEvidence: [],
    metricDetails: {
      faithfulness: {
        statements: ['可以从菜单导出'],
        verdicts: [{ verdict: 1 }],
      },
      factual_correctness: {
        verifications: [
          {
            statements: [
              {
                statement: '菜单支持直接导出',
                verdict: 1,
                reason: '回答与标准答案一致',
              },
            ],
          },
        ],
      },
    },
    reviewStatus: 'PENDING',
    reviewNote: '',
  });
  api.listCases.mockResolvedValue({
    total: 1,
    items: [
      {
        caseId: 'case-1',
        question: '自动化次数限制',
        expectedChannel: 'RAG',
        expectedBehavior: 'ANSWER',
        evidence: [],
      },
    ],
  });
  api.listTraces.mockResolvedValue({
    total: 1,
    items: [
      {
        traceId: 'trace-1',
        userQuestion: '点踩的真实问题',
        channel: 'NO_EVIDENCE',
        feedback: 'DOWN',
        answerStatus: 'NO_EVIDENCE',
        answerText: '暂未找到相关依据',
        rewrittenQueries: ['点踩的真实问题'],
        retrievedContexts: [
          { docId: 'doc:help#1', text: '参考上下文片段', score: 0.72 },
        ],
        usedSourceIds: [],
        faqBridged: false,
        elapsedMs: 120,
      },
    ],
  });
  api.startOfflineRun.mockResolvedValue({
    runId: 'run-next',
    name: '新评测',
    status: 'QUEUED',
    summary: {},
  });
  api.getRun.mockResolvedValue({
    runId: 'run-next',
    name: '新评测',
    status: 'QUEUED',
    summary: {},
  });
  api.startOnlineSample.mockResolvedValue({
    runId: 'run-online-1',
    name: '线上抽样',
    status: 'QUEUED',
    summary: {},
  });
  api.compareRuns.mockResolvedValue({
    beforeRunId: 'run-old',
    beforeRunName: '旧批次',
    afterRunId: 'run-new',
    afterRunName: '新批次',
    matchedCases: 1,
    improvedCases: 1,
    regressedCases: 0,
    unchangedCases: 0,
    beforeSummary: summary,
    afterSummary: summary,
    metricDelta: {
      faithfulness: 0.1,
      response_relevancy: -0.05,
      context_precision: 0,
    },
    changes: [
      {
        key: 'ext-1',
        externalId: 'ext-1',
        userInput: '如何导出多维表格',
        beforeChannel: 'RAG_DOC',
        afterChannel: 'FAQ_DIRECT',
        afterResultId: 'result-1',
        delta: { faithfulness: 0.1 },
      },
    ],
  });
  api.reviewResult.mockResolvedValue({
    resultId: 'result-1',
    reviewStatus: 'CONFIRMED',
    userInput: '如何导出多维表格',
    metricDetails: {},
    retrievedContexts: [],
    rewrittenQueries: [],
    usedSourceIds: [],
    missingEvidence: [],
  });
});

afterEach(cleanup);

test('四个页签、图表、发起评测、对比和白盒抽屉可以操作', async () => {
  render(<RagEvalPage />);

  expect(await screen.findByText('评测总览与对比')).toBeTruthy();
  expect(screen.getByText('Embedding 在线')).toBeTruthy();
  expect(screen.getByText('逐题诊断明细')).toBeTruthy();
  expect(screen.getByText('评测数据集')).toBeTruthy();
  expect(screen.getByText('线上抽样评测')).toBeTruthy();
  expect(await screen.findByTestId('line-chart')).toBeTruthy();
  expect(screen.getByTestId('line-chart').textContent).toBe('10');
  expect(screen.getByTestId('column-chart')).toBeTruthy();
  expect(screen.getByTestId('pie-chart')).toBeTruthy();
  expect(screen.getByText('忠实度')).toBeTruthy();
  expect(screen.getByText('80%')).toBeTruthy();
  expect(screen.getByLabelText('忠实度说明')).toBeTruthy();
  expect(screen.getByLabelText('FAQ 直答占比说明')).toBeTruthy();

  fireEvent.click(screen.getByRole('button', { name: '发起离线评测' }));
  fireEvent.click(await screen.findByRole('button', { name: '开始评测' }));
  await waitFor(() => expect(api.startOfflineRun).toHaveBeenCalled());

  fireEvent.click(screen.getByRole('button', { name: '版本对比' }));
  fireEvent.click(await screen.findByRole('button', { name: '开始对比' }));
  await waitFor(() =>
    expect(api.compareRuns).toHaveBeenCalledWith('run-old', 'run-new'),
  );
  expect(await screen.findByText('逐题涨跌明细')).toBeTruthy();
  const deltaStats = screen.getAllByTestId('delta-stat');
  expect(
    deltaStats.map((node) => ({
      text: node.textContent,
      trend: node.getAttribute('data-trend'),
    })),
  ).toEqual([
    { text: '较基线+10%', trend: 'up' },
    { text: '较基线-5%', trend: 'down' },
    { text: '较基线0%', trend: 'none' },
  ]);
  expect(screen.getByRole('button', { name: '退出对比' })).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: '退出对比' }));
  await waitFor(() => expect(screen.queryByText('逐题涨跌明细')).toBeNull());

  fireEvent.click(screen.getByText('逐题诊断明细'));
  fireEvent.click(
    await screen.findByRole('button', { name: '如何导出多维表格' }),
  );
  expect(await screen.findByText('可以从菜单导出')).toBeTruthy();
  expect(screen.getByText('可以从菜单导出。')).toBeTruthy();
  expect(screen.getByText('菜单支持直接导出')).toBeTruthy();
  expect(screen.getByText('回答与标准答案一致')).toBeTruthy();
  fireEvent.click(screen.getByRole('button', { name: '提交复核' }));
  await waitFor(() => expect(api.reviewResult).toHaveBeenCalled());

  fireEvent.click(screen.getByText('评测数据集'));
  expect(
    await screen.findByRole('button', { name: '自动化次数限制' }),
  ).toBeTruthy();
  fireEvent.click(screen.getByText('线上抽样评测'));
  expect(
    await screen.findByRole('button', { name: '点踩的真实问题' }),
  ).toBeTruthy();
  // 搜索框逐字输入不触发额外请求
  const traceCallsBeforeTyping = api.listTraces.mock.calls.length;
  fireEvent.change(screen.getByPlaceholderText('搜索问题或回答关键词'), {
    target: { value: '逐字' },
  });
  expect(api.listTraces.mock.calls.length).toBe(traceCallsBeforeTyping);
  // 点击“沉淀到测试集”不冒泡触发行点击详情抽屉
  fireEvent.click(screen.getAllByRole('button', { name: '沉淀到测试集' })[0]);
  expect(screen.queryByText('参考上下文片段')).toBeNull();
  fireEvent.click(screen.getByRole('button', { name: '查看详情' }));
  expect(await screen.findByText('暂未找到相关依据')).toBeTruthy();
  expect(screen.getByText('参考上下文片段')).toBeTruthy();
  expect(screen.getAllByRole('button', { name: '沉淀到测试集' }).length).toBeGreaterThan(0);
});
