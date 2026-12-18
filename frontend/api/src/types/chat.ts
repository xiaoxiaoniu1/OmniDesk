// 与 frontend/admin/src/pages/workspace/types.ts 保持同形。两端独立安装，暂不抽共享包。

export type SessionMode = 'AI_AGENT' | 'QUEUEING' | 'HUMAN_AGENT' | 'CLOSED';

export type MessageRole = 'user' | 'ai' | 'staff' | 'system';

export type MessageStatus = 'loading' | 'updating' | 'success' | 'error';

export type ThoughtStatus = 'loading' | 'success' | 'error' | 'abort';

export interface ThoughtStep {
  key: string;
  title: string;
  status: ThoughtStatus;
  description?: string;
}

export interface SourceItem {
  key: string;
  title: string;
  description?: string;
}

export interface ChatMessage {
  id: string;
  role: MessageRole;
  content: string;
  timestamp: number;
  status?: MessageStatus;
  thoughtChain?: ThoughtStep[];
  sources?: SourceItem[];
  deep?: boolean;
  /** 坐席内部备注，不对用户展示 */
  internal?: boolean;
}
