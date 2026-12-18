import {
  ModalForm,
  PageContainer,
  type ProColumns,
  ProForm,
  ProFormDigit,
  ProFormSelect,
  ProFormText,
  ProFormTextArea,
  ProTable,
  type ActionType,
} from '@ant-design/pro-components';
import {
  Alert,
  AutoComplete,
  Button,
  Descriptions,
  Modal,
  Popconfirm,
  Space,
  Tabs,
  Tag,
  Typography,
  Upload,
  message,
} from 'antd';
import { PlusOutlined, ReloadOutlined, UploadOutlined } from '@ant-design/icons';
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  batchReviewFaq,
  changeFaqStatus,
  createFaqItem,
  getFaqItem,
  importFaq,
  listFaqFeedback,
  listFaqItems,
  listFaqProducts,
  listFaqQueryLogs,
  previewFaqImport,
  rebuildFaqIndex,
  updateFaqItem,
  type FaqFeedback,
  type FaqImportPreview,
  type FaqItem,
  type FaqQueryLog,
  type FaqSavePayload,
} from './api';

const STATUS_OPTIONS = [
  { label: '已启用', value: 'ENABLED' },
  { label: '已停用', value: 'DISABLED' },
];

const QUALITY_FLAG_META: Record<string, { label: string; color?: string }> = {
  STALE: { label: '来源较旧', color: 'orange' },
  HAS_IMAGE: { label: '原文含图', color: 'blue' },
  HAS_LINK: { label: '含外链', color: 'geekblue' },
  BUG_KNOWN_ISSUE: { label: '已知问题', color: 'volcano' },
  ADMIN_ACTION: { label: '涉后台操作', color: 'purple' },
  NEEDS_HUMAN: { label: '需转人工', color: 'magenta' },
  VERSION_SPECIFIC: { label: '限特定版本', color: 'cyan' },
};

const QUALITY_FLAG_OPTIONS = Object.entries(QUALITY_FLAG_META).map(([value, meta]) => ({
  label: meta.label,
  value,
}));

const MATCH_TYPE_META: Record<string, { label: string; color?: string }> = {
  CLICK: { label: '点击词条', color: 'blue' },
  EXACT: { label: '精确命中', color: 'green' },
  CACHE: { label: '缓存命中', color: 'lime' },
  BM25: { label: 'BM25 命中', color: 'cyan' },
  SEMANTIC: { label: '语义命中', color: 'geekblue' },
  MISS: { label: '未命中(转RAG)' },
};

const MATCH_TYPE_OPTIONS = Object.entries(MATCH_TYPE_META).map(([value, meta]) => ({
  label: meta.label,
  value,
}));

const HELPFUL_OPTIONS = [
  { label: '有用', value: 'true' },
  { label: '没用', value: 'false' },
];

function statusTag(status: string) {
  return status === 'ENABLED' ? <Tag color="green">已启用</Tag> : <Tag>已停用</Tag>;
}

function qualityFlagTags(raw?: string) {
  const flags = (raw ?? '')
    .split(',')
    .map((item) => item.trim())
    .filter(Boolean);
  if (!flags.length) return '—';
  return (
    <Space size={[4, 4]} wrap>
      {flags.map((flag) => {
        const meta = QUALITY_FLAG_META[flag];
        return (
          <Tag key={flag} color={meta?.color}>
            {meta?.label ?? flag}
          </Tag>
        );
      })}
    </Space>
  );
}

function matchTypeTag(matchType: string) {
  const meta = MATCH_TYPE_META[matchType];
  return <Tag color={meta?.color}>{meta?.label ?? matchType}</Tag>;
}

function variantsText(item: FaqItem | null) {
  return (item?.variants ?? []).map((row) => row.question).join('\n');
}

export function toFaqSavePayload(
  values: Record<string, unknown>,
  finishReview: boolean,
  existingSourceVersion?: string,
): FaqSavePayload {
  const variants = String(values.variantsText ?? '')
    .split('\n')
    .map((line) => line.trim())
    .filter(Boolean);
  return {
    product: String(values.product ?? '').trim(),
    module: String(values.module ?? '').trim(),
    question: String(values.question ?? '').trim(),
    answerShort: String(values.answerShort ?? '').trim(),
    answerDetail: String(values.answerDetail ?? ''),
    keywords: String(values.keywords ?? ''),
    sourceUrl: String(values.sourceUrl ?? ''),
    sourceArticle: String(values.sourceArticle ?? ''),
    // 表单未展示 sourceVersion 时回退保留原记录版本号，避免编辑词条时被 "" 无条件清空
    sourceVersion: String(values.sourceVersion ?? existingSourceVersion ?? ''),
    priority: Number(values.priority ?? 0),
    status: String(values.status ?? 'ENABLED'),
    needReview: finishReview ? false : undefined,
    variants,
  };
}

function dateRangeOf(value: unknown): [string | undefined, string | undefined] {
  if (!Array.isArray(value) || value.length < 2) return [undefined, undefined];
  const [start, end] = value;
  return [
    start ? String(start).trim() || undefined : undefined,
    end ? String(end).trim() || undefined : undefined,
  ];
}

const FaqAdminPage: React.FC = () => {
  const actionRef = useRef<ActionType>(null);
  const reviewRef = useRef<ActionType>(null);
  const logRef = useRef<ActionType>(null);
  const feedbackRef = useRef<ActionType>(null);
  const [products, setProducts] = useState<string[]>([]);
  const [editing, setEditing] = useState<FaqItem | null>(null);
  const [editingFromReview, setEditingFromReview] = useState(false);
  const [formOpen, setFormOpen] = useState(false);
  const [saving, setSaving] = useState(false);
  const [selectedReviewKeys, setSelectedReviewKeys] = useState<React.Key[]>([]);
  const [batching, setBatching] = useState(false);
  const [preview, setPreview] = useState<FaqImportPreview | null>(null);
  const [pendingFile, setPendingFile] = useState<File | null>(null);
  const [importing, setImporting] = useState(false);

  const loadProducts = useCallback(async () => {
    try {
      setProducts(await listFaqProducts());
    } catch {
      // 产品列表加载失败不阻塞主表
    }
  }, []);

  useEffect(() => {
    void loadProducts();
  }, [loadProducts]);

  const productOptions = useMemo(
    () => products.map((item) => ({ label: item, value: item })),
    [products],
  );

  const reloadAll = () => {
    actionRef.current?.reload();
    reviewRef.current?.reload();
    feedbackRef.current?.reload();
  };

  /** 切换 Tab 时刷新目标列表，首次挂载的 Tab 由 ProTable 自动请求以避免重复拉取。 */
  const handleTabChange = (activeKey: string) => {
    const tabRefs: Record<string, React.RefObject<ActionType | null>> = {
      items: actionRef,
      review: reviewRef,
      logs: logRef,
      feedback: feedbackRef,
    };
    tabRefs[activeKey]?.current?.reload();
    if (activeKey === 'items' || activeKey === 'review' || activeKey === 'feedback') {
      void loadProducts();
    }
  };

  /** 先拉取含同义问的完整详情再打开弹窗，避免列表行缺少 variants 导致保存时清空同义问。 */
  const openEdit = async (faqId: string, fromReview = false) => {
    try {
      const detail = await getFaqItem(faqId);
      setEditing(detail);
      setEditingFromReview(fromReview);
      setFormOpen(true);
    } catch (error) {
      message.error(error instanceof Error ? error.message : '词条详情加载失败');
    }
  };

  const toggleStatus = async (row: FaqItem) => {
    const next = row.status === 'ENABLED' ? 'DISABLED' : 'ENABLED';
    try {
      await changeFaqStatus(row.faqId, next);
      message.success(next === 'ENABLED' ? '已启用' : '已停用');
      reloadAll();
    } catch (error) {
      message.error(error instanceof Error ? error.message : '状态更新失败');
    }
  };

  const reviewItems = async (faqIds: string[], status: 'ENABLED' | 'DISABLED') => {
    if (!faqIds.length) return;
    setBatching(true);
    try {
      const count = await batchReviewFaq(faqIds, status);
      message.success(
        status === 'ENABLED' ? `已确认有效并启用 ${count} 条` : `已停用 ${count} 条`,
      );
      setSelectedReviewKeys([]);
      reloadAll();
    } catch (error) {
      message.error(error instanceof Error ? error.message : '复核操作失败');
    } finally {
      setBatching(false);
    }
  };

  const submit = async (values: Record<string, unknown>) => {
    setSaving(true);
    try {
      const payload = toFaqSavePayload(
        values,
        editingFromReview,
        editing?.sourceVersion,
      );
      if (editing) {
        await updateFaqItem(editing.faqId, payload);
      } else {
        await createFaqItem(payload);
      }
      message.success(editing ? '已保存' : '已创建');
      setEditing(null);
      setEditingFromReview(false);
      setFormOpen(false);
      reloadAll();
      void loadProducts();
      return true;
    } catch (error) {
      message.error(error instanceof Error ? error.message : '保存失败');
      return false;
    } finally {
      setSaving(false);
    }
  };

  const previewImport = async (file: File) => {
    try {
      const result = await previewFaqImport(file);
      setPendingFile(file);
      setPreview(result);
    } catch (error) {
      message.error(error instanceof Error ? error.message : 'CSV 预览失败');
    }
  };

  const confirmImport = async () => {
    if (!pendingFile) return;
    setImporting(true);
    try {
      const result = await importFaq(pendingFile);
      message.success(`已导入 ${result.imported} 条`);
      setPreview(null);
      setPendingFile(null);
      reloadAll();
      void loadProducts();
    } catch (error) {
      message.error(error instanceof Error ? error.message : '导入失败');
    } finally {
      setImporting(false);
    }
  };

  const rebuild = async () => {
    try {
      const result = await rebuildFaqIndex();
      message.success(`索引已重建，版本 ${result.version}，${result.docCount} 条`);
    } catch (error) {
      message.error(error instanceof Error ? error.message : '重建失败');
    }
  };

  const columns: ProColumns<FaqItem>[] = [
    {
      title: '标准问',
      dataIndex: 'question',
      ellipsis: true,
      copyable: true,
      search: false,
    },
    {
      title: '关键词',
      dataIndex: 'keyword',
      hideInTable: true,
      fieldProps: { placeholder: '问题、答案或关键词' },
    },
    {
      title: '产品',
      dataIndex: 'product',
      width: 120,
      ellipsis: true,
      valueType: 'select',
      fieldProps: {
        options: productOptions,
        showSearch: true,
        allowClear: true,
        placeholder: '请选择产品',
      },
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 100,
      valueType: 'select',
      fieldProps: { options: STATUS_OPTIONS, allowClear: true },
      render: (_, row) => statusTag(row.status),
    },
    {
      title: '优先级',
      dataIndex: 'priority',
      width: 80,
      search: false,
    },
    {
      title: '来源更新',
      dataIndex: 'sourceUpdatedAt',
      width: 120,
      search: false,
      render: (_, row) => row.sourceUpdatedAt?.replace('T', ' ').slice(0, 10) || '—',
    },
    {
      title: '操作',
      width: 140,
      fixed: 'right',
      search: false,
      render: (_, row) => (
        <Space size={0}>
          <Button type="link" onClick={() => void openEdit(row.faqId, false)}>
            编辑
          </Button>
          <Button type="link" onClick={() => void toggleStatus(row)}>
            {row.status === 'ENABLED' ? '停用' : '启用'}
          </Button>
        </Space>
      ),
    },
  ];

  const reviewColumns: ProColumns<FaqItem>[] = [
    {
      title: '标准问',
      dataIndex: 'question',
      ellipsis: true,
      copyable: true,
      search: false,
    },
    {
      title: '关键词',
      dataIndex: 'keyword',
      hideInTable: true,
      fieldProps: { placeholder: '问题、答案或关键词' },
    },
    {
      title: '产品',
      dataIndex: 'product',
      width: 120,
      ellipsis: true,
      valueType: 'select',
      fieldProps: {
        options: productOptions,
        showSearch: true,
        allowClear: true,
        placeholder: '请选择产品',
      },
    },
    {
      title: '复核原因',
      dataIndex: 'qualityFlag',
      width: 220,
      valueType: 'select',
      fieldProps: {
        options: QUALITY_FLAG_OPTIONS,
        allowClear: true,
        placeholder: '请选择复核原因',
      },
      render: (_, row) => qualityFlagTags(row.qualityFlags),
    },
    {
      title: '来源更新',
      dataIndex: 'sourceUpdatedRange',
      width: 120,
      valueType: 'dateRange',
      render: (_, row) => row.sourceUpdatedAt?.replace('T', ' ').slice(0, 10) || '—',
    },
    {
      title: '原文',
      dataIndex: 'sourceUrl',
      width: 70,
      search: false,
      render: (_, row) =>
        row.sourceUrl ? (
          <Typography.Link href={row.sourceUrl} target="_blank">
            核对
          </Typography.Link>
        ) : (
          '—'
        ),
    },
    {
      title: '复核',
      width: 210,
      fixed: 'right',
      search: false,
      render: (_, row) => (
        <Space size={0}>
          <Button type="link" onClick={() => void reviewItems([row.faqId], 'ENABLED')}>
            确认有效
          </Button>
          <Button type="link" danger onClick={() => void reviewItems([row.faqId], 'DISABLED')}>
            停用
          </Button>
          <Button type="link" onClick={() => void openEdit(row.faqId, true)}>
            改写
          </Button>
        </Space>
      ),
    },
  ];

  const logColumns: ProColumns<FaqQueryLog>[] = [
    {
      title: '时间',
      dataIndex: 'timeRange',
      width: 170,
      valueType: 'dateRange',
      render: (_, row) => row.createdAt?.replace('T', ' ').slice(0, 19) || '—',
    },
    {
      title: '用户 ID',
      dataIndex: 'customerId',
      width: 180,
      ellipsis: true,
      fieldProps: { placeholder: '输入用户 ID' },
      render: (_, row) => row.customerId || '—',
    },
    {
      title: '用户提问',
      dataIndex: 'rawQuestion',
      ellipsis: true,
      fieldProps: { placeholder: '搜索用户提问' },
      render: (_, row) => row.rawQuestion || '—',
    },
    {
      title: '匹配方式',
      dataIndex: 'matchType',
      width: 130,
      valueType: 'select',
      fieldProps: { options: MATCH_TYPE_OPTIONS, allowClear: true },
      render: (_, row) => matchTypeTag(row.matchType),
    },
    {
      title: '命中 FAQ',
      dataIndex: 'faqKeyword',
      ellipsis: true,
      fieldProps: { placeholder: '搜索命中标准问' },
      render: (_, row) => row.matchedQuestion || row.matchedFaqId || '—',
    },
    {
      title: 'FAQ 耗时',
      dataIndex: 'latencyMs',
      width: 100,
      search: false,
      render: (_, row) => `${row.latencyMs} ms`,
    },
  ];

  const feedbackColumns: ProColumns<FaqFeedback>[] = [
    {
      title: '时间',
      dataIndex: 'timeRange',
      width: 170,
      valueType: 'dateRange',
      render: (_, row) => row.createdAt?.replace('T', ' ').slice(0, 19) || '—',
    },
    {
      title: 'FAQ',
      dataIndex: 'faqKeyword',
      ellipsis: true,
      fieldProps: { placeholder: '搜索 FAQ 标准问' },
      render: (_, row) => row.faqQuestion || row.faqId || '—',
    },
    {
      title: '产品',
      dataIndex: 'product',
      width: 120,
      ellipsis: true,
      valueType: 'select',
      fieldProps: {
        options: productOptions,
        showSearch: true,
        allowClear: true,
        placeholder: '请选择产品',
      },
      render: (_, row) => row.product || '—',
    },
    {
      title: '评价',
      dataIndex: 'helpful',
      width: 90,
      valueType: 'select',
      fieldProps: { options: HELPFUL_OPTIONS, allowClear: true },
      render: (_, row) =>
        row.helpful ? <Tag color="green">有用</Tag> : <Tag color="red">没用</Tag>,
    },
    {
      title: '用户 ID',
      dataIndex: 'customerId',
      width: 220,
      ellipsis: true,
      fieldProps: { placeholder: '输入用户 ID' },
    },
    {
      title: '操作',
      width: 100,
      fixed: 'right',
      search: false,
      render: (_, row) => (
        <Button type="link" onClick={() => void openEdit(row.faqId, false)}>
          编辑词条
        </Button>
      ),
    },
  ];

  return (
    <PageContainer title="FAQ 管理">
      <Tabs
        onChange={handleTabChange}
        items={[
          {
            key: 'items',
            label: '词条管理',
            children: (
              <ProTable<FaqItem>
                rowKey="faqId"
                actionRef={actionRef}
                columns={columns}
                size="middle"
                headerTitle="FAQ 词条"
                search={{ labelWidth: 'auto', defaultCollapsed: false, span: 8 }}
                pagination={{ pageSize: 20, showSizeChanger: false }}
                options={{ reload: true, density: false, setting: false }}
                request={async (params) => {
                  try {
                    const data = await listFaqItems({
                      product: params.product as string | undefined,
                      status: params.status as string | undefined,
                      keyword: params.keyword as string | undefined,
                      page: params.current,
                      size: params.pageSize,
                    });
                    return { data: data.items, success: true, total: data.total };
                  } catch (error) {
                    message.error(error instanceof Error ? error.message : '词条加载失败');
                    return { data: [], success: false, total: 0 };
                  }
                }}
                toolBarRender={() => [
                  <Button
                    key="create"
                    type="primary"
                    icon={<PlusOutlined />}
                    onClick={() => {
                      setEditing(null);
                      setEditingFromReview(false);
                      setFormOpen(true);
                    }}
                  >
                    新建
                  </Button>,
                  <Upload
                    key="import"
                    accept=".csv,text/csv"
                    showUploadList={false}
                    beforeUpload={(file) => {
                      void previewImport(file as File);
                      return false;
                    }}
                  >
                    <Button icon={<UploadOutlined />}>导入 CSV</Button>
                  </Upload>,
                  <Button key="rebuild" icon={<ReloadOutlined />} onClick={() => void rebuild()}>
                    重建索引
                  </Button>,
                ]}
              />
            ),
          },
          {
            key: 'review',
            label: '待复核',
            children: (
              <ProTable<FaqItem>
                rowKey="faqId"
                actionRef={reviewRef}
                columns={reviewColumns}
                headerTitle="需人工核对原文与答案后决定启用或停用"
                size="middle"
                search={{ labelWidth: 'auto', defaultCollapsed: false, span: 6 }}
                options={{ reload: true, density: false, setting: false }}
                pagination={{ pageSize: 20, showSizeChanger: false }}
                rowSelection={{
                  selectedRowKeys: selectedReviewKeys,
                  onChange: setSelectedReviewKeys,
                }}
                tableAlertOptionRender={({ selectedRowKeys, onCleanSelected }) => (
                  <Space size={16}>
                    <Popconfirm
                      title={`确认将选中的 ${selectedRowKeys.length} 条词条标记为有效并启用？`}
                      onConfirm={() => void reviewItems(selectedRowKeys.map(String), 'ENABLED')}
                    >
                      <Typography.Link>批量确认有效</Typography.Link>
                    </Popconfirm>
                    <Popconfirm
                      title={`确认停用选中的 ${selectedRowKeys.length} 条词条并移出待复核？`}
                      onConfirm={() => void reviewItems(selectedRowKeys.map(String), 'DISABLED')}
                    >
                      <Typography.Link type="danger">批量停用</Typography.Link>
                    </Popconfirm>
                    <Typography.Link onClick={onCleanSelected}>取消选择</Typography.Link>
                  </Space>
                )}
                toolBarRender={() => [
                  <Popconfirm
                    key="batch-enable"
                    title={`确认将选中的 ${selectedReviewKeys.length} 条词条标记为有效并启用？`}
                    disabled={!selectedReviewKeys.length}
                    onConfirm={() => void reviewItems(selectedReviewKeys.map(String), 'ENABLED')}
                  >
                    <Button type="primary" disabled={!selectedReviewKeys.length} loading={batching}>
                      批量确认有效
                    </Button>
                  </Popconfirm>,
                  <Popconfirm
                    key="batch-disable"
                    title={`确认停用选中的 ${selectedReviewKeys.length} 条词条并移出待复核？`}
                    disabled={!selectedReviewKeys.length}
                    onConfirm={() => void reviewItems(selectedReviewKeys.map(String), 'DISABLED')}
                  >
                    <Button danger disabled={!selectedReviewKeys.length} loading={batching}>
                      批量停用
                    </Button>
                  </Popconfirm>,
                ]}
                request={async (params) => {
                  try {
                    const [sourceUpdatedStart, sourceUpdatedEnd] = dateRangeOf(
                      params.sourceUpdatedRange,
                    );
                    const data = await listFaqItems({
                      needReview: true,
                      product: params.product as string | undefined,
                      qualityFlag: params.qualityFlag as string | undefined,
                      keyword: params.keyword as string | undefined,
                      sourceUpdatedStart,
                      sourceUpdatedEnd,
                      page: params.current,
                      size: params.pageSize,
                    });
                    return { data: data.items, success: true, total: data.total };
                  } catch (error) {
                    message.error(error instanceof Error ? error.message : '待复核加载失败');
                    return { data: [], success: false, total: 0 };
                  }
                }}
              />
            ),
          },
          {
            key: 'logs',
            label: '查询日志',
            children: (
              <ProTable<FaqQueryLog>
                rowKey="queryId"
                actionRef={logRef}
                columns={logColumns}
                size="middle"
                headerTitle="FAQ 查询日志"
                search={{ labelWidth: 'auto', defaultCollapsed: false, span: 8 }}
                options={{ reload: true, density: false, setting: false }}
                pagination={{ pageSize: 20, showSizeChanger: false }}
                request={async (params) => {
                  try {
                    const [startTime, endTime] = dateRangeOf(params.timeRange);
                    const data = await listFaqQueryLogs({
                      customerId: params.customerId as string | undefined,
                      matchType: params.matchType as string | undefined,
                      rawQuestion: params.rawQuestion as string | undefined,
                      faqKeyword: params.faqKeyword as string | undefined,
                      startTime,
                      endTime,
                      page: params.current,
                      size: params.pageSize,
                    });
                    return { data: data.items, success: true, total: data.total };
                  } catch (error) {
                    message.error(error instanceof Error ? error.message : '日志加载失败');
                    return { data: [], success: false, total: 0 };
                  }
                }}
              />
            ),
          },
          {
            key: 'feedback',
            label: '用户反馈',
            children: (
              <ProTable<FaqFeedback>
                rowKey="feedbackId"
                actionRef={feedbackRef}
                columns={feedbackColumns}
                size="middle"
                headerTitle="用户反馈"
                search={{ labelWidth: 'auto', defaultCollapsed: false, span: 8 }}
                options={{ reload: true, density: false, setting: false }}
                pagination={{ pageSize: 20, showSizeChanger: false }}
                request={async (params) => {
                  try {
                    const [startTime, endTime] = dateRangeOf(params.timeRange);
                    const helpful =
                      params.helpful === 'true'
                        ? true
                        : params.helpful === 'false'
                          ? false
                          : undefined;
                    const data = await listFaqFeedback({
                      product: params.product as string | undefined,
                      helpful,
                      customerId: params.customerId as string | undefined,
                      faqKeyword: params.faqKeyword as string | undefined,
                      startTime,
                      endTime,
                      page: params.current,
                      size: params.pageSize,
                    });
                    return { data: data.items, success: true, total: data.total };
                  } catch (error) {
                    message.error(error instanceof Error ? error.message : '反馈加载失败');
                    return { data: [], success: false, total: 0 };
                  }
                }}
              />
            ),
          },
        ]}
      />

      <ModalForm
        key={`${editing?.faqId ?? 'new'}-${editingFromReview ? 'review' : 'edit'}`}
        title={editing ? (editingFromReview ? '改写并复核 FAQ' : '编辑 FAQ') : '新建 FAQ'}
        open={formOpen}
        width={720}
        modalProps={{ destroyOnClose: true, onCancel: () => setFormOpen(false) }}
        submitter={{ submitButtonProps: { loading: saving } }}
        initialValues={
          editing
            ? {
                ...editing,
                status: editingFromReview ? 'ENABLED' : editing.status,
                variantsText: variantsText(editing),
              }
            : {
                status: 'ENABLED',
                priority: 50,
              }
        }
        onFinish={async (values) => submit(values as Record<string, unknown>)}
      >
        <ProForm.Group>
          <ProForm.Item name="product" label="产品">
            <AutoComplete
              options={productOptions}
              placeholder="选择或输入产品"
              allowClear
              filterOption={(inputValue, option) =>
                String(option?.value ?? '')
                  .toLowerCase()
                  .includes(inputValue.toLowerCase())
              }
            />
          </ProForm.Item>
          <ProFormText width="sm" name="module" label="模块" />
        </ProForm.Group>
        <ProForm.Group>
          <ProFormSelect
            width="sm"
            name="status"
            label="状态"
            options={STATUS_OPTIONS}
            rules={[{ required: true }]}
          />
          <ProFormDigit width="sm" name="priority" label="优先级" min={0} max={1000} />
        </ProForm.Group>
        <ProFormText
          name="question"
          label="标准问"
          rules={[{ required: true, message: '请填写标准问' }]}
        />
        <ProFormTextArea
          name="answerShort"
          label="短答案"
          rules={[{ required: true, message: '请填写短答案' }]}
        />
        <ProFormTextArea name="answerDetail" label="详细步骤" fieldProps={{ rows: 3 }} />
        <ProFormText name="keywords" label="关键词（| 分隔）" />
        <ProFormTextArea name="variantsText" label="同义问（一行一条）" fieldProps={{ rows: 3 }} />
        <ProFormText name="sourceArticle" label="来源文章" />
        <ProFormText name="sourceUrl" label="来源 URL" />
      </ModalForm>

      <Modal
        title="导入预览"
        open={preview != null}
        confirmLoading={importing}
        okText="确认导入"
        cancelText="取消"
        onCancel={() => {
          setPreview(null);
          setPendingFile(null);
        }}
        onOk={() => void confirmImport()}
        width={720}
      >
        {preview ? (
          <>
            <Descriptions column={4} size="small">
              <Descriptions.Item label="总数">{preview.total}</Descriptions.Item>
              <Descriptions.Item label="有效">{preview.valid}</Descriptions.Item>
              <Descriptions.Item label="无效">{preview.invalid}</Descriptions.Item>
              <Descriptions.Item label="已导入">{preview.imported}</Descriptions.Item>
            </Descriptions>
            {preview.errors.length ? (
              <Alert
                type="warning"
                showIcon
                message="存在无效行"
                description={
                  <Typography.Paragraph ellipsis={{ rows: 6, expandable: true }}>
                    {preview.errors.join('\n')}
                  </Typography.Paragraph>
                }
              />
            ) : null}
          </>
        ) : null}
      </Modal>
    </PageContainer>
  );
};

export default FaqAdminPage;
