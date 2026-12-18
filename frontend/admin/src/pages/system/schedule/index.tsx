import { PageContainer } from '@ant-design/pro-components';
import { request } from '@umijs/max';
import {
  Alert,
  Button,
  Card,
  Flex,
  Form,
  Input,
  Modal,
  message,
  Popconfirm,
  Popover,
  Select,
  Space,
  Table,
  Typography,
} from 'antd';
import type { ColumnsType } from 'antd/es/table';
import React, { useCallback, useEffect, useMemo, useRef, useState } from 'react';

type ScheduleTaskStatus = 'ENABLED' | 'DISABLED';

interface ScheduleScriptItem {
  code: string;
  name: string;
  defaultCron: string;
  defaultDescription: string;
}

interface ScheduleTaskItem {
  id: string;
  cron: string;
  script: string;
  status: ScheduleTaskStatus;
  description: string;
  nextRunAt?: string | null;
  lastRunAt?: string | null;
  updatedBy: string;
  updatedAt?: string | null;
}

interface ScheduleLogItem {
  id: number;
  taskId: string;
  script: string;
  pod: string;
  status: string;
  result: string;
  executedAt?: string | null;
  finishedAt?: string | null;
  elapsedMs: number;
}

interface ScheduleLogPage {
  items: ScheduleLogItem[];
  total: number;
  page: number;
  pageSize: number;
}

interface TaskFormValues {
  cron: string;
  script: string;
  description?: string;
  status: ScheduleTaskStatus;
}

const STATUS_OPTIONS: { value: ScheduleTaskStatus; label: string }[] = [
  { value: 'ENABLED', label: '开启' },
  { value: 'DISABLED', label: '关闭' },
];

const CRON_TUTORIAL_CONTENT = (
  <Space orientation="vertical" size="small">
    <Typography.Text>5 位格式：分 时 日 月 周（精确到分钟）</Typography.Text>
    <Typography.Text>6 位格式：秒 分 时 日 月 周（精确到秒）</Typography.Text>
    <Typography.Text code>*/5 * * * *</Typography.Text>
    <Typography.Text type="secondary">每 5 分钟执行一次</Typography.Text>
    <Typography.Text code>0 8 * * *</Typography.Text>
    <Typography.Text type="secondary">每天 08:00 执行</Typography.Text>
    <Typography.Text code>*/30 * * * * *</Typography.Text>
    <Typography.Text type="secondary">每 30 秒执行一次</Typography.Text>
  </Space>
);

const LOG_PAGE_SIZE = 10;

/** 去掉 ISO 字符串中的 T 与毫秒部分，展示为可读时间。 */
function formatDateTime(value?: string | null): string {
  if (!value) {
    return '-';
  }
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

/**
 * 定时任务管理页面。
 * 支持按状态与脚本关键词检索、动态增删改 crontab 任务、切换启停状态及分页查看执行记录。
 */
const SchedulePage: React.FC = () => {
  const [tasks, setTasks] = useState<ScheduleTaskItem[]>([]);
  const [scripts, setScripts] = useState<ScheduleScriptItem[]>([]);
  const [loading, setLoading] = useState(true);
  const [failed, setFailed] = useState(false);
  const [statusFilter, setStatusFilter] = useState<
    ScheduleTaskStatus | undefined
  >(undefined);
  const [searchInput, setSearchInput] = useState('');
  const [keyword, setKeyword] = useState('');
  const [modalOpen, setModalOpen] = useState(false);
  const [editingTask, setEditingTask] = useState<ScheduleTaskItem | null>(null);
  const [saving, setSaving] = useState(false);
  const [busyAction, setBusyAction] = useState<{
    id: string;
    kind: 'status' | 'delete';
  } | null>(null);

  const [logTask, setLogTask] = useState<ScheduleTaskItem | null>(null);
  const [logPage, setLogPage] = useState<ScheduleLogPage>({
    items: [],
    total: 0,
    page: 1,
    pageSize: LOG_PAGE_SIZE,
  });
  const [logLoading, setLogLoading] = useState(false);
  const [logFailed, setLogFailed] = useState(false);

  const listSeqRef = useRef(0);
  const logSeqRef = useRef(0);

  const [form] = Form.useForm<TaskFormValues>();

  const loadTasksAndScripts = useCallback(
    async (
      nextStatus: ScheduleTaskStatus | undefined = statusFilter,
      nextKeyword: string = keyword,
    ) => {
      const seq = ++listSeqRef.current;
      setLoading(true);
      setFailed(false);
      try {
        const params: Record<string, string> = {};
        if (nextStatus) {
          params.status = nextStatus;
        }
        if (nextKeyword.trim()) {
          params.keyword = nextKeyword.trim();
        }
        const [taskBody, scriptBody] = await Promise.all([
          request<{ data: ScheduleTaskItem[] }>('/api/admin/system/schedules', {
            params,
          }),
          request<{ data: ScheduleScriptItem[] }>(
            '/api/admin/system/schedules/scripts',
          ).catch(() => ({ data: [] as ScheduleScriptItem[] })),
        ]);
        if (seq !== listSeqRef.current) return;
        setTasks(taskBody.data ?? []);
        if (scriptBody.data && scriptBody.data.length > 0) {
          setScripts(scriptBody.data);
        }
      } catch {
        if (seq === listSeqRef.current) {
          setFailed(true);
        }
      } finally {
        if (seq === listSeqRef.current) {
          setLoading(false);
        }
      }
    },
    [statusFilter, keyword],
  );

  useEffect(() => {
    void loadTasksAndScripts(statusFilter, keyword);
  }, [loadTasksAndScripts, statusFilter, keyword]);

  const loadLogs = useCallback(async (taskId: string, page = 1) => {
    const seq = ++logSeqRef.current;
    setLogLoading(true);
    setLogFailed(false);
    try {
      const body = await request<{ data: ScheduleLogPage }>(
        `/api/admin/system/schedules/${taskId}/logs`,
        {
          params: {
            page,
            pageSize: LOG_PAGE_SIZE,
          },
        },
      );
      if (seq !== logSeqRef.current) return;
      setLogPage(
        body.data ?? {
          items: [],
          total: 0,
          page,
          pageSize: LOG_PAGE_SIZE,
        },
      );
    } catch {
      if (seq === logSeqRef.current) {
        setLogFailed(true);
      }
    } finally {
      if (seq === logSeqRef.current) {
        setLogLoading(false);
      }
    }
  }, []);

  const scriptOptions = useMemo(
    () =>
      scripts.map((item) => ({
        value: item.code,
        label: item.name ? `${item.code}（${item.name}）` : item.code,
      })),
    [scripts],
  );

  const scriptMap = useMemo(() => {
    const map = new Map<string, ScheduleScriptItem>();
    for (const item of scripts) {
      map.set(item.code, item);
    }
    return map;
  }, [scripts]);

  const openCreateModal = () => {
    setEditingTask(null);
    form.resetFields();
    form.setFieldsValue({
      cron: '',
      script: undefined,
      description: '',
      status: 'ENABLED',
    });
    setModalOpen(true);
  };

  const openEditModal = (task: ScheduleTaskItem) => {
    setEditingTask(task);
    form.setFieldsValue({
      cron: task.cron,
      script: task.script,
      description: task.description,
      status: task.status,
    });
    setModalOpen(true);
  };

  const openLogsModal = (task: ScheduleTaskItem) => {
    setLogTask(task);
    setLogPage({
      items: [],
      total: 0,
      page: 1,
      pageSize: LOG_PAGE_SIZE,
    });
    void loadLogs(task.id, 1);
  };

  const handleScriptChange = (value?: string) => {
    if (!value || editingTask) {
      return;
    }
    const meta = scriptMap.get(value);
    if (!meta) {
      return;
    }
    const currentCron = form.getFieldValue('cron');
    const currentDesc = form.getFieldValue('description');
    form.setFieldsValue({
      cron: currentCron?.trim() ? currentCron : meta.defaultCron,
      description: currentDesc?.trim() ? currentDesc : meta.defaultDescription,
    });
  };

  const handleSaveTask = async (values: TaskFormValues) => {
    setSaving(true);
    try {
      const payload = {
        cron: values.cron.trim(),
        script: values.script,
        description: values.description?.trim() ?? '',
        status: values.status,
      };
      if (editingTask) {
        const body = await request<{ data: ScheduleTaskItem }>(
          `/api/admin/system/schedules/${editingTask.id}`,
          {
            method: 'PUT',
            data: payload,
          },
        );
        setTasks((prev) =>
          prev.map((item) => (item.id === editingTask.id ? body.data : item)),
        );
        message.success('定时任务已更新');
      } else {
        const body = await request<{ data: ScheduleTaskItem }>(
          '/api/admin/system/schedules',
          {
            method: 'POST',
            data: payload,
          },
        );
        setTasks((prev) => [body.data, ...prev]);
        message.success('定时任务已添加');
      }
      setModalOpen(false);
      setEditingTask(null);
    } catch (error) {
      if (!isHandledRequestError(error)) {
        message.error('保存失败，请检查表达式或配置后重试');
      }
    } finally {
      setSaving(false);
    }
  };

  const handleToggleStatus = async (task: ScheduleTaskItem) => {
    const nextStatus: ScheduleTaskStatus =
      task.status === 'ENABLED' ? 'DISABLED' : 'ENABLED';
    setBusyAction({ id: task.id, kind: 'status' });
    try {
      const body = await request<{ data: ScheduleTaskItem }>(
        `/api/admin/system/schedules/${task.id}/status`,
        {
          method: 'POST',
          data: { status: nextStatus },
        },
      );
      setTasks((prev) =>
        prev.map((item) => (item.id === task.id ? body.data : item)),
      );
      message.success(nextStatus === 'ENABLED' ? '任务已开启' : '任务已关闭');
    } catch (error) {
      if (!isHandledRequestError(error)) {
        message.error('状态切换失败，请稍后重试');
      }
    } finally {
      setBusyAction(null);
    }
  };

  const handleDeleteTask = async (task: ScheduleTaskItem) => {
    setBusyAction({ id: task.id, kind: 'delete' });
    try {
      await request(`/api/admin/system/schedules/${task.id}`, {
        method: 'DELETE',
      });
      setTasks((prev) => prev.filter((item) => item.id !== task.id));
      if (logTask?.id === task.id) {
        logSeqRef.current += 1;
        setLogTask(null);
      }
      message.success('定时任务已删除');
    } catch (error) {
      if (!isHandledRequestError(error)) {
        message.error('删除失败，请稍后重试');
      }
    } finally {
      setBusyAction(null);
    }
  };

  const columns: ColumnsType<ScheduleTaskItem> = [
    {
      title: '任务时间',
      dataIndex: 'cron',
      width: 160,
      render: (value: string) => (
        <Typography.Text code>{value}</Typography.Text>
      ),
    },
    {
      title: '任务脚本',
      dataIndex: 'script',
      width: 240,
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 140,
      render: (status: ScheduleTaskStatus, row) => (
        <Space size={0}>
          <Popconfirm
            title={
              status === 'ENABLED'
                ? `确认关闭任务「${row.script}」？`
                : `确认开启任务「${row.script}」？`
            }
            okText="确定"
            cancelText="取消"
            onConfirm={() => void handleToggleStatus(row)}
          >
            <Button
              type="link"
              size="small"
              loading={
                busyAction?.id === row.id && busyAction.kind === 'status'
              }
              disabled={
                busyAction !== null &&
                !(busyAction.id === row.id && busyAction.kind === 'status')
              }
            >
              <Typography.Text
                type={status === 'ENABLED' ? 'success' : 'secondary'}
              >
                {status === 'ENABLED' ? '[开]' : '[关]'}
              </Typography.Text>
            </Button>
          </Popconfirm>
          <Button type="link" size="small" onClick={() => openLogsModal(row)}>
            [记录]
          </Button>
        </Space>
      ),
    },
    {
      title: '任务说明',
      dataIndex: 'description',
      render: (value: string) => value || '-',
    },
    {
      title: '操作',
      key: 'actions',
      width: 150,
      render: (_, row) => (
        <Space size="small">
          <Button
            type="primary"
            size="small"
            disabled={busyAction !== null}
            onClick={() => openEditModal(row)}
          >
            编辑
          </Button>
          <Popconfirm
            title={`确认删除任务「${row.script}」？`}
            description="删除后该定时任务将停止调度。"
            okText="确定"
            cancelText="取消"
            onConfirm={() => void handleDeleteTask(row)}
          >
            <Button
              type="primary"
              danger
              size="small"
              loading={
                busyAction?.id === row.id && busyAction.kind === 'delete'
              }
              disabled={
                busyAction !== null &&
                !(busyAction.id === row.id && busyAction.kind === 'delete')
              }
            >
              删除
            </Button>
          </Popconfirm>
        </Space>
      ),
    },
    {
      title: '最近更新',
      key: 'updated',
      width: 220,
      render: (_, row) => (
        <Space orientation="vertical" size={0}>
          <Typography.Text>{row.updatedBy || '-'}</Typography.Text>
          <Typography.Text type="secondary">
            更新：{formatDateTime(row.updatedAt)}
          </Typography.Text>
        </Space>
      ),
    },
  ];

  const logColumns: ColumnsType<ScheduleLogItem> = [
    {
      title: 'id',
      dataIndex: 'id',
      width: 110,
    },
    {
      title: '执行时间',
      dataIndex: 'executedAt',
      width: 180,
      render: (value?: string | null) => formatDateTime(value),
    },
    {
      title: '执行pod',
      dataIndex: 'pod',
      width: 240,
      render: (value: string) => value || '-',
    },
    {
      title: '执行结果 (err)',
      dataIndex: 'result',
      render: (value: string, row) => (
        <Typography.Text type={row.status === 'FAILED' ? 'danger' : undefined}>
          {value || '-'}
        </Typography.Text>
      ),
    },
  ];

  return (
    <PageContainer title="定时任务列表">
      <Flex vertical gap="middle">
        {failed ? (
          <Alert
            type="error"
            title="定时任务加载失败"
            action={
              <Button
                onClick={() => void loadTasksAndScripts(statusFilter, keyword)}
              >
                重试
              </Button>
            }
          />
        ) : null}

        <Card>
          <Flex vertical gap="middle">
            <Flex
              justify="space-between"
              align="center"
              wrap="wrap"
              gap="small"
            >
              <Space wrap size="middle">
                <Space size="small">
                  <Typography.Text>状态</Typography.Text>
                  <Select<ScheduleTaskStatus>
                    aria-label="状态筛选"
                    allowClear
                    placeholder="请选择"
                    value={statusFilter}
                    onChange={(value) => setStatusFilter(value)}
                    options={STATUS_OPTIONS}
                    popupMatchSelectWidth={false}
                  />
                </Space>
                <Space size="small">
                  <Typography.Text>任务搜索</Typography.Text>
                  <Input.Search
                    allowClear
                    placeholder="输入脚本名"
                    value={searchInput}
                    onChange={(event) => {
                      const next = event.target.value;
                      setSearchInput(next);
                      if (!next) {
                        setKeyword('');
                      }
                    }}
                    onSearch={(value) => setKeyword(value)}
                  />
                </Space>
              </Space>

              <Space>
                <Button
                  onClick={() =>
                    void loadTasksAndScripts(statusFilter, keyword)
                  }
                  loading={loading}
                >
                  刷新
                </Button>
                <Button type="primary" onClick={openCreateModal}>
                  添加任务
                </Button>
              </Space>
            </Flex>

            <Table<ScheduleTaskItem>
              rowKey="id"
              bordered
              loading={loading}
              dataSource={tasks}
              columns={columns}
              scroll={{ x: 1000 }}
              pagination={{
                defaultPageSize: 10,
                showSizeChanger: true,
                showTotal: (total) => `共 ${total} 条`,
              }}
            />
          </Flex>
        </Card>
      </Flex>

      <Modal
        title={editingTask ? '编辑任务' : '添加任务'}
        width={640}
        open={modalOpen}
        forceRender
        confirmLoading={saving}
        cancelButtonProps={{ disabled: saving }}
        onCancel={() => {
          if (!saving) {
            setModalOpen(false);
            setEditingTask(null);
          }
        }}
        onOk={() => form.submit()}
        okText="保存"
        cancelText="取消"
      >
        <Form<TaskFormValues>
          form={form}
          labelCol={{ span: 5 }}
          wrapperCol={{ span: 18 }}
          disabled={saving}
          onFinish={handleSaveTask}
        >
          <Form.Item
            label="任务时间"
            required
            extra="提示：任务时间五位精确到分钟，六位精确到秒。"
          >
            <Flex align="center" gap="small">
              <Form.Item
                name="cron"
                noStyle
                rules={[
                  {
                    required: true,
                    whitespace: true,
                    message: '请输入任务时间',
                  },
                  {
                    validator: async (_, value: string) => {
                      if (!value?.trim()) {
                        return;
                      }
                      const parts = value.trim().split(/\s+/);
                      if (parts.length !== 5 && parts.length !== 6) {
                        throw new Error(
                          '任务时间需为 5 位（分钟）或 6 位（秒）crontab 表达式',
                        );
                      }
                    },
                  },
                ]}
              >
                <Input aria-label="任务时间" placeholder="* * * * *" />
              </Form.Item>
              <Popover
                title="Crontab 表达式教程"
                content={CRON_TUTORIAL_CONTENT}
                trigger="click"
              >
                <Button type="link" size="small">
                  (crontab 表达式输入教程)
                </Button>
              </Popover>
            </Flex>
          </Form.Item>

          <Form.Item
            name="script"
            label="任务脚本"
            rules={[{ required: true, message: '请选择已存在的脚本' }]}
          >
            <Select
              showSearch
              allowClear
              placeholder="--请选择已存在的脚本--"
              options={scriptOptions}
              onChange={handleScriptChange}
            />
          </Form.Item>

          <Form.Item name="description" label="备注说明">
            <Input maxLength={512} placeholder="请输入备注说明" />
          </Form.Item>

          <Form.Item
            name="status"
            label="任务状态"
            rules={[{ required: true, message: '请选择任务状态' }]}
          >
            <Select placeholder="请选择" options={STATUS_OPTIONS} />
          </Form.Item>
        </Form>
      </Modal>

      <Modal
        title="[记录]"
        width={920}
        open={logTask !== null}
        destroyOnHidden
        footer={null}
        onCancel={() => {
          logSeqRef.current += 1;
          setLogTask(null);
        }}
      >
        <Flex vertical gap="small">
          <Flex justify="space-between" align="center" wrap="wrap" gap="small">
            <Typography.Text>
              当前脚本：
              <Typography.Text strong>{logTask?.script}</Typography.Text>
            </Typography.Text>
            {logTask ? (
              <Button
                size="small"
                loading={logLoading}
                onClick={() => void loadLogs(logTask.id, logPage.page)}
              >
                刷新记录
              </Button>
            ) : null}
          </Flex>
          {logFailed ? (
            <Alert
              type="error"
              title="执行记录加载失败"
              action={
                logTask ? (
                  <Button
                    size="small"
                    onClick={() => void loadLogs(logTask.id, logPage.page)}
                  >
                    重试
                  </Button>
                ) : null
              }
            />
          ) : null}
          <Table<ScheduleLogItem>
            rowKey="id"
            bordered
            size="small"
            loading={logLoading}
            dataSource={logPage.items}
            columns={logColumns}
            scroll={{ x: 760 }}
            pagination={{
              current: logPage.page,
              pageSize: logPage.pageSize,
              total: logPage.total,
              showSizeChanger: false,
              showQuickJumper: true,
              showTotal: (total) => `共 ${total} 条`,
              onChange: (nextPage) => {
                if (logTask) {
                  void loadLogs(logTask.id, nextPage);
                }
              },
            }}
          />
        </Flex>
      </Modal>
    </PageContainer>
  );
};

export default SchedulePage;
