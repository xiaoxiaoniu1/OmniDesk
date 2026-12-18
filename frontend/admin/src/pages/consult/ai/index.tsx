import React from 'react';
import { listAiSessions } from '../api';
import SessionListView from '../SessionListView';

/**
 * AI 会话列表。一行是一个用户刚进入对话时与智能客服建立的小会话。
 */
const AiSessionListPage: React.FC = () => (
  <SessionListView
    title="AI会话列表"
    replyLabel="AI回复："
    fetchSessions={listAiSessions}
  />
);

export default AiSessionListPage;
