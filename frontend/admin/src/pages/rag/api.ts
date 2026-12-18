import { request } from '@umijs/max';

export interface KnowledgeItem {
  key: string;
  etag: string;
  size: number;
}

export interface KnowledgePage {
  items: KnowledgeItem[];
  nextMarker: string | null;
}

export interface KnowledgeDocument extends KnowledgeItem {
  title: string;
  product: string;
  docId: string;
  sourceUrl: string;
  ingestStatus: string;
  metadata: string;
  content: string;
  editable: boolean;
  readOnlyReason: string | null;
}

export interface KnowledgeRefresh {
  available: boolean;
  phase: 'IDLE' | 'QUEUED' | 'SYNCING' | 'INDEXING' | 'SUCCEEDED' | 'FAILED';
  message: string;
  startedAt: string | null;
  finishedAt: string | null;
  documents: number;
  chunks: number;
  documentKey?: string | null;
}

interface ApiBody<T> {
  code: string;
  msg: string;
  data: T;
}

export function listDocuments(marker?: string, keyword?: string) {
  return request<ApiBody<KnowledgePage>>('/api/admin/rag/documents', {
    params: keyword
      ? { marker, limit: 100, keyword }
      : { marker, limit: 100 },
  }).then((body) => body.data);
}

export function getDocument(key: string) {
  return request<ApiBody<KnowledgeDocument>>('/api/admin/rag/document', {
    params: { key },
  }).then((body) => body.data);
}

export function saveDocument(document: KnowledgeDocument, content: string) {
  return request<ApiBody<KnowledgeDocument>>('/api/admin/rag/document', {
    method: 'PUT',
    data: { key: document.key, etag: document.etag, content },
  }).then((body) => body.data);
}

export function getRefreshStatus() {
  return request<ApiBody<KnowledgeRefresh>>('/api/admin/rag/refresh', {
    skipErrorHandler: true,
  }).then((body) => body.data);
}

export function startRefresh() {
  return request<ApiBody<KnowledgeRefresh>>('/api/admin/rag/refresh', {
    method: 'POST',
  }).then((body) => body.data);
}

export function startDocumentRefresh(key: string) {
  return request<ApiBody<KnowledgeRefresh>>('/api/admin/rag/document/refresh', {
    method: 'POST',
    data: { key },
  }).then((body) => body.data);
}
