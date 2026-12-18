import {
  type ActionType,
  PageContainer,
  type ProColumns,
  ProTable,
} from '@ant-design/pro-components';
import { history } from '@umijs/max';
import { Button, Flex, Typography } from 'antd';
import dayjs from 'dayjs';
import React, { useEffect, useRef } from 'react';
import type { SessionRow } from './api';

export interface SessionListFilters {
  dateRange?: [unknown, unknown];
  uid?: string;
  username?: string;
  sessionIdKeyword?: string;
  consultationIdKeyword?: string;
}

/**
 * 按筛选条件过滤小会话列表（人工小会话与 AI 小会话共用）。
 */
export function filterSessions(
  rows: SessionRow[],
  filters: SessionListFilters,
): SessionRow[] {
  const uid = filters.uid?.trim().toLowerCase() || '';
  const username = filters.username?.trim().toLowerCase() || '';
  const sessionIdKeyword = filters.sessionIdKeyword?.trim().toLowerCase() || '';
  const consultationIdKeyword =
    filters.consultationIdKeyword?.trim().toLowerCase() || '';
  const [startRaw, endRaw] = filters.dateRange ?? [];
  const startMs = startRaw
    ? dayjs(startRaw as string | number | Date)
        .startOf('day')
        .valueOf()
    : null;
  const endMs = endRaw
    ? dayjs(endRaw as string | number | Date)
        .endOf('day')
        .valueOf()
    : null;

  return rows.filter((row) => {
    if (startMs !== null && (!row.updated_at || row.updated_at < startMs)) {
      return false;
    }
    if (endMs !== null && (!row.updated_at || row.updated_at > endMs)) {
      return false;
    }
    if (uid && !row.user_id?.toLowerCase().includes(uid)) {
      return false;
    }
    if (username && !row.username?.toLowerCase().includes(username)) {
      return false;
    }
    if (
      sessionIdKeyword &&
      !row.session_id?.toLowerCase().includes(sessionIdKeyword)
    ) {
      return false;
    }
    if (
      consultationIdKeyword &&
      !row.consultation_id?.toLowerCase().includes(consultationIdKeyword)
    ) {
      return false;
    }
    return true;
  });
}

interface SessionListViewProps {
  title: string;
  replyLabel: string;
  fetchSessions: () => Promise<SessionRow[]>;
}

/**
 * 小会话列表视图，供人工会话列表与 AI 会话列表共用。
 * 布局与筛选项对齐咨询列表，保留会话总结列，并在操作列提供「去大会话」跳转。
 */
const SessionListView: React.FC<SessionListViewProps> = ({
  title,
  replyLabel,
  fetchSessions,
}) => {
  // 缓存全量会话快照，分页与本地筛选复用缓存，避免每次翻页/筛选重复全量拉接口。
  const actionRef = useRef<ActionType | undefined>(undefined);
  const cachedRowsRef = useRef<SessionRow[] | null>(null);
  const fetchRef = useRef(fetchSessions);
  useEffect(() => {
    if (fetchRef.current !== fetchSessions) {
      fetchRef.current = fetchSessions;
      cachedRowsRef.current = null;
    }
  }, [fetchSessions]);
  const columns: ProColumns<SessionRow>[] = [
    {
      title: '对话时间',
      dataIndex: 'dateRange',
      valueType: 'dateRange',
      hideInTable: true,
    },
    {
      title: 'UID',
      dataIndex: 'uid',
      hideInTable: true,
      fieldProps: {
        placeholder: '请输入 UID',
        allowClear: true,
      },
    },
    {
      title: '用户名',
      dataIndex: 'username',
      hideInTable: true,
      fieldProps: {
        placeholder: '请输入用户名',
        allowClear: true,
      },
    },
    {
      title: '会话ID',
      dataIndex: 'sessionIdKeyword',
      hideInTable: true,
      fieldProps: {
        placeholder: '请输入会话ID',
        allowClear: true,
      },
    },
    {
      title: '咨询ID',
      dataIndex: 'consultationIdKeyword',
      hideInTable: true,
      fieldProps: {
        placeholder: '请输入咨询ID',
        allowClear: true,
      },
    },
    {
      title: '会话总结',
      dataIndex: 'summary',
      search: false,
      render: () => <Typography.Text type="secondary">暂无</Typography.Text>,
    },
    {
      title: '最新内容',
      dataIndex: 'last_customer_message',
      search: false,
      ellipsis: true,
      render: (_, row) => (
        <Flex vertical gap={4}>
          <Flex vertical gap={0}>
            <Typography.Text type="secondary">用户问：</Typography.Text>
            <Typography.Text
              ellipsis={{ tooltip: row.last_customer_message || undefined }}
            >
              {row.last_customer_message || '暂无'}
            </Typography.Text>
          </Flex>
          <Flex vertical gap={0}>
            <Typography.Text type="secondary">{replyLabel}</Typography.Text>
            <Typography.Text
              ellipsis={{ tooltip: row.last_reply_message || undefined }}
            >
              {row.last_reply_message || '暂无'}
            </Typography.Text>
          </Flex>
          <Typography.Text type="secondary">
            对话时间：
            {row.updated_at
              ? dayjs(row.updated_at).format('YYYY-MM-DD HH:mm:ss')
              : '—'}
          </Typography.Text>
        </Flex>
      ),
    },
    {
      title: '用户信息',
      dataIndex: 'session_id',
      search: false,
      render: (_, row) => (
        <Flex vertical gap={0}>
          <span>
            会话ID：
            <Typography.Text copyable>{row.session_id}</Typography.Text>
          </span>
          <span>
            咨询ID：
            <Typography.Text copyable>{row.consultation_id}</Typography.Text>
          </span>
          <span>用户名：{row.username || '未登记'}</span>
          {row.nickname && row.nickname !== row.username ? (
            <span>昵称：{row.nickname}</span>
          ) : null}
          <span>
            uid：<Typography.Text copyable>{row.user_id}</Typography.Text>
          </span>
        </Flex>
      ),
    },
    {
      title: '设备信息',
      dataIndex: 'device_info',
      search: false,
      render: () => <Typography.Text type="secondary">暂无</Typography.Text>,
    },
    {
      title: '操作',
      valueType: 'option',
      search: false,
      render: (_, row) => [
        <Button
          key="consultation"
          type="link"
          onClick={() =>
            history.push(
              `/consult/list?consultationId=${encodeURIComponent(row.consultation_id)}`,
            )
          }
        >
          去大会话
        </Button>,
      ],
    },
  ];

  return (
    <PageContainer title={title}>
      <ProTable<SessionRow>
        actionRef={actionRef}
        rowKey="session_id"
        columns={columns}
        options={false}
        search={{ labelWidth: 'auto', defaultCollapsed: false }}
        toolBarRender={() => [
          <Button
            key="refresh"
            onClick={() => {
              cachedRowsRef.current = null;
              void actionRef.current?.reload();
            }}
          >
            刷新
          </Button>,
        ]}
        request={async (params) => {
          // 1. 首次加载拉取当前类型小会话并缓存，后续翻页/筛选直接基于缓存过滤
          const rows = cachedRowsRef.current ?? (await fetchSessions());
          cachedRowsRef.current = rows;
          const data = filterSessions(rows, {
            dateRange: params.dateRange as [unknown, unknown] | undefined,
            uid: params.uid as string | undefined,
            username: params.username as string | undefined,
            sessionIdKeyword: params.sessionIdKeyword as string | undefined,
            consultationIdKeyword: params.consultationIdKeyword as
              | string
              | undefined,
          });
          return { data, success: true };
        }}
      />
    </PageContainer>
  );
};

export default SessionListView;
