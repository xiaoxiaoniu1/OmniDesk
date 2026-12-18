import React from 'react';
import { listHumanSessions } from '../api';
import SessionListView from '../SessionListView';

/**
 * 会话列表。一行是一个转人工后产生的人工小会话。
 * 同一个用户、同一个大会话都可以有多行，因为每次转人工都会新建人工小会话。
 */
const SessionListPage: React.FC = () => (
  <SessionListView
    title="会话列表"
    replyLabel="客服回复："
    fetchSessions={listHumanSessions}
  />
);

export default SessionListPage;
