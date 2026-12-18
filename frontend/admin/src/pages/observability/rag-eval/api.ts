import { request } from '@umijs/max';

interface ApiBody<T> {
  code: string;
  msg: string;
  data: T;
}

export interface EvalPage<T> {
  total: number;
  page: number;
  size: number;
  items: T[];
}

export interface MetricStat {
  mean: number | null;
  scored: number;
  errors: number;
}

export interface RunSummary {
  total?: number;
  metrics?: Record<string, MetricStat>;
  channels?: Record<string, number>;
  channelMetrics?: Record<string, Record<string, number>>;
  routing?: {
    accuracy?: number | null;
    faqDirectRate?: number;
    faqBridgedRate?: number;
    faqDirectCount?: number;
    faqBridgedCount?: number;
  };
  sourceEvidence?: {
    passRate?: number | null;
    checked?: number;
    passed?: number;
  };
  rerank?: { okRate?: number | null; applicable?: number; ok?: number };
  elapsedMs?: { p50?: number | null; p95?: number | null };
}

export interface EvalRun {
  runId: string;
  name: string;
  runType: string;
  channelMode: string;
  includeFaqBridge: boolean;
  datasetId?: string | null;
  status: string;
  totalCases: number;
  generatedCases: number;
  scoredCases: number;
  failedCases: number;
  metrics: string[];
  configSnapshot: Record<string, unknown>;
  judgeConfig: Record<string, unknown>;
  summary: RunSummary;
  errorMessage?: string;
  createdBy?: string;
  startedAt?: string | null;
  finishedAt?: string | null;
  createdAt?: string | null;
}

export interface EvalHealth {
  reachable: boolean;
  judgeConfigured: boolean;
  judgeModel: string;
  judgeBaseUrl: string;
  judgeMode: string;
  disableThinking: boolean;
  embeddingUrl: string;
  embeddingModel: string;
  embeddingReachable?: boolean;
  ragasVersion: string;
  judgeFingerprint: string;
  supportedMetrics: string[];
  message: string;
}

export interface EvalOverview {
  latestRun: EvalRun | null;
  runningCount: number;
  datasetCount: number;
  trends: Array<{
    runId: string;
    name: string;
    status?: string;
    runType?: string;
    channelMode?: string;
    createdAt?: string;
    summary?: RunSummary;
  }>;
  onlineChannelDistribution: Array<Record<string, unknown>>;
  onlineFeedbackDistribution: Array<Record<string, unknown>>;
}

export interface AgentStepTrace {
  step?: number;
  node?: string;
  toolName?: string;
  strategy?: string;
  hitCount?: number;
  elapsedMs?: number;
  status?: string;
}

export interface ContextSnippet {
  docId: string;
  product?: string;
  title?: string;
  sourceUrl?: string;
  text?: string;
  score?: number;
}

export interface EvalResult {
  resultId: string;
  runId: string;
  caseId?: string | null;
  externalId?: string;
  traceId?: string | null;
  userInput: string;
  previousQuestion?: string;
  rewrittenQueries: string[];
  intent?: string;
  retrievalStrategy?: string;
  agentTrace?: AgentStepTrace[];
  expectedChannel?: string;
  actualChannel?: string;
  routingMatched?: boolean | null;
  expectedBehavior?: string;
  matchedFaqId?: string | null;
  faqBridged: boolean;
  answerStatus?: string;
  answerText?: string;
  referenceAnswer?: string;
  retrievedContexts: ContextSnippet[];
  usedSourceIds: string[];
  rerankStatus?: string;
  elapsedMs: number;
  rerankMs: number;
  sourceEvidencePassed?: boolean | null;
  missingEvidence: string[];
  faithfulness?: number | null;
  responseRelevancy?: number | null;
  contextPrecision?: number | null;
  contextRecall?: number | null;
  factualCorrectness?: number | null;
  metricDetails: Record<string, unknown>;
  errors: Record<string, unknown>;
  reviewStatus?: string;
  reviewNote?: string;
  createdAt?: string;
}

export interface EvalDataset {
  datasetId: string;
  name: string;
  description?: string;
  caseCount: number;
  createdBy?: string;
  createdAt?: string;
  updatedAt?: string;
}

export interface EvalCase {
  caseId: string;
  datasetId: string;
  externalId?: string;
  question: string;
  previousQuestion?: string;
  expectedChannel?: string;
  expectedBehavior?: string;
  expectedFaqId?: string;
  goldenDocId?: string;
  evidence: string[];
  referenceAnswer?: string;
  answerCheck?: string;
  enabled: boolean;
  createdAt?: string;
  updatedAt?: string;
}

export interface EvalTrace {
  traceId: string;
  conversationId?: string;
  sessionId?: string;
  userMessageId?: string;
  aiMessageId?: string;
  channel?: string;
  matchedFaqId?: string | null;
  faqMatchType?: string;
  faqBridged: boolean;
  userQuestion: string;
  rewrittenQueries: string[];
  intent?: string;
  retrievalStrategy?: string;
  agentTrace?: AgentStepTrace[];
  retrievedContexts: ContextSnippet[];
  usedSourceIds: string[];
  answerText?: string;
  answerStatus?: string;
  rerankStatus?: string;
  elapsedMs: number;
  feedback?: string;
  createdAt?: string;
}

export interface EvalCompareChange {
  key: string;
  externalId?: string;
  userInput: string;
  beforeChannel?: string;
  afterChannel?: string;
  beforeResultId?: string;
  afterResultId?: string;
  beforeScores?: Record<string, number | null>;
  afterScores?: Record<string, number | null>;
  delta?: Record<string, number>;
  reviewStatus?: string;
}

export interface EvalCompare {
  beforeRunId: string;
  beforeRunName: string;
  afterRunId: string;
  afterRunName: string;
  matchedCases: number;
  improvedCases: number;
  regressedCases: number;
  unchangedCases: number;
  beforeSummary: RunSummary;
  afterSummary: RunSummary;
  metricDelta: Record<string, number>;
  changes: EvalCompareChange[];
}

const METRICS = [
  'faithfulness',
  'response_relevancy',
  'context_precision',
  'context_recall',
  'factual_correctness',
] as const;

export const RAGAS_METRICS = METRICS;

function unwrap<T>(body: ApiBody<T>) {
  return body.data;
}

export function getEvalHealth() {
  return request<ApiBody<EvalHealth>>('/api/admin/eval/health', {
    skipErrorHandler: true,
  }).then(unwrap);
}

export function getEvalOverview(trendLimit = 12) {
  return request<ApiBody<EvalOverview>>('/api/admin/eval/overview', {
    params: { trendLimit },
    skipErrorHandler: true,
  }).then(unwrap);
}

export function listDatasets() {
  return request<ApiBody<EvalDataset[]>>('/api/admin/eval/datasets', {
    skipErrorHandler: true,
  }).then(unwrap);
}

export function createDataset(name: string, description: string) {
  return request<ApiBody<EvalDataset>>('/api/admin/eval/datasets', {
    method: 'POST',
    data: { name, description },
  }).then(unwrap);
}

export function deleteDataset(datasetId: string) {
  return request<ApiBody<void>>(`/api/admin/eval/datasets/${datasetId}`, {
    method: 'DELETE',
  }).then(unwrap);
}

export function bootstrapDefaultDataset() {
  return request<ApiBody<EvalDataset>>(
    '/api/admin/eval/datasets/bootstrap-default',
    {
      method: 'POST',
    },
  ).then(unwrap);
}

export function listCases(
  datasetId: string,
  params: {
    page?: number;
    size?: number;
    keyword?: string;
    expectedChannel?: string;
    expectedBehavior?: string;
  },
) {
  return request<ApiBody<EvalPage<EvalCase>>>(
    `/api/admin/eval/datasets/${datasetId}/cases`,
    {
      params,
      skipErrorHandler: true,
    },
  ).then(unwrap);
}

export function saveCase(
  datasetId: string,
  body: Partial<EvalCase> & { question: string },
  caseId?: string,
) {
  return request<ApiBody<EvalCase>>(
    caseId
      ? `/api/admin/eval/cases/${caseId}`
      : `/api/admin/eval/datasets/${datasetId}/cases`,
    {
      method: caseId ? 'PUT' : 'POST',
      data: body,
    },
  ).then(unwrap);
}

export function deleteCase(caseId: string) {
  return request<ApiBody<void>>(`/api/admin/eval/cases/${caseId}`, {
    method: 'DELETE',
  }).then(unwrap);
}

export function importCases(
  datasetId: string,
  casesJsonl: string,
  referencesJsonl?: string,
) {
  return request<
    ApiBody<{
      created: number;
      updated: number;
      skipped: number;
      totalCount: number;
      errors: string[];
    }>
  >(`/api/admin/eval/datasets/${datasetId}/import`, {
    method: 'POST',
    data: { casesJsonl, referencesJsonl },
  }).then(unwrap);
}

export function listRuns(params: {
  page?: number;
  size?: number;
  runType?: string;
  status?: string;
  datasetId?: string;
}) {
  return request<ApiBody<EvalPage<EvalRun>>>('/api/admin/eval/runs', {
    params,
    skipErrorHandler: true,
  }).then(unwrap);
}

export function getRun(runId: string) {
  return request<ApiBody<EvalRun>>(`/api/admin/eval/runs/${runId}`, {
    skipErrorHandler: true,
  }).then(unwrap);
}

export function startOfflineRun(body: {
  datasetId: string;
  name?: string;
  channelMode?: string;
  includeFaqBridge?: boolean;
  metrics?: string[];
  limit?: number;
}) {
  return request<ApiBody<EvalRun>>('/api/admin/eval/runs', {
    method: 'POST',
    data: body,
  }).then(unwrap);
}

export function startOnlineSample(body: {
  name?: string;
  traceIds?: string[];
  channel?: string;
  feedback?: string;
  answerStatus?: string;
  faqBridged?: boolean;
  startTime?: string;
  endTime?: string;
  sampleSize?: number;
  metrics?: string[];
}) {
  return request<ApiBody<EvalRun>>('/api/admin/eval/runs/online-sample', {
    method: 'POST',
    data: body,
  }).then(unwrap);
}

export function cancelRun(runId: string) {
  return request<ApiBody<EvalRun>>(`/api/admin/eval/runs/${runId}/cancel`, {
    method: 'POST',
  }).then(unwrap);
}

export function listResults(
  runId: string,
  params: {
    page?: number;
    size?: number;
    actualChannel?: string;
    reviewStatus?: string;
    expectedBehavior?: string;
    lowScoreOnly?: boolean;
    keyword?: string;
  },
) {
  return request<ApiBody<EvalPage<EvalResult>>>(
    `/api/admin/eval/runs/${runId}/results`,
    {
      params,
      skipErrorHandler: true,
    },
  ).then(unwrap);
}

export function getResult(resultId: string) {
  return request<ApiBody<EvalResult>>(`/api/admin/eval/results/${resultId}`, {
    skipErrorHandler: true,
  }).then(unwrap);
}

export function reviewResult(
  resultId: string,
  reviewStatus: string,
  reviewNote: string,
) {
  return request<ApiBody<EvalResult>>(
    `/api/admin/eval/results/${resultId}/review`,
    {
      method: 'POST',
      data: { reviewStatus, reviewNote },
    },
  ).then(unwrap);
}

export function compareRuns(beforeRunId: string, afterRunId: string) {
  return request<ApiBody<EvalCompare>>('/api/admin/eval/runs/compare', {
    params: { beforeRunId, afterRunId },
  }).then(unwrap);
}

export function listTraces(params: {
  page?: number;
  size?: number;
  channel?: string;
  feedback?: string;
  answerStatus?: string;
  faqBridged?: boolean;
  keyword?: string;
  startTime?: string;
  endTime?: string;
}) {
  return request<ApiBody<EvalPage<EvalTrace>>>('/api/admin/eval/traces', {
    params,
    skipErrorHandler: true,
  }).then(unwrap);
}

export function promoteTrace(
  traceId: string,
  body: {
    datasetId: string;
    expectedChannel?: string;
    expectedBehavior?: string;
    referenceAnswer?: string;
    answerCheck?: string;
  },
) {
  return request<ApiBody<EvalCase>>(
    `/api/admin/eval/traces/${traceId}/promote`,
    {
      method: 'POST',
      data: body,
    },
  ).then(unwrap);
}
