import { PageContainer } from '@ant-design/pro-components';
import { request } from '@umijs/max';
import {
  Alert,
  Button,
  Card,
  Checkbox,
  Descriptions,
  Flex,
  Form,
  Input,
  Modal,
  message,
  Popconfirm,
  Segmented,
  Select,
  Space,
  Switch,
  Table,
  Tabs,
  Tag,
  Typography,
} from 'antd';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';

interface SystemPrompt {
  id: string;
  type: string;
  label: string;
  name: string;
  content: string;
  enabled: boolean;
  revision: string;
  createdBy: string;
  createdAt: string;
}

interface PromptDefaultInfo {
  type: string;
  label: string;
  defaultContent: string;
  currentContent: string;
  matchesDefault: boolean;
  revision: string;
  updatedBy?: string | null;
  updatedAt?: string | null;
}

interface DiffLine {
  id: string;
  kind: 'equal' | 'add' | 'remove';
  text: string;
}

const DEFAULT_TYPES = [
  { value: 'RAG_REPLY', label: 'RAG 知识回复' },
  { value: 'TEXT_REPLY', label: '普通文本回复' },
  { value: 'QUERY_REWRITE', label: '检索问题改写' },
  { value: 'VISION_REPLY', label: '图片与视频回复' },
  { value: 'AGENT_REACT_SYSTEM', label: 'Agentic RAG 编排决策' },
  { value: 'INTENT_CLASSIFY', label: '意图灰区兜底分类' },
  { value: 'HYDE_GENERATE', label: 'HyDE 假设文档生成' },
  { value: 'MEDIA_SUMMARY_EXTRACT', label: '多图视觉结构化摘要' },
];

/** 去掉 ISO 字符串中的 T 与毫秒部分，展示为可读时间。 */
function formatDateTime(value?: string | null): string {
  if (!value) return '-';
  return value.replace('T', ' ').replace(/\.\d+$/, '');
}

/** 已由全局 requestErrorConfig 弹窗过的业务/网络错误不再重复弹 message.error。 */
function isHandledRequestError(error: unknown): boolean {
  if (!error || typeof error !== 'object') return false;
  const record = error as { name?: unknown; response?: unknown; request?: unknown };
  return (
    record.name === 'BizError' ||
    Boolean(record.response) ||
    Boolean(record.request)
  );
}

/** 轻量级按行 LCS Diff，用于在启用/回滚前预览两版 Prompt 的逐行差异。 */
function diffLines(baseText: string, targetText: string): DiffLine[] {
  const left = baseText.split(/\r?\n/);
  const right = targetText.split(/\r?\n/);
  const rows = left.length;
  const cols = right.length;
  const dp: number[][] = Array.from({ length: rows + 1 }, () =>
    Array<number>(cols + 1).fill(0),
  );
  for (let i = rows - 1; i >= 0; i--) {
    for (let j = cols - 1; j >= 0; j--) {
      dp[i][j] =
        left[i] === right[j]
          ? dp[i + 1][j + 1] + 1
          : Math.max(dp[i + 1][j], dp[i][j + 1]);
    }
  }
  const result: DiffLine[] = [];
  let i = 0;
  let j = 0;
  while (i < rows && j < cols) {
    if (left[i] === right[j]) {
      result.push({ id: `eq-${i}-${j}`, kind: 'equal', text: left[i] });
      i += 1;
      j += 1;
    } else if (dp[i + 1][j] >= dp[i][j + 1]) {
      result.push({ id: `rm-${i}-${j}`, kind: 'remove', text: left[i] });
      i += 1;
    } else {
      result.push({ id: `ad-${i}-${j}`, kind: 'add', text: right[j] });
      j += 1;
    }
  }
  while (i < rows) {
    result.push({ id: `rm-${i}-${j}`, kind: 'remove', text: left[i] });
    i += 1;
  }
  while (j < cols) {
    result.push({ id: `ad-${i}-${j}`, kind: 'add', text: right[j] });
    j += 1;
  }
  return result;
}

/**
 * Prompt 管理。
 * 按模型入口用途分组管理不可变版本，支持一键填入默认模板、版本 Diff 对比、显式启用与草稿清理。
 */
export default function PromptManagementPage() {
  const [prompts, setPrompts] = useState<SystemPrompt[]>([]);
  const [defaults, setDefaults] = useState<PromptDefaultInfo[]>([]);
  const [loading, setLoading] = useState(true);
  const [failed, setFailed] = useState(false);
  const [activeType, setActiveType] = useState<string>('ALL');
  const [keyword, setKeyword] = useState('');
  const [onlyEnabled, setOnlyEnabled] = useState(false);
  const [editing, setEditing] = useState(false);
  const [copying, setCopying] = useState(false);
  const [viewing, setViewing] = useState<SystemPrompt | null>(null);
  const [viewMode, setViewMode] = useState<'content' | 'diff'>('content');
  const [saving, setSaving] = useState(false);
  const [busyId, setBusyId] = useState<string | null>(null);
  const loadSeqRef = useRef(0);
  const defaultsSeqRef = useRef(0);
  const [form] = Form.useForm<{
    type: string;
    name: string;
    content: string;
    activateNow: boolean;
  }>();

  const watchedType = Form.useWatch('type', form);
  const watchedContent = Form.useWatch('content', form) ?? '';

  const refreshDefaults = useCallback(() => {
    const seq = ++defaultsSeqRef.current;
    void request<{ data: PromptDefaultInfo[] }>(
      '/api/admin/system/prompts/defaults',
    )
      .then((res) => {
        if (seq === defaultsSeqRef.current) {
          setDefaults(res.data ?? []);
        }
      })
      .catch(() => undefined);
  }, []);

  const load = useCallback(async () => {
    const seq = ++loadSeqRef.current;
    const defSeq = ++defaultsSeqRef.current;
    setLoading(true);
    setFailed(false);
    try {
      const [listBody, defaultBody] = await Promise.all([
        request<{ data: SystemPrompt[] }>('/api/admin/system/prompts'),
        request<{ data: PromptDefaultInfo[] }>(
          '/api/admin/system/prompts/defaults',
        ).catch(() => ({ data: [] as PromptDefaultInfo[] })),
      ]);
      if (seq !== loadSeqRef.current) return;
      setPrompts(listBody.data);
      if (defSeq === defaultsSeqRef.current) {
        setDefaults(defaultBody.data ?? []);
      }
    } catch {
      if (seq === loadSeqRef.current) {
        setFailed(true);
      }
    } finally {
      if (seq === loadSeqRef.current) {
        setLoading(false);
      }
    }
  }, []);

  useEffect(() => {
    void load();
  }, [load]);

  const defaultByType = useMemo(() => {
    const map = new Map<string, PromptDefaultInfo>();
    for (const item of defaults) {
      map.set(item.type, item);
    }
    return map;
  }, [defaults]);

  const activeByType = useMemo(() => {
    const map = new Map<string, SystemPrompt>();
    for (const item of prompts) {
      if (item.enabled) map.set(item.type, item);
    }
    return map;
  }, [prompts]);

  const promptTypes = useMemo(() => {
    const labelByType = new Map<string, string>();
    for (const item of DEFAULT_TYPES) {
      labelByType.set(item.value, item.label);
    }
    for (const item of defaults) {
      labelByType.set(item.type, item.label);
    }
    for (const item of prompts) {
      if (!labelByType.has(item.type)) {
        labelByType.set(item.type, item.label || item.type);
      }
    }
    return Array.from(labelByType.entries()).map(([value, label]) => ({
      value,
      label,
    }));
  }, [defaults, prompts]);

  const outdatedDefaults = useMemo(
    () => defaults.filter((item) => !item.matchesDefault),
    [defaults],
  );

  // 1. 按场景 Tab、仅看已启用和关键词过滤列表
  const filteredPrompts = useMemo(() => {
    const kw = keyword.trim().toLowerCase();
    return prompts.filter((row) => {
      if (activeType !== 'ALL' && row.type !== activeType) return false;
      if (onlyEnabled && !row.enabled) return false;
      if (kw) {
        const hitName = row.name.toLowerCase().includes(kw);
        const hitContent = row.content.toLowerCase().includes(kw);
        const hitLabel = row.label.toLowerCase().includes(kw);
        if (!hitName && !hitContent && !hitLabel) return false;
      }
      return true;
    });
  }, [prompts, activeType, onlyEnabled, keyword]);

  const openCreate = (source?: SystemPrompt) => {
    const fallbackType =
      source?.type ?? (activeType !== 'ALL' ? activeType : 'RAG_REPLY');
    setCopying(Boolean(source));
    form.setFieldsValue({
      type: fallbackType,
      name: source ? `${source.name}（副本）` : '',
      content: source?.content ?? '',
      activateNow: false,
    });
    setEditing(true);
  };

  const fillDefaultTemplate = () => {
    const targetType = watchedType || 'RAG_REPLY';
    const info = defaultByType.get(targetType);
    if (!info) {
      message.info('当前未获取到默认模板，请刷新页面后重试');
      return;
    }
    form.setFieldsValue({
      content: info.defaultContent,
      name: form.getFieldValue('name') || `${info.label}默认模板`,
    });
  };

  const save = async (values: {
    type: string;
    name: string;
    content: string;
    activateNow?: boolean;
  }) => {
    setSaving(true);
    try {
      const createdBody = await request<{ data: SystemPrompt }>(
        '/api/admin/system/prompts',
        {
          method: 'POST',
          data: {
            type: values.type,
            name: values.name,
            content: values.content,
          },
        },
      );
      const createdRow = createdBody.data;
      // 1. 创建成功后立即同步到本地列表，避免后续“立即启用”失败时丢弃已建草稿或重复提交创建
      setPrompts((current) => [createdRow, ...current]);
      if (values.activateNow) {
        try {
          const activatedBody = await request<{ data: SystemPrompt }>(
            `/api/admin/system/prompts/${createdRow.id}/activate`,
            { method: 'POST' },
          );
          const activeRow = activatedBody.data;
          setPrompts((current) =>
            current.map((item) =>
              item.id === activeRow.id
                ? activeRow
                : item.type === activeRow.type
                  ? { ...item, enabled: false }
                  : item,
            ),
          );
          message.success('新版本已保存并启用，下一次模型调用生效');
        } catch (activateError) {
          if (!isHandledRequestError(activateError)) {
            message.warning('新版本已保存为草稿，但立即启用失败，可在列表中重试启用');
          }
        }
      } else {
        message.success('新版本已保存，启用后才会生效');
      }
      setEditing(false);
      // 2. 同步刷新默认模板对照状态（带请求序号防旧响应覆盖，不阻断主流程）
      refreshDefaults();
    } catch (error) {
      if (!isHandledRequestError(error)) {
        message.error('保存失败，请检查输入后重试');
      }
    } finally {
      setSaving(false);
    }
  };

  const activate = async (row: SystemPrompt) => {
    setBusyId(row.id);
    try {
      const body = await request<{ data: SystemPrompt }>(
        `/api/admin/system/prompts/${row.id}/activate`,
        { method: 'POST' },
      );
      setPrompts((current) =>
        current.map((item) =>
          item.id === row.id
            ? body.data
            : item.type === row.type
              ? { ...item, enabled: false }
              : item,
        ),
      );
      message.success('已启用，下一次模型调用生效');
      refreshDefaults();
    } catch (error) {
      if (!isHandledRequestError(error)) {
        message.error('启用失败，请稍后重试');
      }
    } finally {
      setBusyId(null);
    }
  };

  const removeDraft = async (row: SystemPrompt) => {
    setBusyId(row.id);
    try {
      await request(`/api/admin/system/prompts/${row.id}`, {
        method: 'DELETE',
      });
      setPrompts((current) => current.filter((item) => item.id !== row.id));
      message.success('草稿版本已删除');
    } catch (error) {
      if (!isHandledRequestError(error)) {
        message.error('删除失败，请稍后重试');
      }
    } finally {
      setBusyId(null);
    }
  };

  const disable = async (row: SystemPrompt) => {
    setBusyId(row.id);
    try {
      const body = await request<{ data: SystemPrompt }>(
        `/api/admin/system/prompts/${row.id}/disable`,
        { method: 'POST' },
      );
      setPrompts((current) =>
        current.map((item) => (item.id === row.id ? body.data : item)),
      );
      message.success('已停用，该用途场景已回退系统默认模板');
      refreshDefaults();
    } catch (error) {
      if (!isHandledRequestError(error)) {
        message.error('停用失败，请稍后重试');
      }
    } finally {
      setBusyId(null);
    }
  };

  const resetTypeToDefault = async (type: string) => {
    setBusyId(type);
    try {
      const body = await request<{ data: SystemPrompt }>(
        `/api/admin/system/prompts/${type}/reset-default`,
        { method: 'POST' },
      );
      setPrompts((current) => [
        body.data,
        ...current.map((item) =>
          item.type === type ? { ...item, enabled: false } : item,
        ),
      ]);
      message.success('已恢复并启用系统最新默认提示词');
      refreshDefaults();
    } catch (error) {
      if (!isHandledRequestError(error)) {
        message.error('恢复默认失败，请稍后重试');
      }
    } finally {
      setBusyId(null);
    }
  };

  const selectedDefault =
    activeType !== 'ALL' ? defaultByType.get(activeType) : undefined;
  const selectedActive =
    activeType !== 'ALL' ? activeByType.get(activeType) : undefined;

  // 2. 查看弹窗里的对比基准：未启用版本对比“当前线上启用版本”，已启用版本对比“系统默认模板”
  const compareTarget = useMemo(() => {
    if (!viewing) return null;
    if (!viewing.enabled) {
      const currentActive = activeByType.get(viewing.type);
      if (currentActive) {
        return {
          title: `当前启用版本「${currentActive.name}」`,
          content: currentActive.content,
        };
      }
    }
    const def = defaultByType.get(viewing.type);
    if (def) {
      return {
        title: '系统最新默认模板',
        content: def.defaultContent,
      };
    }
    return null;
  }, [viewing, activeByType, defaultByType]);

  const diffResult = useMemo(() => {
    if (!viewing || !compareTarget) return [];
    return diffLines(compareTarget.content, viewing.content);
  }, [viewing, compareTarget]);

  const showRagMarkerWarning =
    watchedType === 'RAG_REPLY' &&
    watchedContent.trim().length > 0 &&
    !watchedContent.includes('[资料');

  return (
    <PageContainer
      title="Prompt 管理"
      content="按模型用途区分场景，每类仅启用一个版本。修改时另存新版本，支持版本差异对比与随时回滚。"
    >
      <Flex vertical gap="middle">
        {failed ? (
          <Alert
            type="error"
            title="提示词加载失败"
            action={<Button onClick={() => void load()}>重试</Button>}
          />
        ) : null}

        {activeType === 'ALL' && outdatedDefaults.length > 0 ? (
          <Alert
            type="info"
            showIcon
            title={`检测到 ${outdatedDefaults.map((item) => item.label).join('、')} 的当前生效内容与代码最新默认模板不一致（如旧版引导语或自定义内容），可切换对应场景 Tab 一键对比或恢复默认。`}
          />
        ) : null}

        <Tabs
          activeKey={activeType}
          onChange={setActiveType}
          items={[
            { key: 'ALL', label: `全部场景 (${prompts.length})` },
            ...promptTypes.map((item) => {
              const count = prompts.filter(
                (row) => row.type === item.value,
              ).length;
              return {
                key: item.value,
                label: `${item.label} (${count})`,
              };
            }),
          ]}
        />

        {selectedDefault ? (
          <Card
            size="small"
            title={`当前生效：${selectedDefault.label}`}
            extra={
              <Space>
                <Tag color={selectedDefault.matchesDefault ? 'blue' : 'gold'}>
                  {selectedDefault.matchesDefault
                    ? '与最新默认一致'
                    : '自定义 / 非最新默认'}
                </Tag>
                {selectedActive ? (
                  <Button
                    size="small"
                    onClick={() => {
                      setViewing(selectedActive);
                      setViewMode('diff');
                    }}
                  >
                    与默认模板对比
                  </Button>
                ) : null}
                {!selectedDefault.matchesDefault ? (
                  <Popconfirm
                    title={`恢复「${selectedDefault.label}」为系统最新默认？`}
                    description="将基于代码内置最新默认模板新建一条版本并立即启用，旧版本仍会保留。"
                    okText="确定"
                    cancelText="取消"
                    onConfirm={() =>
                      void resetTypeToDefault(selectedDefault.type)
                    }
                  >
                    <Button
                      size="small"
                      type="primary"
                      ghost
                      loading={busyId === selectedDefault.type}
                      disabled={busyId !== null}
                    >
                      恢复默认
                    </Button>
                  </Popconfirm>
                ) : null}
              </Space>
            }
          >
            <Descriptions size="small" column={{ xs: 1, sm: 3 }}>
              <Descriptions.Item label="生效版本">
                {selectedActive?.name ?? '出厂默认'}
              </Descriptions.Item>
              <Descriptions.Item label="最近启用人">
                {selectedDefault.updatedBy ?? '-'}
              </Descriptions.Item>
              <Descriptions.Item label="最近更新时间">
                {formatDateTime(selectedDefault.updatedAt)}
              </Descriptions.Item>
            </Descriptions>
          </Card>
        ) : null}

        <Flex justify="space-between" align="center" wrap="wrap" gap="small">
          <Space wrap>
            <Button type="primary" onClick={() => openCreate()}>
              新建 Prompt
            </Button>
            <Button onClick={() => void load()} loading={loading}>
              刷新
            </Button>
          </Space>
          <Space wrap>
            <Input.Search
              allowClear
              placeholder="搜索版本名称或提示词内容"
              value={keyword}
              onChange={(event) => setKeyword(event.target.value)}
            />
            <Space size="small">
              <Typography.Text type="secondary">仅看已启用</Typography.Text>
              <Switch checked={onlyEnabled} onChange={setOnlyEnabled} />
            </Space>
          </Space>
        </Flex>

        <Table<SystemPrompt>
          rowKey="id"
          loading={loading}
          dataSource={filteredPrompts}
          scroll={{ x: 960 }}
          pagination={{ defaultPageSize: 10, showSizeChanger: true }}
          columns={[
            { title: '版本名称', dataIndex: 'name', width: 200 },
            {
              title: '用途场景',
              dataIndex: 'type',
              width: 180,
              filters: promptTypes.map((item) => ({
                text: item.label,
                value: item.value,
              })),
              onFilter: (value, row) => row.type === value,
              render: (_, row) => (
                <Space orientation="vertical" size={0}>
                  <span>{row.label}</span>
                  <Typography.Text type="secondary">{row.type}</Typography.Text>
                </Space>
              ),
            },
            {
              title: '状态',
              dataIndex: 'enabled',
              width: 100,
              render: (value) => (
                <Tag color={value ? 'green' : 'default'}>
                  {value ? '已启用' : '未启用'}
                </Tag>
              ),
            },
            {
              title: '创建时间',
              dataIndex: 'createdAt',
              width: 180,
              render: (value) => formatDateTime(value),
            },
            { title: '创建人', dataIndex: 'createdBy', width: 140 },
            {
              title: '操作',
              key: 'actions',
              width: 320,
              render: (_, row) => (
                <Space size="small">
                  <Button
                    size="small"
                    onClick={() => {
                      setViewing(row);
                      setViewMode('content');
                    }}
                  >
                    查看
                  </Button>
                  <Button size="small" onClick={() => openCreate(row)}>
                    修改并另存
                  </Button>
                  {row.enabled ? (
                    <Popconfirm
                      title={`停用「${row.name}」？`}
                      description="停用后该用途场景将自动回退使用系统默认模板。"
                      okText="确定"
                      cancelText="取消"
                      onConfirm={() => void disable(row)}
                    >
                      <Button
                        size="small"
                        disabled={busyId !== null}
                        loading={busyId === row.id}
                      >
                        停用
                      </Button>
                    </Popconfirm>
                  ) : (
                    <Popconfirm
                      title={`启用「${row.name}」？`}
                      description="该用途场景原启用版本会自动停用。"
                      okText="确定"
                      cancelText="取消"
                      onConfirm={() => void activate(row)}
                    >
                      <Button
                        size="small"
                        type="primary"
                        ghost
                        disabled={busyId !== null}
                        loading={busyId === row.id}
                      >
                        启用
                      </Button>
                    </Popconfirm>
                  )}
                  {!row.enabled ? (
                    <Popconfirm
                      title={`删除草稿「${row.name}」？`}
                      description="删除后不可恢复，仅未启用版本支持删除。"
                      okText="确定"
                      cancelText="取消"
                      onConfirm={() => void removeDraft(row)}
                    >
                      <Button
                        size="small"
                        danger
                        disabled={busyId !== null}
                        loading={busyId === row.id}
                      >
                        删除
                      </Button>
                    </Popconfirm>
                  ) : null}
                </Space>
              ),
            },
          ]}
        />
      </Flex>

      <Modal
        title={copying ? '修改并另存为新版本' : '新建 Prompt 版本'}
        width={720}
        open={editing}
        forceRender
        onCancel={() => {
          if (!saving) setEditing(false);
        }}
        onOk={() => form.submit()}
        okText="保存新版本"
        confirmLoading={saving}
        cancelButtonProps={{ disabled: saving }}
      >
        <Form form={form} layout="vertical" onFinish={save} disabled={saving}>
          <Form.Item
            name="type"
            label="用途场景"
            rules={[{ required: true }]}
            extra={
              copying
                ? '基于已有版本派生时已锁定用途场景，避免误覆盖其他模型入口。'
                : undefined
            }
          >
            <Select options={promptTypes} disabled={copying} />
          </Form.Item>
          <Form.Item
            name="name"
            label="版本名称"
            rules={[
              { required: true, whitespace: true, message: '请输入版本名称' },
              { max: 128 },
            ]}
          >
            <Input maxLength={128} placeholder="例如：飞书客服语气优化 v2" />
          </Form.Item>
          <Form.Item
            name="content"
            label="System Prompt"
            extra={
              defaultByType.size > 0 ? (
                <Button type="link" size="small" onClick={fillDefaultTemplate}>
                  填入系统默认模板
                </Button>
              ) : null
            }
            rules={[
              {
                required: true,
                whitespace: true,
                message: '请输入提示词，不能全为空白',
              },
              { max: 16000 },
            ]}
          >
            <Input.TextArea rows={12} maxLength={16000} showCount />
          </Form.Item>
          {showRagMarkerWarning ? (
            <Alert
              type="warning"
              showIcon
              title="RAG 知识回复依赖 [资料N] 标记生成参考文档链接，当前文本未包含该标记，建议确认是否需要保留。"
            />
          ) : null}
          <Form.Item name="activateNow" valuePropName="checked">
            <Checkbox>保存后立即启用（停用同场景当前版本）</Checkbox>
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        title={viewing?.name}
        width={760}
        open={viewing !== null}
        destroyOnHidden
        footer={null}
        onCancel={() => setViewing(null)}
      >
        <Flex vertical gap="small">
          <Flex justify="space-between" align="center" wrap="wrap" gap="small">
            <Space wrap>
              <Tag color={viewing?.enabled ? 'green' : 'default'}>
                {viewing?.enabled ? '已启用' : '未启用'}
              </Tag>
              <Typography.Text>
                {viewing?.label}（{viewing?.type}）
              </Typography.Text>
              <Typography.Text type="secondary">
                创建于 {formatDateTime(viewing?.createdAt)} · 创建人{' '}
                {viewing?.createdBy}
              </Typography.Text>
            </Space>
            {compareTarget ? (
              <Segmented
                value={viewMode}
                onChange={(value) => setViewMode(value as 'content' | 'diff')}
                options={[
                  { label: '完整正文', value: 'content' },
                  { label: '差异对比', value: 'diff' },
                ]}
              />
            ) : null}
          </Flex>
          <Typography.Text type="secondary">
            内容指纹：{viewing?.revision}
          </Typography.Text>
          {viewMode === 'diff' && compareTarget ? (
            <Card size="small" title={`对比基准：${compareTarget.title}`}>
              <Flex vertical gap={2}>
                {diffResult.map((line) => (
                  <Typography.Text
                    key={line.id}
                    type={
                      line.kind === 'add'
                        ? 'success'
                        : line.kind === 'remove'
                          ? 'danger'
                          : undefined
                    }
                    delete={line.kind === 'remove'}
                  >
                    {line.kind === 'add'
                      ? `+ ${line.text}`
                      : line.kind === 'remove'
                        ? `- ${line.text}`
                        : `  ${line.text}`}
                  </Typography.Text>
                ))}
              </Flex>
            </Card>
          ) : (
            <Input.TextArea
              aria-label="提示词历史内容"
              value={viewing?.content}
              readOnly
              rows={16}
            />
          )}
        </Flex>
      </Modal>
    </PageContainer>
  );
}
