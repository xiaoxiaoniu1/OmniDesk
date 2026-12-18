import { request } from '@umijs/max';

/**
 * 在线咨询名单。咨询是大会话，会话是人工小会话，AI 会话是智能助手小会话。
 */

export interface ConsultationRow {
  consultation_id: string;
  user_id: string;
  username: string;
  nickname: string;
  session_count: number;
  last_customer_message: string;
  last_reply_message: string;
  last_reply_sender_type: string;
  updated_at: number;
}

export interface SessionRow {
  session_id: string;
  consultation_id: string;
  user_id: string;
  username: string;
  nickname: string;
  mode: string;
  status: string;
  last_customer_message: string;
  last_reply_message: string;
  last_reply_sender_type: string;
  updated_at: number;
}

interface ApiBody<T> {
  data: T;
}

/** 咨询列表。一行一个大会话。 */
export function listConsultations() {
  return request<ApiBody<ConsultationRow[]>>(
    '/api/admin/im/consultations',
  ).then((body) => body.data);
}

/** 会话列表。一行一个人工小会话，转人工之后才会出现。 */
export function listHumanSessions() {
  return request<ApiBody<SessionRow[]>>('/api/admin/im/sessions').then(
    (body) => body.data,
  );
}

/** AI 会话列表。一行一个智能助手小会话，用户进入对话即产生。 */
export function listAiSessions() {
  return request<ApiBody<SessionRow[]>>('/api/admin/im/ai-sessions').then(
    (body) => body.data,
  );
}
