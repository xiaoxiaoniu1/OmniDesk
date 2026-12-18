import { PageContainer } from '@ant-design/pro-components';
import { request } from '@umijs/max';
import {
  Alert,
  Badge,
  Button,
  Card,
  Col,
  Descriptions,
  Divider,
  Drawer,
  Empty,
  Flex,
  Form,
  Image,
  Input,
  List,
  message,
  Radio,
  Row,
  Select,
  Space,
  Statistic,
  Table,
  Tag,
  Timeline,
  Typography,
} from 'antd';
import type { ColumnsType } from 'antd/es/table';
import React, { useCallback, useEffect, useRef, useState } from 'react';

type WorkOrderDomain = 'INVOICE' | 'BUG';
type WorkOrderStatus = 'SUBMITTED' | 'PROCESSING' | 'COMPLETED' | 'CLOSED' | 'CANCELLED';
type HandleAction = 'ACCEPT' | 'UPDATE_PROGRESS' | 'COMPLETE' | 'CLOSE' | 'ADD_NOTE';

interface WorkOrderSummaryItem {
  workOrderId: number;
  ticketNo: string;
  customerId: string;
  conversationId: string;
  domain: WorkOrderDomain;
  sceneCode: string;
  sceneName: string;
  titleSummary: string;
  moduleName: string;
  status: WorkOrderStatus;
  statusName: string;
  progress: string;
  assignedStaffId?: string | null;
  unreadCustomerUpdates: number;
  createdAt?: string | null;
  updatedAt?: string | null;
  finishedAt?: string | null;
}

interface WorkOrderPageData {
  items: WorkOrderSummaryItem[];
  total: number;
  page: number;
  pageSize: number;
  statusCounts: Record<string, number>;
}

interface AttachmentItem {
  attachmentId: string;
  name: string;
  mime: string;
  size: number;
  previewUrl: string;
}

interface EventItem {
  eventId: string;
  eventType: string;
  actorType: string;
  actorId: string;
  sourceMessageId?: string | null;
  diffJson?: string | null;
  note: string;
  createdAt?: string | null;
}

interface WorkOrderDetailData extends WorkOrderSummaryItem {
  sessionId: string;
  sourceMessageId?: string | null;
  result: string;
  payload: Record<string, unknown>;
  attachments: AttachmentItem[];
  cancelReason?: string | null;
  events: EventItem[];
}

interface HandleFormValues {
  action: HandleAction;
  progress?: string;
  result?: string;
  note?: string;
}

const DOMAIN_OPTIONS = [
  { value: 'INVOICE', label: '发票工单' },
  { value: 'BUG', label: 'Bug 工单' },
];

const SCENE_OPTIONS = [
  { value: 'bug.general', label: 'Bug 工单 (bug.general)' },
  { value: 'invoice.reissue', label: '发票重开 (invoice.reissue)' },
  { value: 'invoice.resend', label: '发票重新发送 (invoice.resend)' },
  { value: 'invoice.vat_special', label: '增值税专用发票申请 (invoice.vat_special)' },
  { value: 'invoice.public_transfer', label: '对公转账订单开票 (invoice.public_transfer)' },
  { value: 'invoice.harmony', label: '鸿蒙系统订单开票 (invoice.harmony)' },
  { value: 'invoice.merge', label: '多笔订单合并开票 (invoice.merge)' },
  { value: 'invoice.stuck', label: '公众号长期“开票中” (invoice.stuck)' },
];

const STATUS_META: Record<WorkOrderStatus, { label: string; color: string }> = {
  SUBMITTED: { label: '已提交', color: 'gold' },
  PROCESSING: { label: '处理中', color: 'processing' },
  COMPLETED: { label: '已完成', color: 'success' },
  CLOSED: { label: '已关闭', color: 'default' },
  CANCELLED: { label: '已取消', color: 'error' },
};

const PAYLOAD_FIELD_LABELS: Record<string, string> = {
  original_invoice_no: '原发票号码',
  original_company_name: '原发票公司名称',
  original_tax_no: '原发票税号',
  original_invoice_image_list: '原发票截图附件',
  target_company_name: '重开发票公司名称',
  target_tax_no: '重开发票税号',
  invoice_no: '已开发票号码',
  company_name: '公司名称 / 发票抬头',
  tax_no: '公司税号',
  invoice_amount: '开票金额（元）',
  reissue_reason: '发票重开理由',
  resend_reason: '重新发送原因',
  email: '接收邮箱',
  invoice_formats: '发票文件格式',
  special_notes: '特殊备注',
  invoice_image_list: '发票截图附件',
  order_receipt_image_list: '订单/支付凭证截图',
  transfer_image_list: '对公转账截图',
  order_no: '鸿蒙订单号',
  order_image_list: '订单截图附件',
  transaction_nos: '合并开票交易单号',
  progress_image_list: '公众号开票进度截图',
  ticket_title: '工单标题',
  problem_description: '异常现象描述',
  module_name: '功能模块',
  reproduction_steps: '复现步骤',
  expected_result: '预期结果',
  occurrence_time: '发生时间',
  occurrence_frequency: '出现频率',
  attempted_solutions: '已尝试但无效的方案',
  original_image_list: '原始报错/操作截图',
  original_video_list: '原始录屏视频',
  effect_image_list: '异常结果图',
  effect_video_list: '异常结果视频',
  contact: '跟进联系方式',
  additional_information: '其他补充信息',
  keywords: '异常现象关键词',
};

const EVENT_TYPE_LABELS: Record<string, { label: string; color: string }> = {
  CREATED: { label: '提交工单', color: 'blue' },
  UPDATED: { label: '客户补充信息', color: 'orange' },
  CANCELLED: { label: '客户取消工单', color: 'red' },
  STATUS_CHANGED: { label: '状态变更', color: 'green' },
  STAFF_NOTE: { label: '坐席备注', color: 'gray' },
};

function formatDateTime(value?: string | null): string {
  if (!value) {
    return '-';
  }
  return value.replace('T', ' ').replace(/\.\d+$/, '');
}

function formatPayloadValue(value: unknown): string {
  if (value === null || value === undefined) {
    return '-';
  }
  if (Array.isArray(value)) {
    return value.join('，');
  }
  if (typeof value === 'object') {
    return JSON.stringify(value);
  }
  return String(value);
}

/**
 * 客服工单管理台：支持发票（7 场景）与 Bug 工单的筛选分页、详情核验、附件实时预览及受理结案。
 */
const TicketManagementPage: React.FC = () => {
  const [data, setData] = useState<WorkOrderPageData>({
    items: [],
    total: 0,
    page: 1,
    pageSize: 15,
    statusCounts: {},
  });
  const [loading, setLoading] = useState(true);
  const [failed, setFailed] = useState(false);

  const [domainFilter, setDomainFilter] = useState<WorkOrderDomain | undefined>(undefined);
  const [sceneFilter, setSceneFilter] = useState<string | undefined>(undefined);
  const [statusFilter, setStatusFilter] = useState<WorkOrderStatus | undefined>(undefined);
  const [searchInput, setSearchInput] = useState('');
  const [keyword, setKeyword] = useState('');
  const [page, setPage] = useState(1);
  const [pageSize, setPageSize] = useState(15);

  const [drawerOpen, setDrawerOpen] = useState(false);
  const [detailLoading, setDetailLoading] = useState(false);
  const [detail, setDetail] = useState<WorkOrderDetailData | null>(null);
  const [submitting, setSubmitting] = useState(false);

  const listReqIdRef = useRef(0);
  const detailReqIdRef = useRef(0);

  const [form] = Form.useForm<HandleFormValues>();
  const watchedAction = Form.useWatch('action', form);

  const loadList = useCallback(
    async (
      targetPage: number = page,
      targetPageSize: number = pageSize,
      targetDomain: WorkOrderDomain | undefined = domainFilter,
      targetScene: string | undefined = sceneFilter,
      targetStatus: WorkOrderStatus | undefined = statusFilter,
      targetKeyword: string = keyword,
    ) => {
      const reqId = ++listReqIdRef.current;
      setLoading(true);
      setFailed(false);
      try {
        const params: Record<string, string | number> = {
          page: targetPage,
          pageSize: targetPageSize,
        };
        if (targetDomain) params.domain = targetDomain;
        if (targetScene) params.sceneCode = targetScene;
        if (targetStatus) params.status = targetStatus;
        if (targetKeyword.trim()) params.keyword = targetKeyword.trim();

        const resp = await request<{ data: WorkOrderPageData }>('/api/admin/tickets', { params });
        if (reqId !== listReqIdRef.current) {
          return;
        }
        setData(
          resp.data ?? {
            items: [],
            total: 0,
            page: targetPage,
            pageSize: targetPageSize,
            statusCounts: {},
          },
        );
      } catch {
        if (reqId === listReqIdRef.current) {
          setFailed(true);
        }
      } finally {
        if (reqId === listReqIdRef.current) {
          setLoading(false);
        }
      }
    },
    [domainFilter, keyword, page, pageSize, sceneFilter, statusFilter],
  );

  useEffect(() => {
    void loadList();
  }, [loadList]);

  useEffect(() => {
    if (!drawerOpen || detailLoading || !detail) {
      return;
    }
    const defaultAction: HandleAction =
      detail.status === 'SUBMITTED'
        ? 'ACCEPT'
        : detail.status === 'PROCESSING'
          ? 'UPDATE_PROGRESS'
          : 'ADD_NOTE';
    form.setFieldsValue({
      action: defaultAction,
      progress: defaultAction === 'UPDATE_PROGRESS' ? detail.progress || '' : '',
      result: detail.result || '',
      note: '',
    });
  }, [detail, detailLoading, drawerOpen, form]);

  const handleActionChange = (nextAction: HandleAction) => {
    if (!detail) return;
    const currentProgress = form.getFieldValue('progress') as string | undefined;
    if (nextAction === 'UPDATE_PROGRESS') {
      if (!currentProgress) {
        form.setFieldValue('progress', detail.progress || '');
      }
    } else if (
      (nextAction === 'ACCEPT' || nextAction === 'COMPLETE' || nextAction === 'CLOSE') &&
      currentProgress === (detail.progress || '')
    ) {
      form.setFieldValue('progress', '');
    }
  };

  const closeDrawer = () => {
    detailReqIdRef.current += 1;
    setDrawerOpen(false);
    setDetailLoading(false);
    setDetail(null);
  };

  const openDetail = async (record: WorkOrderSummaryItem) => {
    const reqId = ++detailReqIdRef.current;
    setDetail(null);
    setDrawerOpen(true);
    setDetailLoading(true);
    try {
      const resp = await request<{ data: WorkOrderDetailData }>(
        `/api/admin/tickets/${record.workOrderId}`,
      );
      if (reqId !== detailReqIdRef.current) {
        return;
      }
      setDetail(resp.data);
      if (record.unreadCustomerUpdates > 0) {
        void loadList();
      }
    } catch {
      if (reqId === detailReqIdRef.current) {
        setDrawerOpen(false);
        setDetail(null);
      }
    } finally {
      if (reqId === detailReqIdRef.current) {
        setDetailLoading(false);
      }
    }
  };

  const handleSubmit = async () => {
    if (!detail) return;
    const submitReqId = ++detailReqIdRef.current;
    try {
      const values = await form.validateFields();
      setSubmitting(true);
      const resp = await request<{ data: WorkOrderDetailData }>(
        `/api/admin/tickets/${detail.workOrderId}/handle`,
        {
          method: 'POST',
          data: values,
        },
      );
      // 提交期间若已关闭抽屉或切换其他工单，忽略迟到的详情覆盖
      if (submitReqId === detailReqIdRef.current) {
        setDetail(resp.data);
      }
      message.success('工单处理已保存');
      void loadList();
    } catch (err: unknown) {
      if (err && typeof err === 'object' && 'errorFields' in err) {
        return;
      }
      // 业务/网络错误已由全局 requestErrorConfig 统一提示，避免重复弹窗
    } finally {
      setSubmitting(false);
    }
  };

  const columns: ColumnsType<WorkOrderSummaryItem> = [
    {
      title: '工单 ID / 编号',
      key: 'id',
      width: 190,
      render: (_, record) => (
        <Space orientation="vertical" size={0}>
          <Typography.Text strong>#{record.workOrderId}</Typography.Text>
          <Typography.Text type="secondary" copyable>
            {record.ticketNo}
          </Typography.Text>
        </Space>
      ),
    },
    {
      title: '工单场景',
      key: 'scene',
      width: 210,
      render: (_, record) => (
        <Space orientation="vertical" size={2}>
          <Space size="small">
            <Tag color={record.domain === 'INVOICE' ? 'blue' : 'purple'}>
              {record.domain === 'INVOICE' ? '发票' : 'Bug'}
            </Tag>
            <Typography.Text strong>{record.sceneName}</Typography.Text>
          </Space>
          <Typography.Text type="secondary">{record.sceneCode}</Typography.Text>
        </Space>
      ),
    },
    {
      title: '摘要 / 模块',
      key: 'summary',
      render: (_, record) => (
        <Space orientation="vertical" size={2}>
          <Space size="small">
            <Typography.Text>{record.titleSummary || '-'}</Typography.Text>
            {record.unreadCustomerUpdates > 0 ? (
              <Badge count={`新补充 ${record.unreadCustomerUpdates}`} />
            ) : null}
          </Space>
          {record.moduleName ? (
            <Typography.Text type="secondary">模块：{record.moduleName}</Typography.Text>
          ) : null}
        </Space>
      ),
    },
    {
      title: '状态',
      dataIndex: 'status',
      width: 110,
      render: (status: WorkOrderStatus, record) => {
        const meta = STATUS_META[status] ?? { label: record.statusName || status, color: 'default' };
        return <Tag color={meta.color}>{meta.label}</Tag>;
      },
    },
    {
      title: '最新进度',
      dataIndex: 'progress',
      ellipsis: true,
      width: 200,
      render: (text: string) => text || '-',
    },
    {
      title: '提交 / 更新时间',
      key: 'time',
      width: 175,
      render: (_, record) => (
        <Space orientation="vertical" size={0}>
          <Typography.Text>{formatDateTime(record.createdAt)}</Typography.Text>
          <Typography.Text type="secondary">{formatDateTime(record.updatedAt)}</Typography.Text>
        </Space>
      ),
    },
    {
      title: '操作',
      key: 'action',
      width: 100,
      fixed: 'right',
      render: (_, record) => (
        <Button type="link" onClick={() => void openDetail(record)}>
          查看处理
        </Button>
      ),
    },
  ];

  const isTerminal = detail?.status === 'CANCELLED' || detail?.status === 'CLOSED';
  const imageAttachments = (detail?.attachments ?? []).filter((item) =>
    item.mime?.toLowerCase().startsWith('image/'),
  );
  const videoAttachments = (detail?.attachments ?? []).filter((item) =>
    item.mime?.toLowerCase().startsWith('video/'),
  );

  return (
    <PageContainer title="工单管理" subTitle="发票工单（7 场景）与 Bug 工单统一处理台">
      <Flex vertical gap="middle">
        <Row gutter={16}>
          {(['SUBMITTED', 'PROCESSING', 'COMPLETED', 'CLOSED', 'CANCELLED'] as WorkOrderStatus[]).map(
            (st) => {
              const meta = STATUS_META[st];
              const active = statusFilter === st;
              return (
                <Col xs={12} sm={8} md={4} key={st}>
                  <Card
                    size="small"
                    hoverable
                    onClick={() => {
                      const next = active ? undefined : st;
                      setStatusFilter(next);
                      setPage(1);
                    }}
                  >
                    <Statistic
                      title={
                        <Space size="small">
                          <Tag color={meta.color}>{meta.label}</Tag>
                          {active ? <Typography.Text type="secondary">(已选)</Typography.Text> : null}
                        </Space>
                      }
                      value={data.statusCounts?.[st] ?? 0}
                    />
                  </Card>
                </Col>
              );
            },
          )}
        </Row>

        <Card>
          <Flex wrap="wrap" gap="small" justify="space-between" align="center">
            <Space wrap>
              <Select
                allowClear
                placeholder="工单域"
                options={DOMAIN_OPTIONS}
                value={domainFilter}
                onChange={(val) => {
                  setDomainFilter(val);
                  if (
                    val &&
                    sceneFilter &&
                    ((val === 'INVOICE' && !sceneFilter.startsWith('invoice.')) ||
                      (val === 'BUG' && !sceneFilter.startsWith('bug.')))
                  ) {
                    setSceneFilter(undefined);
                  }
                  setPage(1);
                }}
              />
              <Select
                allowClear
                placeholder="按场景精确筛选"
                options={
                  domainFilter === 'INVOICE'
                    ? SCENE_OPTIONS.filter((opt) => opt.value.startsWith('invoice.'))
                    : domainFilter === 'BUG'
                      ? SCENE_OPTIONS.filter((opt) => opt.value.startsWith('bug.'))
                      : SCENE_OPTIONS
                }
                value={sceneFilter}
                onChange={(val) => {
                  setSceneFilter(val);
                  setPage(1);
                }}
              />
              <Select
                allowClear
                placeholder="工单状态"
                options={Object.entries(STATUS_META).map(([value, meta]) => ({
                  value,
                  label: meta.label,
                }))}
                value={statusFilter}
                onChange={(val) => {
                  setStatusFilter(val);
                  setPage(1);
                }}
              />
              <Input.Search
                allowClear
                placeholder="搜索工单 ID / 编号 / 客户 / 摘要"
                value={searchInput}
                onChange={(e) => {
                  const next = e.target.value;
                  setSearchInput(next);
                  if (!next.trim() && keyword) {
                    setKeyword('');
                    setPage(1);
                  }
                }}
                onSearch={(val) => {
                  setKeyword(val);
                  setPage(1);
                }}
              />
            </Space>
            <Button onClick={() => void loadList()}>刷新</Button>
          </Flex>
        </Card>

        {failed ? (
          <Alert
            type="error"
            showIcon
            message="工单列表加载失败"
            action={
              <Button size="small" onClick={() => void loadList()}>
                重试
              </Button>
            }
          />
        ) : null}

        <Card>
          <Table<WorkOrderSummaryItem>
            rowKey="workOrderId"
            loading={loading}
            columns={columns}
            dataSource={data.items}
            scroll={{ x: 1080 }}
            pagination={{
              current: page,
              pageSize,
              total: data.total,
              showSizeChanger: true,
              pageSizeOptions: [15, 30, 50, 100],
              showTotal: (total) => `共 ${total} 条工单`,
              onChange: (nextPage, nextPageSize) => {
                if (nextPageSize !== pageSize) {
                  setPageSize(nextPageSize);
                  setPage(1);
                } else {
                  setPage(nextPage);
                }
              },
            }}
          />
        </Card>
      </Flex>

      <Drawer
        title={detail ? `工单详情 #${detail.workOrderId}（${detail.sceneName}）` : '工单详情'}
        width={760}
        open={drawerOpen}
        onClose={closeDrawer}
        destroyOnHidden
      >
        {detailLoading || !detail ? (
          <Card loading={detailLoading} variant="borderless">
            <Empty description="正在加载工单详情" />
          </Card>
        ) : (
          <Flex vertical gap="middle">
            <Descriptions bordered size="small" column={2}>
              <Descriptions.Item label="工单 ID">#{detail.workOrderId}</Descriptions.Item>
              <Descriptions.Item label="工单编号">{detail.ticketNo}</Descriptions.Item>
              <Descriptions.Item label="业务场景">
                <Space size="small">
                  <Tag color={detail.domain === 'INVOICE' ? 'blue' : 'purple'}>
                    {detail.domain === 'INVOICE' ? '发票' : 'Bug'}
                  </Tag>
                  <Typography.Text>{detail.sceneName}</Typography.Text>
                  <Typography.Text type="secondary">({detail.sceneCode})</Typography.Text>
                </Space>
              </Descriptions.Item>
              <Descriptions.Item label="当前状态">
                <Tag color={STATUS_META[detail.status]?.color ?? 'default'}>
                  {STATUS_META[detail.status]?.label ?? detail.statusName}
                </Tag>
              </Descriptions.Item>
              <Descriptions.Item label="客户 ID">{detail.customerId}</Descriptions.Item>
              <Descriptions.Item label="受理坐席">{detail.assignedStaffId || '-'}</Descriptions.Item>
              <Descriptions.Item label="创建时间">{formatDateTime(detail.createdAt)}</Descriptions.Item>
              <Descriptions.Item label="更新时间">{formatDateTime(detail.updatedAt)}</Descriptions.Item>
              <Descriptions.Item label="完成/结束时间" span={2}>
                {formatDateTime(detail.finishedAt)}
              </Descriptions.Item>
              <Descriptions.Item label="最新进度" span={2}>
                {detail.progress || '-'}
              </Descriptions.Item>
              <Descriptions.Item label="处理结果" span={2}>
                {detail.result || '-'}
              </Descriptions.Item>
            </Descriptions>

            <Divider titlePlacement="start">业务表单信息</Divider>
            <Descriptions bordered size="small" column={1}>
              {Object.entries(detail.payload ?? {}).map(([key, value]) => (
                <Descriptions.Item key={key} label={PAYLOAD_FIELD_LABELS[key] ?? key}>
                  {formatPayloadValue(value)}
                </Descriptions.Item>
              ))}
            </Descriptions>

            {detail.attachments.length > 0 ? (
              <>
                <Divider titlePlacement="start">关联附件（按需实时签名预览）</Divider>
                {imageAttachments.length > 0 ? (
                  <Image.PreviewGroup>
                    <Space wrap>
                      {imageAttachments.map((att) =>
                        att.previewUrl ? (
                          <Image
                            key={att.attachmentId}
                            width={120}
                            src={att.previewUrl}
                            alt={att.name}
                          />
                        ) : (
                          <Tag key={att.attachmentId}>{att.name || att.attachmentId}</Tag>
                        ),
                      )}
                    </Space>
                  </Image.PreviewGroup>
                ) : null}
                {videoAttachments.length > 0 ? (
                  <List
                    size="small"
                    bordered
                    dataSource={videoAttachments}
                    renderItem={(att) => (
                      <List.Item
                        actions={
                          att.previewUrl
                            ? [
                                <Typography.Link
                                  key="open"
                                  href={att.previewUrl}
                                  target="_blank"
                                  rel="noreferrer"
                                >
                                  打开视频
                                </Typography.Link>,
                              ]
                            : undefined
                        }
                      >
                        <List.Item.Meta title={att.name} description={att.mime} />
                      </List.Item>
                    )}
                  />
                ) : null}
              </>
            ) : null}

            <Divider titlePlacement="start">坐席处理操作</Divider>
            {isTerminal ? (
              <Alert
                type="info"
                showIcon
                message={`该工单当前为「${STATUS_META[detail.status]?.label ?? detail.statusName}」，仅支持追加内部备注，不可重新打开。`}
              />
            ) : null}
            <Form<HandleFormValues> form={form} layout="vertical" onFinish={handleSubmit}>
              <Form.Item name="action" label="处理动作" rules={[{ required: true }]}>
                <Radio.Group
                  optionType="button"
                  buttonStyle="solid"
                  onChange={(e) => handleActionChange(e.target.value as HandleAction)}
                >
                  <Radio.Button value="ACCEPT" disabled={detail.status !== 'SUBMITTED'}>
                    受理
                  </Radio.Button>
                  <Radio.Button
                    value="UPDATE_PROGRESS"
                    disabled={detail.status !== 'SUBMITTED' && detail.status !== 'PROCESSING'}
                  >
                    更新进度
                  </Radio.Button>
                  <Radio.Button
                    value="COMPLETE"
                    disabled={detail.status !== 'SUBMITTED' && detail.status !== 'PROCESSING'}
                  >
                    处理完成
                  </Radio.Button>
                  <Radio.Button value="CLOSE" disabled={isTerminal}>
                    结案关闭
                  </Radio.Button>
                  <Radio.Button value="ADD_NOTE">追加备注</Radio.Button>
                </Radio.Group>
              </Form.Item>

              {watchedAction && watchedAction !== 'ADD_NOTE' ? (
                <Form.Item
                  name="progress"
                  label="对外处理进度说明"
                  rules={
                    watchedAction === 'UPDATE_PROGRESS'
                      ? [{ required: true, message: '请填写最新处理进度说明' }]
                      : undefined
                  }
                >
                  <Input.TextArea rows={2} maxLength={512} placeholder="将展示给客户查询进度时查看" />
                </Form.Item>
              ) : null}

              {watchedAction === 'COMPLETE' || watchedAction === 'CLOSE' ? (
                <Form.Item
                  name="result"
                  label="处理结果 / 结案说明"
                  rules={
                    watchedAction === 'COMPLETE'
                      ? [{ required: true, message: '请填写处理结果说明' }]
                      : undefined
                  }
                >
                  <Input.TextArea rows={3} maxLength={1000} placeholder="请填写明确的处理结果说明" />
                </Form.Item>
              ) : null}

              <Form.Item
                name="note"
                label="内部处理备注"
                rules={
                  watchedAction === 'ADD_NOTE'
                    ? [{ required: true, message: '请填写备注内容' }]
                    : undefined
                }
              >
                <Input.TextArea rows={2} maxLength={1000} placeholder="记录处理经过（写入工单变更流水）" />
              </Form.Item>

              <Form.Item>
                <Button type="primary" htmlType="submit" loading={submitting}>
                  提交处理
                </Button>
              </Form.Item>
            </Form>

            <Divider titlePlacement="start">变更与消息关联流水</Divider>
            {detail.events.length === 0 ? (
              <Empty description="暂无变更记录" />
            ) : (
              <Timeline
                items={detail.events.map((ev) => {
                  const meta = EVENT_TYPE_LABELS[ev.eventType] ?? {
                    label: ev.eventType,
                    color: 'gray',
                  };
                  return {
                    color: meta.color,
                    children: (
                      <Space orientation="vertical" size={2}>
                        <Space size="small">
                          <Tag>{meta.label}</Tag>
                          <Typography.Text type="secondary">
                            {ev.actorType} ({ev.actorId})
                          </Typography.Text>
                          <Typography.Text type="secondary">
                            {formatDateTime(ev.createdAt)}
                          </Typography.Text>
                        </Space>
                        {ev.note ? <Typography.Text>{ev.note}</Typography.Text> : null}
                        {ev.sourceMessageId ? (
                          <Typography.Text type="secondary">
                            关联客户消息：{ev.sourceMessageId}
                          </Typography.Text>
                        ) : null}
                      </Space>
                    ),
                  };
                })}
              />
            )}
          </Flex>
        )}
      </Drawer>
    </PageContainer>
  );
};

export default TicketManagementPage;
