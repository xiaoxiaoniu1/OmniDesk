import { Column, Line, Pie } from '@ant-design/charts';
import { ExclamationCircleOutlined } from '@ant-design/icons';
import type { ActionType, ProColumns } from '@ant-design/pro-components';
import {
  PageContainer,
  ProTable,
  StatisticCard,
} from '@ant-design/pro-components';
import {
  Alert,
  Button,
  Card,
  DatePicker,
  Descriptions,
  Drawer,
  Flex,
  Form,
  Input,
  InputNumber,
  Modal,
  message,
  Progress,
  Segmented,
  Select,
  Space,
  Switch,
  Table,
  type TableColumnsType,
  Tabs,
  Tag,
  Tooltip,
  Typography,
} from 'antd';
import { useEffect, useRef, useState } from 'react';
import {
  bootstrapDefaultDataset,
  cancelRun,
  compareRuns,
  createDataset,
  deleteCase,
  deleteDataset,
  type EvalCase,
  type EvalCompare,
  type EvalCompareChange,
  type EvalDataset,
  type EvalHealth,
  type EvalOverview,
  type EvalResult,
  type EvalRun,
  type EvalTrace,
  getEvalHealth,
  getEvalOverview,
  getResult,
  getRun,
  importCases,
  listCases,
  listDatasets,
  listResults,
  listRuns,
  listTraces,
  promoteTrace,
  RAGAS_METRICS,
  type RunSummary,
  reviewResult,
  saveCase,
  startOfflineRun,
  startOnlineSample,
} from './api';

const METRIC_LABEL: Record<string, string> = {
  faithfulness: '忠实度',
  response_relevancy: '答案相关性',
  context_precision: '上下文精确率',
  context_recall: '上下文召回率',
  factual_correctness: '事实正确性',
};

const METRIC_TIP: Record<string, string> = {
  faithfulness: '回答是否完全依据搜到的资料，有没有瞎编（越高越防幻觉）',
  response_relevancy: '回答是否紧扣用户提问，有没有答非所问（越高越切题）',
  context_precision: '搜出来排在前面的资料有没有用、够不够准（需填标准答案）',
  context_recall: '答对问题需要的关键资料有没有全部搜全（需填标准答案）',
  factual_correctness:
    '回答与标准答案的事实吻合度；补充额外内容过多会拉低分数（需填标准答案）',
};

const OVERVIEW_METRIC_TIP = {
  faqDirectRate: '直接命中常见问题库秒回的比例，未调用大模型生成',
  faqBridgedRate: '未直答 FAQ，但把相近 FAQ 一并送给 RAG 辅助作答的比例',
  routingAccuracy: '实际走的通道（FAQ / RAG / 拒答）与题目预期一致的比例',
  sourceEvidencePassRate: '检索结果同时命中目标文档和全部关键证据词的比例',
  rerankOkRate: '精排模型正常返回排序结果的成功率（不含无需精排的直答题）',
  p50: '中位响应耗时，一半的题目都在这个时间内答完',
  p95: '长尾响应耗时，95% 的题目都在这个时间内答完',
  compareDelta: '版本对比中，相比基线得分提升和下降的题目数量',
} as const;

function MetricLabel({ label, tip }: { label: string; tip: string }) {
  return (
    <Space size={4}>
      <span>{label}</span>
      <Tooltip title={tip}>
        <ExclamationCircleOutlined aria-label={`${label}说明`} />
      </Tooltip>
    </Space>
  );
}

const CHANNEL_LABEL: Record<string, string> = {
  FAQ_DIRECT: 'FAQ 直答',
  RAG_DOC: '纯文档 RAG',
  RAG_FAQ_BRIDGE: 'RAG+FAQ 灰区',
  AGENT_DIRECT: 'Agent 通用直答',
  HANDOFF_CARD: '转人工卡片',
  NO_EVIDENCE: '无依据',
  ERROR: '异常',
};

const STATUS_LABEL: Record<string, string> = {
  QUEUED: '排队',
  GENERATING: '生成中',
  SCORING: '评分中',
  SUCCEEDED: '成功',
  PARTIAL_FAILED: '部分失败',
  FAILED: '失败',
  CANCELLED: '已取消',
};

const REVIEW_OPTIONS = [
  { value: 'PENDING', label: '待复核' },
  { value: 'MANUAL', label: '需人工看' },
  { value: 'CONFIRMED', label: '确认问题' },
  { value: 'FALSE_POSITIVE', label: '误报' },
  { value: 'FIXED', label: '已修复' },
  { value: 'GENERATION_FAILURE', label: '生成失败' },
];

const BEHAVIOR_OPTIONS = [
  { value: 'ANSWER', label: '正常作答（ANSWER）' },
  { value: 'NO_ANSWER', label: '无依据拒答（NO_ANSWER）' },
  { value: 'OUT_OF_SCOPE', label: '超范围拒答（OUT_OF_SCOPE）' },
];

const RUNNING = ['QUEUED', 'GENERATING', 'SCORING'];
const COMPLETED = ['SUCCEEDED', 'PARTIAL_FAILED'];

function percent(value?: number | null) {
  if (value == null || Number.isNaN(value)) return '-';
  return `${Math.round(value * 1000) / 10}%`;
}

function roundedDeltaPercent(value: number) {
  const rounded = Math.round(value * 1000) / 10;
  return Object.is(rounded, -0) ? 0 : rounded;
}

function signedDelta(value?: number | null) {
  if (value == null || Number.isNaN(value)) return '-';
  const rounded = roundedDeltaPercent(value);
  return `${rounded > 0 ? '+' : ''}${rounded}%`;
}

interface AuditVerdictRow {
  statement: string;
  verdict?: number;
  reason?: string;
  group?: string;
}

interface AuditEntry {
  metric: string;
  statements: string[];
  verdicts: AuditVerdictRow[];
  rawFallback?: string;
}

function extractVerdictRows(raw: unknown, group?: string): AuditVerdictRow[] {
  if (!raw) return [];
  if (Array.isArray(raw)) {
    return raw.flatMap((item, index) => {
      if (!item || typeof item !== 'object') return [];
      const record = item as Record<string, unknown>;
      if (Array.isArray(record.statements)) {
        const label =
          group ??
          (raw.length === 2
            ? index === 0
              ? '精确率核验（回答 → 标准答案）'
              : '召回率核验（标准答案 → 回答）'
            : `核验 #${index + 1}`);
        return extractVerdictRows(record.statements, label);
      }
      if (
        'statement' in record ||
        'verdict' in record ||
        'reason' in record
      ) {
        return [
          {
            statement: record.statement ? String(record.statement) : '',
            verdict:
              typeof record.verdict === 'number' ? record.verdict : undefined,
            reason: record.reason ? String(record.reason) : undefined,
            group,
          },
        ];
      }
      return [];
    });
  }
  if (typeof raw === 'object') {
    const record = raw as Record<string, unknown>;
    if (Array.isArray(record.statements)) {
      return extractVerdictRows(record.statements, group);
    }
  }
  return [];
}

function auditEntries(details: Record<string, unknown> | undefined): AuditEntry[] {
  if (!details) return [];
  return Object.entries(details).map(([metric, raw]) => {
    const detail =
      raw && typeof raw === 'object' ? (raw as Record<string, unknown>) : {};
    const statements = Array.isArray(detail.statements)
      ? detail.statements.map(String)
      : [];
    const verdicts = [
      ...extractVerdictRows(detail.verdicts),
      ...extractVerdictRows(detail.verifications),
    ];
    const hasUnknownPayload =
      statements.length === 0 &&
      verdicts.length === 0 &&
      (detail.verdicts != null || detail.verifications != null);
    return {
      metric,
      statements,
      verdicts,
      rawFallback: hasUnknownPayload
        ? JSON.stringify(detail.verdicts ?? detail.verifications)
        : undefined,
    };
  });
}

function meanOf(summary: RunSummary | undefined, metric: string) {
  const mean = summary?.metrics?.[metric]?.mean;
  return typeof mean === 'number' ? mean : null;
}

function progressOf(run?: EvalRun | null) {
  if (!run?.totalCases) return 0;
  if (!RUNNING.includes(run.status)) return 100;
  const generated = run.generatedCases / run.totalCases;
  const scored = run.scoredCases / run.totalCases;
  if (run.status === 'QUEUED') return 5;
  if (run.status === 'GENERATING') return Math.round(5 + generated * 45);
  return Math.round(50 + scored * 50);
}

function readName(row: Record<string, unknown>) {
  return String(row.name ?? row.channel ?? '未知');
}

function readCount(row: Record<string, unknown>) {
  const raw = row.cnt ?? row.count ?? row.value ?? 0;
  const value = typeof raw === 'number' ? raw : Number(raw);
  return Number.isFinite(value) ? value : 0;
}

function isHandledRequestError(error: unknown): boolean {
  if (!error || typeof error !== 'object') return false;
  const record = error as { name?: unknown; response?: unknown; request?: unknown };
  return (
    record.name === 'BizError' ||
    Boolean(record.response) ||
    Boolean(record.request)
  );
}

function runSafely(task: () => Promise<void>) {
  return task().catch((error: unknown) => {
    if (isHandledRequestError(error)) return;
    message.error(
      error instanceof Error && error.message
        ? error.message
        : '操作失败，请稍后重试',
    );
  });
}

/** 管理后台 RAG 评测：总览图表、逐题白盒、数据集和线上抽样。 */
export default function RagEvalPage() {
  const [tab, setTab] = useState('overview');
  const [health, setHealth] = useState<EvalHealth | null>(null);
  const [overview, setOverview] = useState<EvalOverview | null>(null);
  const [runs, setRuns] = useState<EvalRun[]>([]);
  const [selected, setSelected] = useState<EvalRun | null>(null);
  const [datasets, setDatasets] = useState<EvalDataset[]>([]);
  const [datasetId, setDatasetId] = useState<string>();
  const [loadFailed, setLoadFailed] = useState(false);
  const [compare, setCompare] = useState<EvalCompare | null>(null);
  const [columnMode, setColumnMode] = useState<'overall' | 'channel'>(
    'overall',
  );
  const [startOpen, setStartOpen] = useState(false);
  const [compareOpen, setCompareOpen] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [detail, setDetail] = useState<EvalResult | null>(null);
  const [detailOpen, setDetailOpen] = useState(false);
  const [traceDetail, setTraceDetail] = useState<EvalTrace | null>(null);
  const [traceDetailOpen, setTraceDetailOpen] = useState(false);
  const [caseOpen, setCaseOpen] = useState(false);
  const [importOpen, setImportOpen] = useState(false);
  const [datasetOpen, setDatasetOpen] = useState(false);
  const [promoteOpen, setPromoteOpen] = useState(false);
  const [sampleOpen, setSampleOpen] = useState(false);
  const [activeTrace, setActiveTrace] = useState<EvalTrace | null>(null);
  const [selectedTraceIds, setSelectedTraceIds] = useState<string[]>([]);
  const [channelFilter, setChannelFilter] = useState<string>();
  const [reviewFilter, setReviewFilter] = useState<string>();
  const [behaviorFilter, setBehaviorFilter] = useState<string>();
  const [resultKeywordInput, setResultKeywordInput] = useState('');
  const [resultKeyword, setResultKeyword] = useState<string>();
  const [lowScoreOnly, setLowScoreOnly] = useState(false);
  const [traceChannel, setTraceChannel] = useState<string>();
  const [traceFeedback, setTraceFeedback] = useState<string>();
  const [traceStatus, setTraceStatus] = useState<string>();
  const [traceBridged, setTraceBridged] = useState<boolean>();
  const [traceKeywordInput, setTraceKeywordInput] = useState('');
  const [traceKeyword, setTraceKeyword] = useState<string>();
  const [traceTimeRange, setTraceTimeRange] = useState<[string, string]>();
  const resultRef = useRef<ActionType>(null);
  const caseRef = useRef<ActionType>(null);
  const traceRef = useRef<ActionType>(null);
  const [startForm] = Form.useForm();
  const [compareForm] = Form.useForm();
  const [caseForm] = Form.useForm();
  const [importForm] = Form.useForm();
  const [datasetForm] = Form.useForm();
  const [reviewForm] = Form.useForm();
  const [promoteForm] = Form.useForm();
  const [sampleForm] = Form.useForm();

  const refreshDatasets = async () => {
    const next = await listDatasets();
    setDatasets(next);
    return next;
  };

  const reloadBoard = async () => {
    const [nextHealth, nextOverview, nextRuns, nextDatasets] =
      await Promise.all([
        getEvalHealth(),
        getEvalOverview(),
        listRuns({ page: 1, size: 20 }),
        listDatasets(),
      ]);
    setHealth(nextHealth);
    setOverview(nextOverview);
    setRuns(nextRuns.items);
    setDatasets(nextDatasets);
    setSelected((current) => {
      const matched = nextRuns.items.find(
        (item) => item.runId === current?.runId,
      );
      return matched ?? nextOverview.latestRun ?? nextRuns.items[0] ?? null;
    });
    setDatasetId((current) => current ?? nextDatasets[0]?.datasetId);
    setLoadFailed(false);
  };

  useEffect(() => {
    let alive = true;
    reloadBoard().catch(() => {
      if (alive) setLoadFailed(true);
    });
    return () => {
      alive = false;
    };
  }, []);

  useEffect(() => {
    if (!selected || !RUNNING.includes(selected.status)) return;
    let active = true;
    const polledRunId = selected.runId;
    const timer = window.setInterval(() => {
      getRun(polledRunId)
        .then((run) => {
          if (!active) return;
          // 仅当当前仍停留在被轮询的批次时才更新 selected，防止切换批次后被旧轮询响应覆盖
          setSelected((current) =>
            current?.runId === polledRunId ? run : current,
          );
          setRuns((current) =>
            current.map((item) => (item.runId === run.runId ? run : item)),
          );
          if (!RUNNING.includes(run.status)) {
            getEvalOverview()
              .then((nextOverview) => {
                if (active) setOverview(nextOverview);
              })
              .catch(() => undefined);
          }
        })
        .catch(() => undefined);
    }, 2000);
    return () => {
      active = false;
      window.clearInterval(timer);
    };
  }, [selected?.runId, selected?.status]);

  const completedRuns = runs.filter((run) => COMPLETED.includes(run.status));
  const summary = compare?.afterSummary ?? selected?.summary;
  const lineData = (overview?.trends ?? [])
    .filter((point) => !point.status || point.status === 'SUCCEEDED')
    .flatMap((point) =>
      RAGAS_METRICS.flatMap((metric) => {
        const score = meanOf(point.summary, metric);
        return score == null
          ? []
          : [{ batch: point.name, metric: METRIC_LABEL[metric], score }];
      }),
    );
  const columnData = compare
    ? RAGAS_METRICS.flatMap((metric) => {
        const rows = [];
        const before = meanOf(compare.beforeSummary, metric);
        const after = meanOf(compare.afterSummary, metric);
        if (before != null)
          rows.push({
            metric: METRIC_LABEL[metric],
            batch: compare.beforeRunName,
            score: before,
          });
        if (after != null)
          rows.push({
            metric: METRIC_LABEL[metric],
            batch: compare.afterRunName,
            score: after,
          });
        return rows;
      })
    : columnMode === 'channel'
      ? Object.entries(selected?.summary?.channelMetrics ?? {}).flatMap(
          ([channel, metricsMap]) =>
            RAGAS_METRICS.flatMap((metric) => {
              const score = metricsMap?.[metric];
              return typeof score === 'number'
                ? [
                    {
                      metric: METRIC_LABEL[metric],
                      batch: CHANNEL_LABEL[channel] ?? channel,
                      score,
                    },
                  ]
                : [];
            }),
        )
      : RAGAS_METRICS.flatMap((metric) => {
          const score = meanOf(selected?.summary, metric);
          return score == null
            ? []
            : [
                {
                  metric: METRIC_LABEL[metric],
                  batch: selected?.name ?? '当前批次',
                  score,
                },
              ];
        });
  const pieData = (overview?.onlineChannelDistribution ?? []).map((row) => ({
    type: CHANNEL_LABEL[readName(row)] ?? readName(row),
    value: readCount(row),
  }));

  const openStart = () => {
    startForm.setFieldsValue({
      datasetId: datasetId ?? datasets[0]?.datasetId,
      channelMode: 'DUAL_CHANNEL',
      includeFaqBridge: true,
      metrics: [...RAGAS_METRICS],
    });
    setStartOpen(true);
  };

  const submitStart = async () => {
    const values = await startForm.validateFields();
    setSubmitting(true);
    try {
      const run = await startOfflineRun(values);
      message.success('离线评测已提交');
      setStartOpen(false);
      setCompare(null);
      setSelected(run);
      await reloadBoard();
      setSelected(run);
    } finally {
      setSubmitting(false);
    }
  };

  const openCompare = () => {
    const candidates = completedRuns.length > 0 ? completedRuns : runs;
    compareForm.setFieldsValue({
      beforeRunId: candidates[1]?.runId ?? candidates[0]?.runId,
      afterRunId: candidates[0]?.runId,
    });
    setCompareOpen(true);
  };

  const submitCompare = async () => {
    const values = await compareForm.validateFields();
    setSubmitting(true);
    try {
      const result = await compareRuns(values.beforeRunId, values.afterRunId);
      setCompare(result);
      setCompareOpen(false);
      message.success('已按同一裁判指纹完成对比');
    } finally {
      setSubmitting(false);
    }
  };

  const openDetailById = async (resultId: string) => {
    const full = await getResult(resultId);
    setDetail(full);
    reviewForm.setFieldsValue({
      reviewStatus: full.reviewStatus ?? 'PENDING',
      reviewNote: full.reviewNote ?? '',
    });
    setDetailOpen(true);
  };

  const openDetail = async (row: EvalResult) => {
    await openDetailById(row.resultId);
  };

  const submitReview = async () => {
    if (!detail) return;
    const values = await reviewForm.validateFields();
    const saved = await reviewResult(
      detail.resultId,
      values.reviewStatus,
      values.reviewNote ?? '',
    );
    setDetail(saved);
    message.success('复核已保存');
    resultRef.current?.reload();
  };

  const compareColumns: TableColumnsType<EvalCompareChange> = [
    { title: '题号', dataIndex: 'externalId', width: 130 },
    { title: '问题', dataIndex: 'userInput', ellipsis: true },
    {
      title: '通道变化',
      key: 'channelChange',
      width: 190,
      render: (_, row) => {
        const before =
          CHANNEL_LABEL[row.beforeChannel ?? ''] ?? row.beforeChannel ?? '-';
        const after =
          CHANNEL_LABEL[row.afterChannel ?? ''] ?? row.afterChannel ?? '-';
        return before === after ? (
          <Tag>{after}</Tag>
        ) : (
          <Space size="small">
            <Tag>{before}</Tag>
            <Typography.Text>→</Typography.Text>
            <Tag color="processing">{after}</Tag>
          </Space>
        );
      },
    },
    ...RAGAS_METRICS.map((metric) => ({
      title: METRIC_LABEL[metric],
      key: metric,
      width: 105,
      render: (_: unknown, row: EvalCompareChange) => {
        const diff = row.delta?.[metric];
        if (diff == null) return '-';
        const color = diff > 0.005 ? 'success' : diff < -0.005 ? 'error' : 'default';
        return <Tag color={color}>{signedDelta(diff)}</Tag>;
      },
    })),
    {
      title: '操作',
      key: 'action',
      width: 110,
      render: (_, row) =>
        row.afterResultId ? (
          <Button
            type="link"
            onClick={(event) => {
              event.stopPropagation();
              void runSafely(() => openDetailById(row.afterResultId ?? ''));
            }}
          >
            查看白盒
          </Button>
        ) : null,
    },
  ];

  const resultColumns: ProColumns<EvalResult>[] = [
    { title: '题号', dataIndex: 'externalId', width: 140 },
    { title: '问题', dataIndex: 'userInput', ellipsis: true },
    {
      title: '实际通道',
      dataIndex: 'actualChannel',
      width: 140,
      render: (_, row) =>
        CHANNEL_LABEL[row.actualChannel ?? ''] ?? row.actualChannel,
    },
    {
      title: '意图 / 策略',
      key: 'intentStrategy',
      width: 190,
      render: (_, row) =>
        row.intent || row.retrievalStrategy ? (
          <Space wrap size="small">
            {row.intent ? <Tag color="purple">{row.intent}</Tag> : null}
            {row.retrievalStrategy ? (
              <Tag color="cyan">{row.retrievalStrategy}</Tag>
            ) : null}
          </Space>
        ) : (
          '-'
        ),
    },
    {
      title: '忠实度',
      dataIndex: 'faithfulness',
      width: 90,
      render: (_, row) => percent(row.faithfulness),
    },
    {
      title: '相关性',
      dataIndex: 'responseRelevancy',
      width: 90,
      render: (_, row) => percent(row.responseRelevancy),
    },
    { title: '复核', dataIndex: 'reviewStatus', width: 120 },
  ];

  const caseColumns: ProColumns<EvalCase>[] = [
    { title: '题号', dataIndex: 'externalId', width: 140 },
    { title: '问题', dataIndex: 'question', ellipsis: true },
    { title: '预期通道', dataIndex: 'expectedChannel', width: 110 },
    { title: '预期行为', dataIndex: 'expectedBehavior', width: 120 },
    {
      title: '操作',
      valueType: 'option',
      width: 140,
      render: (_, row) => [
        <Button
          key="edit"
          type="link"
          onClick={(event) => {
            event.stopPropagation();
            caseForm.setFieldsValue({
              ...row,
              evidenceText: (row.evidence ?? []).join('\n'),
            });
            setCaseOpen(true);
          }}
        >
          编辑
        </Button>,
        <Button
          key="delete"
          type="link"
          danger
          onClick={(event) => {
            event.stopPropagation();
            Modal.confirm({
              title: '删除这道评测题？',
              onOk: () =>
                runSafely(async () => {
                  await deleteCase(row.caseId);
                  await refreshDatasets();
                  caseRef.current?.reload();
                }),
            });
          }}
        >
          删除
        </Button>,
      ],
    },
  ];

  const traceColumns: ProColumns<EvalTrace>[] = [
    { title: '问题', dataIndex: 'userQuestion', ellipsis: true },
    {
      title: '通道',
      dataIndex: 'channel',
      width: 140,
      render: (_, row) => CHANNEL_LABEL[row.channel ?? ''] ?? row.channel,
    },
    {
      title: '意图 / 策略',
      key: 'intentStrategy',
      width: 190,
      render: (_, row) =>
        row.intent || row.retrievalStrategy ? (
          <Space wrap size="small">
            {row.intent ? <Tag color="purple">{row.intent}</Tag> : null}
            {row.retrievalStrategy ? (
              <Tag color="cyan">{row.retrievalStrategy}</Tag>
            ) : null}
          </Space>
        ) : (
          '-'
        ),
    },
    { title: '反馈', dataIndex: 'feedback', width: 90 },
    { title: '状态', dataIndex: 'answerStatus', width: 120 },
    {
      title: '操作',
      valueType: 'option',
      width: 190,
      render: (_, row) => [
        <Button
          key="detail"
          type="link"
          onClick={(event) => {
            event.stopPropagation();
            setTraceDetail(row);
            setTraceDetailOpen(true);
          }}
        >
          查看详情
        </Button>,
        <Button
          key="promote"
          type="link"
          onClick={(event) => {
            event.stopPropagation();
            setActiveTrace(row);
            promoteForm.setFieldsValue({
              datasetId: datasetId ?? datasets[0]?.datasetId,
              expectedChannel: 'ANY',
              expectedBehavior: 'ANSWER',
            });
            setPromoteOpen(true);
          }}
        >
          沉淀到测试集
        </Button>,
      ],
    },
  ];

  return (
    <PageContainer title="RAG 评测">
      <Tabs
        activeKey={tab}
        onChange={setTab}
        items={[
          {
            key: 'overview',
            label: '评测总览与对比',
            children: (
              <Flex vertical gap={16}>
                {loadFailed ? (
                  <Alert type="error" message="评测总览加载失败" />
                ) : null}
                <Flex justify="space-between" align="center" gap={12} wrap>
                  <Space wrap>
                    <Tag color={health?.reachable ? 'success' : 'error'}>
                      {health?.reachable ? '裁判引擎在线' : '裁判引擎离线'}
                    </Tag>
                    {health?.reachable ? (
                      <Tag
                        color={
                          health.embeddingReachable ? 'success' : 'warning'
                        }
                      >
                        {health.embeddingReachable
                          ? 'Embedding 在线'
                          : 'Embedding 离线'}
                      </Tag>
                    ) : null}
                    <Typography.Text>{health?.message}</Typography.Text>
                  </Space>
                  <Space wrap>
                    <Select
                      aria-label="当前批次"
                      popupMatchSelectWidth={false}
                      placeholder="选择评测批次"
                      value={selected?.runId}
                      options={runs.map((run) => ({
                        value: run.runId,
                        label: `${run.name}（${STATUS_LABEL[run.status] ?? run.status}）`,
                      }))}
                      onChange={(runId) => {
                        setCompare(null);
                        setSelected(
                          runs.find((run) => run.runId === runId) ?? null,
                        );
                      }}
                    />
                    <Button type="primary" onClick={openStart}>
                      发起离线评测
                    </Button>
                    <Button onClick={openCompare}>版本对比</Button>
                    {selected && RUNNING.includes(selected.status) ? (
                      <Button
                        onClick={() =>
                          runSafely(async () => {
                            const updated = await cancelRun(selected.runId);
                            setSelected(updated);
                            setRuns((current) =>
                              current.map((item) =>
                                item.runId === updated.runId ? updated : item,
                              ),
                            );
                            message.success('已提交取消请求');
                            await reloadBoard();
                          })
                        }
                      >
                        取消批次
                      </Button>
                    ) : null}
                  </Space>
                </Flex>
                {compare ? (
                  <Alert
                    type="info"
                    showIcon
                    message={`当前处于版本对比：基线「${compare.beforeRunName}」→ 当前「${compare.afterRunName}」（共同样本 ${compare.matchedCases} 题，${compare.improvedCases} 升 / ${compare.regressedCases} 降 / ${compare.unchangedCases ?? 0} 持平）`}
                    action={
                      <Button size="small" onClick={() => setCompare(null)}>
                        退出对比
                      </Button>
                    }
                  />
                ) : null}
                {selected ? (
                  <Card
                    size="small"
                    title={`${STATUS_LABEL[selected.status] ?? selected.status} ${selected.generatedCases}/${selected.totalCases} 已生成，${selected.scoredCases} 已评分`}
                  >
                    <Progress
                      percent={progressOf(selected)}
                      status={
                        selected.status === 'FAILED'
                          ? 'exception'
                          : RUNNING.includes(selected.status)
                            ? 'active'
                            : 'success'
                      }
                    />
                  </Card>
                ) : null}
                <StatisticCard.Group>
                  {RAGAS_METRICS.map((metric) => {
                    const current = meanOf(summary, metric);
                    const delta = compare
                      ? (compare.metricDelta?.[metric] ?? null)
                      : null;
                    const deltaPercent =
                      delta == null || Number.isNaN(delta)
                        ? null
                        : roundedDeltaPercent(delta);
                    return (
                      <StatisticCard
                        key={metric}
                        statistic={{
                          title: (
                            <MetricLabel
                              label={METRIC_LABEL[metric]}
                              tip={METRIC_TIP[metric]}
                            />
                          ),
                          value: percent(current),
                          description:
                            deltaPercent == null ? undefined : (
                              <StatisticCard.Statistic
                                title="较基线"
                                value={signedDelta(delta)}
                                trend={
                                  deltaPercent > 0
                                    ? 'up'
                                    : deltaPercent < 0
                                      ? 'down'
                                      : undefined
                                }
                              />
                            ),
                        }}
                      />
                    );
                  })}
                </StatisticCard.Group>
                <Descriptions column={4} size="small">
                  <Descriptions.Item
                    label={
                      <MetricLabel
                        label="FAQ 直答占比"
                        tip={OVERVIEW_METRIC_TIP.faqDirectRate}
                      />
                    }
                  >
                    {percent(summary?.routing?.faqDirectRate)}
                  </Descriptions.Item>
                  <Descriptions.Item
                    label={
                      <MetricLabel
                        label="灰区桥接占比"
                        tip={OVERVIEW_METRIC_TIP.faqBridgedRate}
                      />
                    }
                  >
                    {percent(summary?.routing?.faqBridgedRate)}
                  </Descriptions.Item>
                  <Descriptions.Item
                    label={
                      <MetricLabel
                        label="分流准确率"
                        tip={OVERVIEW_METRIC_TIP.routingAccuracy}
                      />
                    }
                  >
                    {percent(summary?.routing?.accuracy)}
                  </Descriptions.Item>
                  <Descriptions.Item
                    label={
                      <MetricLabel
                        label="证据命中率"
                        tip={OVERVIEW_METRIC_TIP.sourceEvidencePassRate}
                      />
                    }
                  >
                    {percent(summary?.sourceEvidence?.passRate)}
                  </Descriptions.Item>
                  <Descriptions.Item
                    label={
                      <MetricLabel
                        label="精排健康度"
                        tip={OVERVIEW_METRIC_TIP.rerankOkRate}
                      />
                    }
                  >
                    {percent(summary?.rerank?.okRate)}
                  </Descriptions.Item>
                  <Descriptions.Item
                    label={
                      <MetricLabel label="P50" tip={OVERVIEW_METRIC_TIP.p50} />
                    }
                  >
                    {summary?.elapsedMs?.p50 ?? '-'} ms
                  </Descriptions.Item>
                  <Descriptions.Item
                    label={
                      <MetricLabel label="P95" tip={OVERVIEW_METRIC_TIP.p95} />
                    }
                  >
                    {summary?.elapsedMs?.p95 ?? '-'} ms
                  </Descriptions.Item>
                  <Descriptions.Item
                    label={
                      <MetricLabel
                        label="涨跌题数"
                        tip={OVERVIEW_METRIC_TIP.compareDelta}
                      />
                    }
                  >
                    {compare
                      ? `${compare.improvedCases} 升 / ${compare.regressedCases} 降`
                      : '-'}
                  </Descriptions.Item>
                </Descriptions>
                <Line
                  data={lineData}
                  xField="batch"
                  yField="score"
                  colorField="metric"
                  point={{ shapeField: 'circle', sizeField: 4 }}
                  height={280}
                />
                <Card
                  size="small"
                  title={compare ? '版本指标对比' : '指标柱状图'}
                  extra={
                    !compare ? (
                      <Segmented
                        value={columnMode}
                        onChange={(value) =>
                          setColumnMode(value as 'overall' | 'channel')
                        }
                        options={[
                          { value: 'overall', label: '整体均值' },
                          { value: 'channel', label: '按通道均值' },
                        ]}
                      />
                    ) : null
                  }
                >
                  <Column
                    data={columnData}
                    xField="metric"
                    yField="score"
                    colorField="batch"
                    group
                    height={280}
                  />
                </Card>
                {compare ? (
                  <Card size="small" title="逐题涨跌明细">
                    <Table<EvalCompareChange>
                      rowKey="key"
                      size="small"
                      dataSource={compare.changes ?? []}
                      columns={compareColumns}
                      pagination={{ pageSize: 10 }}
                    />
                  </Card>
                ) : null}
                <Pie
                  data={pieData}
                  angleField="value"
                  colorField="type"
                  innerRadius={0.6}
                  height={280}
                />
                <Descriptions title="冻结配置" column={2}>
                  <Descriptions.Item label="裁判模型">
                    {String(
                      selected?.judgeConfig?.model ?? health?.judgeModel ?? '-',
                    )}
                  </Descriptions.Item>
                  <Descriptions.Item label="裁判指纹">
                    {String(
                      selected?.judgeConfig?.fingerprint ??
                        health?.judgeFingerprint ??
                        '-',
                    )}
                  </Descriptions.Item>
                  <Descriptions.Item label="Prompt 版本">
                    {selected?.configSnapshot?.prompts
                      ? JSON.stringify(selected.configSnapshot.prompts)
                      : '-'}
                  </Descriptions.Item>
                  <Descriptions.Item label="索引签名">
                    {String(selected?.configSnapshot?.indexSignature ?? '-')}
                  </Descriptions.Item>
                  <Descriptions.Item label="FAQ 版本">
                    {String(selected?.configSnapshot?.faqIndexVersion ?? '-')}
                  </Descriptions.Item>
                  <Descriptions.Item label="通道模式">
                    {selected?.channelMode ?? '-'}
                  </Descriptions.Item>
                  <Descriptions.Item label="编排模式">
                    {String(selected?.configSnapshot?.orchestrationMode ?? 'pipeline')}
                  </Descriptions.Item>
                  <Descriptions.Item label="灰区桥接">
                    {selected?.includeFaqBridge ? '开启' : '关闭'}
                  </Descriptions.Item>
                </Descriptions>
              </Flex>
            ),
          },
          {
            key: 'results',
            label: '逐题诊断明细',
            children: (
              <Flex vertical gap={12}>
                <Space wrap>
                  <Select
                    allowClear
                    popupMatchSelectWidth={false}
                    placeholder="实际通道"
                    value={channelFilter}
                    onChange={setChannelFilter}
                    options={Object.entries(CHANNEL_LABEL).map(
                      ([value, label]) => ({ value, label }),
                    )}
                  />
                  <Select
                    allowClear
                    popupMatchSelectWidth={false}
                    placeholder="复核状态"
                    value={reviewFilter}
                    onChange={setReviewFilter}
                    options={REVIEW_OPTIONS}
                  />
                  <Select
                    allowClear
                    popupMatchSelectWidth={false}
                    placeholder="预期行为"
                    value={behaviorFilter}
                    onChange={setBehaviorFilter}
                    options={BEHAVIOR_OPTIONS}
                  />
                  <Input.Search
                    allowClear
                    placeholder="搜索问题或题号"
                    value={resultKeywordInput}
                    onChange={(event) => {
                      const next = event.target.value;
                      setResultKeywordInput(next);
                      if (!next.trim() && resultKeyword) {
                        setResultKeyword(undefined);
                      }
                    }}
                    onSearch={(value) => {
                      const trimmed = value.trim() || undefined;
                      if (trimmed === resultKeyword) {
                        resultRef.current?.reload();
                      } else {
                        setResultKeyword(trimmed);
                      }
                    }}
                  />
                  <Space>
                    <Typography.Text>只看低分</Typography.Text>
                    <Switch checked={lowScoreOnly} onChange={setLowScoreOnly} />
                  </Space>
                  <Button
                    onClick={() => {
                      const trimmed = resultKeywordInput.trim() || undefined;
                      if (trimmed === resultKeyword) {
                        resultRef.current?.reload();
                      } else {
                        setResultKeyword(trimmed);
                      }
                    }}
                  >
                    筛选
                  </Button>
                </Space>
                {selected?.runId ? (
                  <ProTable<EvalResult>
                    actionRef={resultRef}
                    rowKey="resultId"
                    search={false}
                    headerTitle="逐题诊断"
                    params={{
                      channelFilter,
                      reviewFilter,
                      behaviorFilter,
                      resultKeyword,
                      lowScoreOnly,
                      runId: selected?.runId,
                    }}
                    request={async (params) => {
                      if (!selected?.runId)
                        return { data: [], success: true, total: 0 };
                      try {
                        const page = await listResults(selected.runId, {
                          page: params.current,
                          size: params.pageSize,
                          actualChannel: channelFilter,
                          reviewStatus: reviewFilter,
                          expectedBehavior: behaviorFilter,
                          keyword: resultKeyword?.trim() || undefined,
                          lowScoreOnly,
                        });
                        return {
                          data: page.items,
                          success: true,
                          total: page.total,
                        };
                      } catch (error) {
                        if (!isHandledRequestError(error)) {
                          message.error('逐题诊断列表加载失败');
                        }
                        return { data: [], success: false, total: 0 };
                      }
                    }}
                    columns={resultColumns}
                    onRow={(row) => ({
                      onClick: () => {
                        void runSafely(() => openDetail(row));
                      },
                    })}
                  />
                ) : null}
              </Flex>
            ),
          },
          {
            key: 'datasets',
            label: '评测数据集',
            children: (
              <Flex vertical gap={12}>
                <Space wrap>
                  <Select
                    aria-label="评测数据集"
                    popupMatchSelectWidth={false}
                    placeholder="选择评测数据集"
                    value={datasetId}
                    options={datasets.map((item) => ({
                      value: item.datasetId,
                      label: `${item.name}（${item.caseCount}）`,
                    }))}
                    onChange={setDatasetId}
                  />
                  <Button onClick={() => setDatasetOpen(true)}>
                    新建数据集
                  </Button>
                  <Button
                    onClick={() =>
                      runSafely(async () => {
                        const created = await bootstrapDefaultDataset();
                        message.success('默认题库已初始化');
                        const next = await listDatasets();
                        setDatasets(next);
                        setDatasetId(created.datasetId);
                        caseRef.current?.reload();
                      })
                    }
                  >
                    一键初始化默认题库
                  </Button>
                  <Button
                    disabled={!datasetId}
                    onClick={() => setImportOpen(true)}
                  >
                    导入 JSONL
                  </Button>
                  <Button
                    disabled={!datasetId}
                    onClick={() => {
                      caseForm.resetFields();
                      caseForm.setFieldsValue({
                        expectedChannel: 'ANY',
                        expectedBehavior: 'ANSWER',
                        enabled: true,
                      });
                      setCaseOpen(true);
                    }}
                  >
                    新增用例
                  </Button>
                  <Button
                    danger
                    disabled={!datasetId}
                    onClick={() => {
                      if (!datasetId) return;
                      Modal.confirm({
                        title: '删除当前数据集及其用例？',
                        onOk: () =>
                          runSafely(async () => {
                            await deleteDataset(datasetId);
                            const next = await listDatasets();
                            setDatasets(next);
                            setDatasetId(next[0]?.datasetId);
                          }),
                      });
                    }}
                  >
                    删除数据集
                  </Button>
                </Space>
                {datasetId ? (
                  <ProTable<EvalCase>
                    actionRef={caseRef}
                    rowKey="caseId"
                    search={false}
                    headerTitle="评测用例"
                    params={{ datasetId }}
                    request={async (params) => {
                      if (!datasetId)
                        return { data: [], success: true, total: 0 };
                      try {
                        const page = await listCases(datasetId, {
                          page: params.current,
                          size: params.pageSize,
                        });
                        return {
                          data: page.items,
                          success: true,
                          total: page.total,
                        };
                      } catch (error) {
                        if (!isHandledRequestError(error)) {
                          message.error('评测用例加载失败');
                        }
                        return { data: [], success: false, total: 0 };
                      }
                    }}
                    columns={caseColumns}
                  />
                ) : null}
              </Flex>
            ),
          },
          {
            key: 'traces',
            label: '线上抽样评测',
            children: (
              <Flex vertical gap={12}>
                <Space wrap>
                  <Select
                    allowClear
                    popupMatchSelectWidth={false}
                    placeholder="通道"
                    value={traceChannel}
                    onChange={setTraceChannel}
                    options={Object.entries(CHANNEL_LABEL).map(
                      ([value, label]) => ({ value, label }),
                    )}
                  />
                  <Select
                    allowClear
                    popupMatchSelectWidth={false}
                    placeholder="反馈"
                    value={traceFeedback}
                    onChange={setTraceFeedback}
                    options={[
                      { value: 'DOWN', label: '点踩' },
                      { value: 'UP', label: '点赞' },
                    ]}
                  />
                  <Select
                    allowClear
                    popupMatchSelectWidth={false}
                    placeholder="回答状态"
                    value={traceStatus}
                    onChange={setTraceStatus}
                    options={[
                      'FAQ',
                      'GENERATED',
                      'HANDOFF_CARD',
                      'NO_EVIDENCE',
                      'RETRIEVAL_ERROR',
                      'MODEL_TIMEOUT',
                      'MODEL_ERROR',
                    ].map((value) => ({ value, label: value }))}
                  />
                  <Select
                    allowClear
                    popupMatchSelectWidth={false}
                    placeholder="灰区桥接"
                    value={traceBridged}
                    onChange={setTraceBridged}
                    options={[
                      { value: true, label: '已桥接' },
                      { value: false, label: '未桥接' },
                    ]}
                  />
                  <Input.Search
                    allowClear
                    placeholder="搜索问题或回答关键词"
                    value={traceKeywordInput}
                    onChange={(event) => {
                      const next = event.target.value;
                      setTraceKeywordInput(next);
                      if (!next.trim() && traceKeyword) {
                        setTraceKeyword(undefined);
                      }
                    }}
                    onSearch={(value) => {
                      const trimmed = value.trim() || undefined;
                      if (trimmed === traceKeyword) {
                        traceRef.current?.reload();
                      } else {
                        setTraceKeyword(trimmed);
                      }
                    }}
                  />
                  <DatePicker.RangePicker
                    showTime
                    placeholder={['开始时间', '结束时间']}
                    onChange={(dates) => {
                      if (dates?.[0] && dates?.[1]) {
                        setTraceTimeRange([
                          dates[0].format('YYYY-MM-DDTHH:mm:ss'),
                          dates[1].format('YYYY-MM-DDTHH:mm:ss'),
                        ]);
                      } else {
                        setTraceTimeRange(undefined);
                      }
                    }}
                  />
                  <Button
                    onClick={() => {
                      const trimmed = traceKeywordInput.trim() || undefined;
                      if (trimmed === traceKeyword) {
                        traceRef.current?.reload();
                      } else {
                        setTraceKeyword(trimmed);
                      }
                    }}
                  >
                    筛选
                  </Button>
                  <Button
                    type="primary"
                    onClick={() => {
                      sampleForm.setFieldsValue({
                        sampleSize: 10,
                        metrics: ['faithfulness', 'response_relevancy'],
                      });
                      setSampleOpen(true);
                    }}
                  >
                    发起抽样评测
                  </Button>
                </Space>
                <ProTable<EvalTrace>
                  actionRef={traceRef}
                  rowKey="traceId"
                  search={false}
                  headerTitle="线上问答 Trace"
                  params={{
                    traceChannel,
                    traceFeedback,
                    traceStatus,
                    traceBridged,
                    traceKeyword,
                    startTime: traceTimeRange?.[0],
                    endTime: traceTimeRange?.[1],
                  }}
                  rowSelection={{
                    selectedRowKeys: selectedTraceIds,
                    onChange: (keys) => setSelectedTraceIds(keys.map(String)),
                  }}
                  onRow={(row) => ({
                    onClick: () => {
                      setTraceDetail(row);
                      setTraceDetailOpen(true);
                    },
                  })}
                  request={async (params) => {
                    try {
                      const page = await listTraces({
                        page: params.current,
                        size: params.pageSize,
                        channel: traceChannel,
                        feedback: traceFeedback,
                        answerStatus: traceStatus,
                        faqBridged: traceBridged,
                        keyword: traceKeyword?.trim() || undefined,
                        startTime: traceTimeRange?.[0],
                        endTime: traceTimeRange?.[1],
                      });
                      return {
                        data: page.items,
                        success: true,
                        total: page.total,
                      };
                    } catch (error) {
                      if (!isHandledRequestError(error)) {
                        message.error('线上 Trace 加载失败');
                      }
                      return { data: [], success: false, total: 0 };
                    }
                  }}
                  columns={traceColumns}
                />
              </Flex>
            ),
          },
        ]}
      />

      <Modal
        forceRender
        title="发起离线评测"
        open={startOpen}
        confirmLoading={submitting}
        onCancel={() => setStartOpen(false)}
        onOk={() => runSafely(submitStart)}
        okText="开始评测"
      >
        <Form form={startForm} layout="vertical">
          <Form.Item
            name="datasetId"
            label="数据集"
            rules={[{ required: true, message: '请选择数据集' }]}
          >
            <Select
              options={datasets.map((item) => ({
                value: item.datasetId,
                label: item.name,
              }))}
            />
          </Form.Item>
          <Form.Item name="name" label="批次名称">
            <Input />
          </Form.Item>
          <Form.Item name="channelMode" label="通道模式">
            <Select
              options={[
                { value: 'DUAL_CHANNEL', label: '双通道' },
                { value: 'RAG_ONLY', label: '纯 RAG' },
              ]}
            />
          </Form.Item>
          <Form.Item
            name="includeFaqBridge"
            label="FAQ 灰区桥接"
            valuePropName="checked"
          >
            <Switch />
          </Form.Item>
          <Form.Item name="metrics" label="RAGAS 指标">
            <Select
              mode="multiple"
              options={RAGAS_METRICS.map((value) => ({
                value,
                label: METRIC_LABEL[value],
              }))}
            />
          </Form.Item>
          <Form.Item name="limit" label="条数上限">
            <InputNumber min={1} precision={0} />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        forceRender
        title="版本对比"
        open={compareOpen}
        confirmLoading={submitting}
        onCancel={() => setCompareOpen(false)}
        onOk={() => runSafely(submitCompare)}
        okText="开始对比"
      >
        <Form form={compareForm} layout="vertical">
          <Form.Item
            name="beforeRunId"
            label="基线批次"
            rules={[{ required: true, message: '请选择基线批次' }]}
          >
            <Select
              options={(completedRuns.length > 0 ? completedRuns : runs).map(
                (run) => ({
                  value: run.runId,
                  label: `${run.name}（${STATUS_LABEL[run.status] ?? run.status}）`,
                }),
              )}
            />
          </Form.Item>
          <Form.Item
            name="afterRunId"
            label="当前批次"
            rules={[{ required: true, message: '请选择当前批次' }]}
          >
            <Select
              options={(completedRuns.length > 0 ? completedRuns : runs).map(
                (run) => ({
                  value: run.runId,
                  label: `${run.name}（${STATUS_LABEL[run.status] ?? run.status}）`,
                }),
              )}
            />
          </Form.Item>
        </Form>
      </Modal>

      <Drawer
        title="白盒诊断"
        size="large"
        forceRender
        open={detailOpen}
        onClose={() => setDetailOpen(false)}
      >
        <Form form={reviewForm} layout="vertical">
          {detail ? (
            <Flex vertical gap={12}>
              <Descriptions column={1}>
                <Descriptions.Item label="问题">
                  {detail.userInput}
                </Descriptions.Item>
                <Descriptions.Item label="上文">
                  {detail.previousQuestion || '-'}
                </Descriptions.Item>
                <Descriptions.Item label="回答">
                  {detail.answerText || '-'}
                </Descriptions.Item>
                <Descriptions.Item label="标准答案">
                  {detail.referenceAnswer || '-'}
                </Descriptions.Item>
                {detail.intent || detail.retrievalStrategy ? (
                  <Descriptions.Item label="意图 / 检索策略">
                    <Space wrap>
                      {detail.intent ? <Tag color="purple">{detail.intent}</Tag> : null}
                      {detail.retrievalStrategy ? (
                        <Tag color="cyan">{detail.retrievalStrategy}</Tag>
                      ) : null}
                    </Space>
                  </Descriptions.Item>
                ) : null}
              </Descriptions>
              <Space wrap>
                {(detail.rewrittenQueries ?? []).map((query, index) => (
                  <Tag key={`${query}-${index}`}>{query}</Tag>
                ))}
              </Space>
              {(detail.agentTrace ?? []).length > 0 ? (
                <Card size="small" title="ReAct 执行轨迹">
                  <Flex vertical gap={8}>
                    {(detail.agentTrace ?? []).map((step, idx) => (
                      <Space wrap key={`${step.step ?? idx}-${step.node ?? ''}-${idx}`}>
                        <Tag>#{step.step ?? idx + 1}</Tag>
                        {step.node ? <Tag color="geekblue">{step.node}</Tag> : null}
                        {step.toolName ? <Tag color="blue">{step.toolName}</Tag> : null}
                        {step.strategy ? <Tag color="cyan">{step.strategy}</Tag> : null}
                        {typeof step.hitCount === 'number' ? (
                          <Typography.Text type="secondary">
                            命中 {step.hitCount} 条
                          </Typography.Text>
                        ) : null}
                        {typeof step.elapsedMs === 'number' ? (
                          <Typography.Text type="secondary">
                            {step.elapsedMs} ms
                          </Typography.Text>
                        ) : null}
                        {step.status ? <Tag>{step.status}</Tag> : null}
                      </Space>
                    ))}
                  </Flex>
                </Card>
              ) : null}
              {(detail.retrievedContexts ?? []).map((snippet, index) => (
                <Card
                  key={`${snippet.docId}-${snippet.score ?? 'na'}-${index}`}
                  size="small"
                  title={
                    <Space>
                      <Tag
                        color={
                          snippet.docId?.startsWith('faq:') ? 'green' : 'blue'
                        }
                      >
                        {snippet.docId}
                      </Tag>
                      <Typography.Text>
                        精排分 {snippet.score ?? '-'}
                      </Typography.Text>
                      {detail.usedSourceIds?.includes(snippet.docId) ? (
                        <Tag>已引用</Tag>
                      ) : null}
                    </Space>
                  }
                >
                  <Typography.Paragraph>{snippet.text}</Typography.Paragraph>
                </Card>
              ))}
              <Space wrap>
                {(detail.missingEvidence ?? []).map((fact, index) => (
                  <Tag key={`${fact}-${index}`} color="error">
                    缺失 {fact}
                  </Tag>
                ))}
              </Space>
              {auditEntries(detail.metricDetails).map((item) => (
                <Card
                  key={item.metric}
                  size="small"
                  title={`${METRIC_LABEL[item.metric] ?? item.metric} 逐句判定`}
                >
                  <Flex vertical gap={8}>
                    {item.statements.length > 0 &&
                    !item.verdicts.some((row) => row.statement)
                      ? item.statements.map((statement, idx) => (
                          <Typography.Paragraph
                            key={`${item.metric}-st-${idx}`}
                          >
                            {statement}
                          </Typography.Paragraph>
                        ))
                      : null}
                    {item.verdicts.map((row, idx) => (
                      <Flex
                        key={`${item.metric}-vd-${idx}`}
                        vertical
                        gap={4}
                      >
                        <Space wrap>
                          <Tag
                            color={
                              row.verdict === 1
                                ? 'success'
                                : row.verdict === 0
                                  ? 'error'
                                  : 'default'
                            }
                          >
                            {row.verdict === 1
                              ? '通过'
                              : row.verdict === 0
                                ? '未通过'
                                : '核验'}
                          </Tag>
                          {row.group ? <Tag>{row.group}</Tag> : null}
                          {row.statement ? (
                            <Typography.Text>{row.statement}</Typography.Text>
                          ) : null}
                        </Space>
                        {row.reason ? (
                          <Typography.Text type="secondary">
                            {row.reason}
                          </Typography.Text>
                        ) : null}
                      </Flex>
                    ))}
                    {item.rawFallback ? (
                      <Typography.Paragraph code>
                        {item.rawFallback}
                      </Typography.Paragraph>
                    ) : null}
                  </Flex>
                </Card>
              ))}
              <Form.Item
                name="reviewStatus"
                label="复核状态"
                rules={[{ required: true }]}
              >
                <Select options={REVIEW_OPTIONS} />
              </Form.Item>
              <Form.Item name="reviewNote" label="复核备注">
                <Input.TextArea rows={3} />
              </Form.Item>
              <Button
                type="primary"
                onClick={() => {
                  void runSafely(submitReview);
                }}
              >
                提交复核
              </Button>
            </Flex>
          ) : null}
        </Form>
      </Drawer>

      <Modal
        forceRender
        title="用例"
        open={caseOpen}
        onCancel={() => setCaseOpen(false)}
        onOk={() =>
          runSafely(async () => {
            const values = await caseForm.validateFields();
            const evidence = String(values.evidenceText ?? '')
              .split('\n')
              .map((item: string) => item.trim())
              .filter(Boolean);
            await saveCase(
              datasetId ?? '',
              { ...values, evidence, question: values.question },
              values.caseId,
            );
            setCaseOpen(false);
            await refreshDatasets();
            caseRef.current?.reload();
          })
        }
      >
        <Form form={caseForm} layout="vertical">
          <Form.Item name="caseId" hidden>
            <Input />
          </Form.Item>
          <Form.Item name="externalId" label="外部题号">
            <Input />
          </Form.Item>
          <Form.Item
            name="question"
            label="问题"
            rules={[{ required: true, message: '请填写问题' }]}
          >
            <Input.TextArea rows={3} />
          </Form.Item>
          <Form.Item name="previousQuestion" label="上文">
            <Input.TextArea rows={2} />
          </Form.Item>
          <Form.Item name="expectedChannel" label="预期通道">
            <Select
              options={['ANY', 'FAQ', 'RAG', 'REJECT'].map((value) => ({
                value,
                label: value,
              }))}
            />
          </Form.Item>
          <Form.Item name="expectedBehavior" label="预期行为">
            <Select
              options={['ANSWER', 'NO_ANSWER', 'OUT_OF_SCOPE'].map((value) => ({
                value,
                label: value,
              }))}
            />
          </Form.Item>
          <Form.Item name="referenceAnswer" label="标准答案">
            <Input.TextArea rows={3} />
          </Form.Item>
          <Form.Item name="goldenDocId" label="黄金文档">
            <Input />
          </Form.Item>
          <Form.Item name="evidenceText" label="证据短语，一行一条">
            <Input.TextArea rows={3} />
          </Form.Item>
          <Form.Item name="enabled" label="启用" valuePropName="checked">
            <Switch />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        forceRender
        title="导入 JSONL"
        open={importOpen}
        onCancel={() => setImportOpen(false)}
        onOk={() =>
          runSafely(async () => {
            const values = await importForm.validateFields();
            if (!datasetId) return;
            const result = await importCases(
              datasetId,
              values.casesJsonl,
              values.referencesJsonl,
            );
            message.success(`新增 ${result.created}，更新 ${result.updated}`);
            setImportOpen(false);
            await refreshDatasets();
            caseRef.current?.reload();
          })
        }
      >
        <Form form={importForm} layout="vertical">
          <Form.Item
            name="casesJsonl"
            label="用例 JSONL"
            rules={[{ required: true, message: '请粘贴 JSONL' }]}
          >
            <Input.TextArea rows={6} />
          </Form.Item>
          <Form.Item name="referencesJsonl" label="标准答案 JSONL">
            <Input.TextArea rows={4} />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        forceRender
        title="新建数据集"
        open={datasetOpen}
        onCancel={() => setDatasetOpen(false)}
        onOk={() =>
          runSafely(async () => {
            const values = await datasetForm.validateFields();
            const created = await createDataset(
              values.name,
              values.description ?? '',
            );
            const next = await listDatasets();
            setDatasets(next);
            setDatasetId(created.datasetId);
            setDatasetOpen(false);
          })
        }
      >
        <Form form={datasetForm} layout="vertical">
          <Form.Item
            name="name"
            label="名称"
            rules={[{ required: true, message: '请填写名称' }]}
          >
            <Input />
          </Form.Item>
          <Form.Item name="description" label="说明">
            <Input.TextArea rows={3} />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        forceRender
        title="沉淀到测试集"
        open={promoteOpen}
        onCancel={() => setPromoteOpen(false)}
        onOk={() =>
          runSafely(async () => {
            if (!activeTrace) return;
            const values = await promoteForm.validateFields();
            await promoteTrace(activeTrace.traceId, values);
            message.success('已沉淀为回归用例');
            setPromoteOpen(false);
            await refreshDatasets();
            caseRef.current?.reload();
          })
        }
      >
        <Form form={promoteForm} layout="vertical">
          <Form.Item
            name="datasetId"
            label="目标数据集"
            rules={[{ required: true, message: '请选择数据集' }]}
          >
            <Select
              options={datasets.map((item) => ({
                value: item.datasetId,
                label: item.name,
              }))}
            />
          </Form.Item>
          <Form.Item name="expectedChannel" label="预期通道">
            <Select
              options={['ANY', 'FAQ', 'RAG', 'REJECT'].map((value) => ({
                value,
                label: value,
              }))}
            />
          </Form.Item>
          <Form.Item name="expectedBehavior" label="预期行为">
            <Select
              options={['ANSWER', 'NO_ANSWER', 'OUT_OF_SCOPE'].map((value) => ({
                value,
                label: value,
              }))}
            />
          </Form.Item>
          <Form.Item name="referenceAnswer" label="标准答案">
            <Input.TextArea rows={3} />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        forceRender
        title="发起线上抽样评测"
        open={sampleOpen}
        onCancel={() => setSampleOpen(false)}
        onOk={() =>
          runSafely(async () => {
            const values = await sampleForm.validateFields();
            const run = await startOnlineSample({
              ...values,
              traceIds: selectedTraceIds.length ? selectedTraceIds : undefined,
              channel: traceChannel,
              feedback: traceFeedback,
              answerStatus: traceStatus,
              faqBridged: traceBridged,
              startTime: traceTimeRange?.[0],
              endTime: traceTimeRange?.[1],
            });
            message.success('抽样评测已提交');
            setSampleOpen(false);
            setSelectedTraceIds([]);
            setCompare(null);
            await reloadBoard();
            setSelected(run);
            setTab('overview');
          })
        }
      >
        <Form form={sampleForm} layout="vertical">
          <Form.Item name="sampleSize" label="抽样条数">
            <InputNumber min={1} max={50} precision={0} />
          </Form.Item>
          <Form.Item name="metrics" label="无参考指标">
            <Select
              mode="multiple"
              options={[
                { value: 'faithfulness', label: '忠实度' },
                { value: 'response_relevancy', label: '答案相关性' },
              ]}
            />
          </Form.Item>
          <Typography.Text>
            已勾选 {selectedTraceIds.length}{' '}
            条时按勾选评测，否则按当前筛选随机抽样。
          </Typography.Text>
        </Form>
      </Modal>

      <Drawer
        title="线上问答 Trace 详情"
        size="large"
        forceRender
        open={traceDetailOpen}
        onClose={() => setTraceDetailOpen(false)}
      >
        {traceDetail ? (
          <Flex vertical gap={12}>
            <Descriptions column={2} size="small">
              <Descriptions.Item label="Trace ID">
                {traceDetail.traceId}
              </Descriptions.Item>
              <Descriptions.Item label="实际通道">
                {CHANNEL_LABEL[traceDetail.channel ?? ''] ??
                  traceDetail.channel ??
                  '-'}
              </Descriptions.Item>
              <Descriptions.Item label="回答状态">
                {traceDetail.answerStatus || '-'}
              </Descriptions.Item>
              <Descriptions.Item label="用户反馈">
                {traceDetail.feedback || '无'}
              </Descriptions.Item>
              <Descriptions.Item label="端到端耗时">
                {traceDetail.elapsedMs ?? 0} ms
              </Descriptions.Item>
              <Descriptions.Item label="灰区桥接">
                {traceDetail.faqBridged ? '是' : '否'}
              </Descriptions.Item>
              {traceDetail.intent ? (
                <Descriptions.Item label="识别意图">
                  <Tag color="purple">{traceDetail.intent}</Tag>
                </Descriptions.Item>
              ) : null}
              {traceDetail.retrievalStrategy ? (
                <Descriptions.Item label="检索策略">
                  <Tag color="cyan">{traceDetail.retrievalStrategy}</Tag>
                </Descriptions.Item>
              ) : null}
            </Descriptions>
            {(traceDetail.agentTrace ?? []).length > 0 ? (
              <Card size="small" title="ReAct 执行轨迹">
                <Flex vertical gap={8}>
                  {(traceDetail.agentTrace ?? []).map((step, idx) => (
                    <Space wrap key={`${step.step ?? idx}-${step.node ?? ''}-${idx}`}>
                      <Tag>#{step.step ?? idx + 1}</Tag>
                      {step.node ? <Tag color="geekblue">{step.node}</Tag> : null}
                      {step.toolName ? <Tag color="blue">{step.toolName}</Tag> : null}
                      {step.strategy ? <Tag color="cyan">{step.strategy}</Tag> : null}
                      {typeof step.hitCount === 'number' ? (
                        <Typography.Text type="secondary">
                          命中 {step.hitCount} 条
                        </Typography.Text>
                      ) : null}
                      {typeof step.elapsedMs === 'number' ? (
                        <Typography.Text type="secondary">
                          {step.elapsedMs} ms
                        </Typography.Text>
                      ) : null}
                      {step.status ? <Tag>{step.status}</Tag> : null}
                    </Space>
                  ))}
                </Flex>
              </Card>
            ) : null}
            <Descriptions column={1}>
              <Descriptions.Item label="用户提问">
                {traceDetail.userQuestion}
              </Descriptions.Item>
              <Descriptions.Item label="回答正文">
                {traceDetail.answerText || '-'}
              </Descriptions.Item>
            </Descriptions>
            <Space wrap>
              {(traceDetail.rewrittenQueries ?? []).map((query, index) => (
                <Tag key={`${query}-${index}`}>{query}</Tag>
              ))}
            </Space>
            {(traceDetail.retrievedContexts ?? []).map((snippet, index) => (
              <Card
                key={`${snippet.docId}-${snippet.score ?? 'na'}-${index}`}
                size="small"
                title={
                  <Space>
                    <Tag
                      color={
                        snippet.docId?.startsWith('faq:') ? 'green' : 'blue'
                      }
                    >
                      {snippet.docId}
                    </Tag>
                    <Typography.Text>
                      精排分 {snippet.score ?? '-'}
                    </Typography.Text>
                    {traceDetail.usedSourceIds?.includes(snippet.docId) ? (
                      <Tag>已引用</Tag>
                    ) : null}
                  </Space>
                }
              >
                <Typography.Paragraph>{snippet.text}</Typography.Paragraph>
              </Card>
            ))}
            <Button
              type="primary"
              onClick={() => {
                setActiveTrace(traceDetail);
                promoteForm.setFieldsValue({
                  datasetId: datasetId ?? datasets[0]?.datasetId,
                  expectedChannel: 'ANY',
                  expectedBehavior: 'ANSWER',
                });
                setPromoteOpen(true);
              }}
            >
              沉淀到测试集
            </Button>
          </Flex>
        ) : null}
      </Drawer>
    </PageContainer>
  );
}
