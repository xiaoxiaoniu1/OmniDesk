import { request } from '@umijs/max';

/** 后台 FAQ 管理接口。字段和后端 DTO 保持一致。 */

export interface FaqVariant {
  variantId: string;
  question: string;
  questionNorm: string;
  variantType: string;
  weight: number;
  status: string;
}

export interface FaqItem {
  faqId: string;
  source: string;
  sourceFaqId?: string;
  product: string;
  module: string;
  question: string;
  questionNorm: string;
  answerShort: string;
  answerDetail: string;
  keywords: string;
  sourceUrl: string;
  sourceArticle: string;
  sourceArticleId?: string;
  sourceUpdatedAt?: string;
  sourceVersion: string;
  qualityFlags: string;
  priority: number;
  status: string;
  needReview: boolean;
  createdAt: string;
  updatedAt: string;
  variants: FaqVariant[];
}

export interface FaqPage {
  total: number;
  page: number;
  size: number;
  items: FaqItem[];
}

export interface FaqQueryLog {
  queryId: string;
  conversationId: string;
  customerId: string;
  rawQuestion: string;
  matchedFaqId?: string;
  matchedQuestion?: string;
  matchType: string;
  latencyMs: number;
  createdAt: string;
}

export interface FaqQueryLogPage {
  total: number;
  page: number;
  size: number;
  items: FaqQueryLog[];
}

export interface FaqFeedback {
  feedbackId: string;
  faqId: string;
  faqQuestion?: string;
  product?: string;
  customerId: string;
  helpful: boolean;
  createdAt: string;
}

export interface FaqFeedbackPage {
  total: number;
  page: number;
  size: number;
  items: FaqFeedback[];
}

export interface FaqImportPreview {
  total: number;
  valid: number;
  invalid: number;
  imported: number;
  errors: string[];
  samples: FaqItem[];
}

export interface FaqSavePayload {
  faqId?: string;
  product?: string;
  module?: string;
  question: string;
  answerShort: string;
  answerDetail?: string;
  keywords?: string;
  sourceUrl?: string;
  sourceArticle?: string;
  sourceVersion?: string;
  priority?: number;
  status?: string;
  needReview?: boolean;
  variants?: string[];
}

interface ApiBody<T> {
  data: T;
}

export function listFaqItems(params: {
  product?: string;
  status?: string;
  needReview?: boolean;
  qualityFlag?: string;
  keyword?: string;
  sourceUpdatedStart?: string;
  sourceUpdatedEnd?: string;
  page?: number;
  size?: number;
}) {
  return request<ApiBody<FaqPage>>('/api/admin/faq/items', { params }).then((body) => body.data);
}

export function listFaqProducts() {
  return request<ApiBody<string[]>>('/api/admin/faq/products').then((body) => body.data);
}

export function getFaqItem(faqId: string) {
  return request<ApiBody<FaqItem>>(`/api/admin/faq/items/${faqId}`).then((body) => body.data);
}

export function createFaqItem(payload: FaqSavePayload) {
  return request<ApiBody<FaqItem>>('/api/admin/faq/items', {
    method: 'POST',
    data: payload,
  }).then((body) => body.data);
}

export function updateFaqItem(faqId: string, payload: FaqSavePayload) {
  return request<ApiBody<FaqItem>>(`/api/admin/faq/items/${faqId}`, {
    method: 'PUT',
    data: payload,
  }).then((body) => body.data);
}

export function changeFaqStatus(faqId: string, status: string) {
  return request<ApiBody<FaqItem>>(`/api/admin/faq/items/${faqId}/status`, {
    method: 'POST',
    data: { status },
  }).then((body) => body.data);
}

export function batchReviewFaq(faqIds: string[], status: 'ENABLED' | 'DISABLED') {
  return request<ApiBody<number>>('/api/admin/faq/items/batch-review', {
    method: 'POST',
    data: { faqIds, status },
  }).then((body) => body.data);
}

/** 只预览，不写库。 */
export function previewFaqImport(file: File) {
  const form = new FormData();
  form.append('file', file);
  return request<ApiBody<FaqImportPreview>>('/api/admin/faq/import/preview', {
    method: 'POST',
    data: form,
  }).then((body) => body.data);
}

export function importFaq(file: File) {
  const form = new FormData();
  form.append('file', file);
  return request<ApiBody<FaqImportPreview>>('/api/admin/faq/import', {
    method: 'POST',
    data: form,
  }).then((body) => body.data);
}

export function rebuildFaqIndex() {
  return request<ApiBody<{ version: number; docCount: number }>>('/api/admin/faq/index/rebuild', {
    method: 'POST',
  }).then((body) => body.data);
}

export function listFaqQueryLogs(params: {
  customerId?: string;
  matchType?: string;
  rawQuestion?: string;
  faqKeyword?: string;
  startTime?: string;
  endTime?: string;
  page?: number;
  size?: number;
}) {
  return request<ApiBody<FaqQueryLogPage>>('/api/admin/faq/query-logs', {
    params,
  }).then((body) => body.data);
}

export function listFaqFeedback(params: {
  product?: string;
  helpful?: boolean;
  customerId?: string;
  faqKeyword?: string;
  startTime?: string;
  endTime?: string;
  page?: number;
  size?: number;
}) {
  return request<ApiBody<FaqFeedbackPage>>('/api/admin/faq/feedback', {
    params,
  }).then((body) => body.data);
}
