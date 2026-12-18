import {
  type ActionType,
  PageContainer,
  type ProColumns,
  ProTable,
} from '@ant-design/pro-components';
import { history, useLocation } from '@umijs/max';
import { Button, Flex, Typography } from 'antd';
import dayjs from 'dayjs';
import React, { useRef } from 'react';
import { type ConsultationRow, listConsultations } from '../api';

/**
 * 按筛选条件过滤咨询列表。
 */
export function filterConsultations(
  rows: ConsultationRow[],
  filters: {
    consultationId?: string;
    dateRange?: [unknown, unknown];
    uid?: string;
    username?: string;
    consultationIdKeyword?: string;
  },
): ConsultationRow[] {
  const consultationId = filters.consultationId?.trim() || '';
  const uid = filters.uid?.trim().toLowerCase() || '';
  const username = filters.username?.trim().toLowerCase() || '';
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
    if (consultationId && row.consultation_id !== consultationId) {
      return false;
    }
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
      consultationIdKeyword &&
      !row.consultation_id?.toLowerCase().includes(consultationIdKeyword)
    ) {
      return false;
    }
    return true;
  });
}

/**
 * 咨询列表。一行是一个大会话。
 * 从会话列表点「去大会话」时，用咨询 ID 把这一行滤出来。
 */
const ConsultationListPage: React.FC = () => {
  const location = useLocation();
  const consultationId =
    new URLSearchParams(location.search).get('consultationId') || '';
  // 缓存全量咨询列表，避免翻页/筛选时重复全量拉接口。
  const actionRef = useRef<ActionType | undefined>(undefined);
  const cachedRowsRef = useRef<ConsultationRow[] | null>(null);

  const columns: ProColumns<ConsultationRow>[] = [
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
      title: '咨询ID',
      dataIndex: 'consultationIdKeyword',
      hideInTable: true,
      fieldProps: {
        placeholder: '请输入咨询ID',
        allowClear: true,
      },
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
            <Typography.Text type="secondary">客服回复：</Typography.Text>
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
      dataIndex: 'consultation_id',
      search: false,
      render: (_, row) => (
        <Flex vertical gap={0}>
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
          <span>小会话数：{row.session_count}</span>
        </Flex>
      ),
    },
    {
      title: '设备信息',
      dataIndex: 'device_info',
      search: false,
      render: () => <Typography.Text type="secondary">暂无</Typography.Text>,
    },
  ];

  return (
    <PageContainer
      title="咨询列表"
      subTitle={consultationId ? `咨询 ${consultationId}` : undefined}
      extra={
        consultationId ? (
          <Button onClick={() => history.push('/consult/list')}>
            查看全部
          </Button>
        ) : undefined
      }
    >
      <ProTable<ConsultationRow>
        actionRef={actionRef}
        rowKey="consultation_id"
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
        params={{ consultationId }}
        request={async (params) => {
          // 1. 首次加载全量大会话并缓存，后续翻页/筛选复用缓存按 URL 咨询 ID 与顶部筛选项过滤
          const rows = cachedRowsRef.current ?? (await listConsultations());
          cachedRowsRef.current = rows;
          const data = filterConsultations(rows, {
            consultationId: params.consultationId as string | undefined,
            dateRange: params.dateRange as [unknown, unknown] | undefined,
            uid: params.uid as string | undefined,
            username: params.username as string | undefined,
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

export default ConsultationListPage;
