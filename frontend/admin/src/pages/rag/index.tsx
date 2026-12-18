import { LoadingOutlined } from '@ant-design/icons';
import { PageContainer } from '@ant-design/pro-components';
import XMarkdown from '@ant-design/x-markdown';
import {
  Alert,
  Button,
  Card,
  Descriptions,
  Empty,
  Flex,
  Input,
  Modal,
  message,
  Progress,
  Space,
  Spin,
  Steps,
  Table,
  Tabs,
  Tag,
  Tooltip,
  Typography,
} from 'antd';
import { useCallback, useEffect, useRef, useState } from 'react';
import {
  getDocument,
  getRefreshStatus,
  type KnowledgeDocument,
  type KnowledgeItem,
  type KnowledgePage,
  type KnowledgeRefresh,
  listDocuments,
  saveDocument,
  startDocumentRefresh,
  startRefresh,
} from './api';

const PHASES: Record<KnowledgeRefresh['phase'], string> = {
  IDLE: '尚未同步',
  QUEUED: '等待同步',
  SYNCING: '同步云端文档',
  INDEXING: '重建索引',
  SUCCEEDED: '已发布',
  FAILED: '同步失败',
};
const PHASE_PROGRESS: Record<
  KnowledgeRefresh['phase'],
  { min: number; max: number }
> = {
  IDLE: { min: 0, max: 0 },
  QUEUED: { min: 8, max: 15 },
  SYNCING: { min: 20, max: 45 },
  INDEXING: { min: 55, max: 92 },
  SUCCEEDED: { min: 100, max: 100 },
  FAILED: { min: 0, max: 0 },
};
const isRunning = (phase?: string) =>
  ['QUEUED', 'SYNCING', 'INDEXING'].includes(phase ?? '');
const fileName = (key: string) => key.split('/').at(-1) ?? key;

/** 保存后单篇发布，列表可重试；全量重建独立展示并通过分阶段弹窗反馈进度。 */
export default function RagManagementPage() {
  const [page, setPage] = useState<KnowledgePage>({
    items: [],
    nextMarker: null,
  });
  const [markers, setMarkers] = useState<(string | undefined)[]>([undefined]);
  const [pageIndex, setPageIndex] = useState(0);
  const [loading, setLoading] = useState(true);
  const [failed, setFailed] = useState(false);
  const [failedPage, setFailedPage] = useState<{
    index: number;
    cursor?: string;
    query?: string;
  }>({ index: 0 });
  const [keyword, setKeyword] = useState('');
  const [activeKeyword, setActiveKeyword] = useState('');
  const [opening, setOpening] = useState<string | null>(null);
  const [document, setDocument] = useState<KnowledgeDocument | null>(null);
  const [editing, setEditing] = useState(false);
  const [draft, setDraft] = useState('');
  const [tab, setTab] = useState('preview');
  const [saving, setSaving] = useState(false);
  const [pendingKey, setPendingKey] = useState<string | null>(null);
  const [refresh, setRefresh] = useState<KnowledgeRefresh | null>(null);
  const [statusFailed, setStatusFailed] = useState(false);
  const [submitting, setSubmitting] = useState(false);
  const [rebuildOpen, setRebuildOpen] = useState(false);
  const [rebuildMode, setRebuildMode] = useState<'confirm' | 'progress'>(
    'confirm',
  );
  const [rebuildProgress, setRebuildProgress] = useState(0);
  const [rebuildSubmitError, setRebuildSubmitError] = useState<string | null>(
    null,
  );
  const refreshWasRunning = useRef(false);
  const reloadCurrentPageRef = useRef<() => void>(() => {});
  const loadSeqRef = useRef(0);
  const openSeqRef = useRef(0);
  const statusSeqRef = useRef(0);
  const running = isRunning(refresh?.phase);
  const fullRefresh = refresh && !refresh.documentKey ? refresh : null;
  const fullRunning = isRunning(fullRefresh?.phase);
  const dirty = editing && document !== null && draft !== document.content;
  const [modal, modalContext] = Modal.useModal();

  const load = async (
    index: number,
    cursor?: string,
    query = activeKeyword,
  ) => {
    const seq = ++loadSeqRef.current;
    const normalized = query.trim();
    setLoading(true);
    setFailed(false);
    try {
      const next = normalized
        ? await listDocuments(cursor, normalized)
        : await listDocuments(cursor);
      if (seq !== loadSeqRef.current) return;
      setPage(next);
      setPageIndex(index);
      setMarkers((current) => [...current.slice(0, index), cursor]);
      setActiveKeyword(normalized);
    } catch {
      if (seq !== loadSeqRef.current) return;
      setFailed(true);
      setFailedPage({ index, cursor, query: normalized });
    } finally {
      if (seq === loadSeqRef.current) {
        setLoading(false);
      }
    }
  };
  reloadCurrentPageRef.current = () => {
    void load(pageIndex, markers[pageIndex]);
  };

  const loadStatus = useCallback(async () => {
    const seq = ++statusSeqRef.current;
    try {
      const next = await getRefreshStatus();
      if (seq !== statusSeqRef.current) return;
      setRefresh(next);
      setStatusFailed(false);
      if (next.phase === 'SUCCEEDED' && refreshWasRunning.current) {
        setPendingKey((current) =>
          !next.documentKey || current === next.documentKey ? null : current,
        );
        if (!next.documentKey) {
          reloadCurrentPageRef.current();
        }
      }
      refreshWasRunning.current = isRunning(next.phase);
    } catch {
      if (seq === statusSeqRef.current) {
        setStatusFailed(true);
      }
    }
  }, []);

  useEffect(() => {
    void load(0);
    void loadStatus();
  }, [loadStatus]);
  useEffect(() => {
    if (!running || statusFailed) return;
    const interval = rebuildOpen && rebuildMode === 'progress' ? 1500 : 3000;
    const timer = window.setInterval(() => void loadStatus(), interval);
    return () => window.clearInterval(timer);
  }, [running, statusFailed, rebuildOpen, rebuildMode, loadStatus]);

  const activeFullPhase: KnowledgeRefresh['phase'] = rebuildSubmitError
    ? 'FAILED'
    : submitting
      ? 'QUEUED'
      : (fullRefresh?.phase ?? 'QUEUED');
  const failedAtIndexing =
    !rebuildSubmitError &&
    activeFullPhase === 'FAILED' &&
    ((fullRefresh?.documents ?? 0) > 0 ||
      (fullRefresh?.message ?? '').includes('索引'));

  useEffect(() => {
    if (!rebuildOpen || rebuildMode !== 'progress') return;
    if (activeFullPhase === 'SUCCEEDED') {
      setRebuildProgress(100);
      return;
    }
    if (activeFullPhase === 'FAILED') {
      setRebuildProgress((current) =>
        Math.max(current, failedAtIndexing ? 55 : 15),
      );
      return;
    }
    const bounds = PHASE_PROGRESS[activeFullPhase];
    if (!bounds || bounds.max <= 0) return;
    setRebuildProgress((current) => Math.max(current, bounds.min));
    const timer = window.setInterval(() => {
      setRebuildProgress((current) =>
        current < bounds.max ? Math.min(bounds.max, current + 2) : current,
      );
    }, 800);
    return () => window.clearInterval(timer);
  }, [rebuildOpen, rebuildMode, activeFullPhase, failedAtIndexing]);
  useEffect(() => {
    if (!dirty) return;
    const preventLoss = (event: BeforeUnloadEvent) => {
      event.preventDefault();
      event.returnValue = '';
    };
    window.addEventListener('beforeunload', preventLoss);
    return () => window.removeEventListener('beforeunload', preventLoss);
  }, [dirty]);

  const open = async (item: KnowledgeItem, edit: boolean) => {
    const seq = ++openSeqRef.current;
    setOpening(item.key);
    try {
      const next = await getDocument(item.key);
      if (seq !== openSeqRef.current) return;
      setDocument(next);
      setDraft(next.content);
      setEditing(edit && next.editable);
      setTab(edit && next.editable ? 'markdown' : 'preview');
    } catch {
      // 请求层展示错误；不打开一个没有内容的编辑器。
    } finally {
      if (seq === openSeqRef.current) {
        setOpening(null);
      }
    }
  };
  const close = () => {
    if (saving) return;
    if (dirty) {
      modal.confirm({
        title: '放弃尚未保存的正文？',
        content: '关闭后，这次编辑内容不会同步到七牛。',
        okText: '放弃编辑',
        cancelText: '继续编辑',
        onOk: () => {
          openSeqRef.current += 1;
          setDocument(null);
        },
      });
    } else {
      openSeqRef.current += 1;
      setDocument(null);
    }
  };
  const save = async () => {
    if (!document || !dirty || !draft.trim()) return;
    setSaving(true);
    try {
      const next = await saveDocument(document, draft);
      setDocument(next);
      setDraft(next.content);
      setEditing(false);
      setPendingKey(next.key);
      setPage((current) => ({
        ...current,
        items: current.items.map((item) =>
          item.key === next.key
            ? { key: next.key, size: next.size, etag: next.etag }
            : item,
        ),
      }));
      message.success('已保存到七牛云，正在同步当前文档');
      await synchronize(next.key);
    } catch {
      // 保存失败或版本冲突时保留草稿、原 ETag 和编辑窗口，便于复制、比对和重试。
    } finally {
      setSaving(false);
    }
  };
  const synchronize = async (key?: string) => {
    const seq = ++statusSeqRef.current;
    setSubmitting(true);
    try {
      const next = await (key ? startDocumentRefresh(key) : startRefresh());
      if (seq !== statusSeqRef.current) return true;
      setRefresh(next);
      setStatusFailed(false);
      refreshWasRunning.current = isRunning(next.phase);
      if (next.phase === 'SUCCEEDED') {
        setPendingKey((current) => (!key || current === key ? null : current));
        if (!key) {
          reloadCurrentPageRef.current();
        }
      }
      return true;
    } catch (error) {
      // 未提交成功时继续保留上一次状态和待发布提示。
      if (!key) {
        setRebuildSubmitError(
          error instanceof Error && error.message
            ? error.message
            : '全量同步任务提交失败，请重试',
        );
      }
      return false;
    } finally {
      setSubmitting(false);
    }
  };

  const openRebuildModal = () => {
    setRebuildSubmitError(null);
    if (fullRunning) {
      setRebuildMode('progress');
      setRebuildProgress((current) =>
        Math.max(current, PHASE_PROGRESS[fullRefresh?.phase ?? 'QUEUED'].min),
      );
    } else {
      setRebuildMode('confirm');
      setRebuildProgress(0);
    }
    setRebuildOpen(true);
  };

  const startFullRebuild = async () => {
    setRebuildSubmitError(null);
    setRebuildMode('progress');
    setRebuildProgress(PHASE_PROGRESS.QUEUED.min);
    await synchronize();
  };

  const fullSyncActive =
    rebuildMode === 'progress' &&
    !rebuildSubmitError &&
    (submitting || fullRunning);
  const fullSyncCurrentStep =
    activeFullPhase === 'SUCCEEDED'
      ? 3
      : activeFullPhase === 'INDEXING' || failedAtIndexing
        ? 1
        : 0;
  const fullSyncStepStatus: 'process' | 'finish' | 'error' =
    activeFullPhase === 'SUCCEEDED'
      ? 'finish'
      : activeFullPhase === 'FAILED'
        ? 'error'
        : 'process';
  const fullSyncHeadline =
    activeFullPhase === 'SYNCING'
      ? '阶段 1/3：正在从七牛云同步全量文档…'
      : activeFullPhase === 'INDEXING'
        ? '阶段 2/3：正在执行 RAG 切分编码并写入索引…'
        : '正在提交并准备全量同步任务…';
  const fullSyncStepItems = [
    {
      title: '七牛文档同步',
      icon:
        fullSyncActive && fullSyncCurrentStep === 0 ? (
          <LoadingOutlined />
        ) : undefined,
      content:
        rebuildMode === 'confirm'
          ? '从七牛云全量拉取并校验知识文档'
          : activeFullPhase === 'QUEUED' || submitting
            ? '正在排队并获取知识库写锁，准备拉取七牛文档…'
            : activeFullPhase === 'SYNCING'
              ? '正在从七牛云拉取并校验全部知识文档…'
              : activeFullPhase === 'FAILED' && !failedAtIndexing
                ? '七牛文档同步阶段失败，原检索快照已保留'
                : `已完成七牛文档同步${fullRefresh?.documents ? `（共 ${fullRefresh.documents} 篇）` : ''}`,
    },
    {
      title: 'RAG 切分编码入库',
      icon:
        fullSyncActive && fullSyncCurrentStep === 1 ? (
          <LoadingOutlined />
        ) : undefined,
      content:
        rebuildMode === 'confirm'
          ? '对文档进行分块、向量编码并重建检索索引'
          : activeFullPhase === 'INDEXING'
            ? `正在对${fullRefresh?.documents ? ` ${fullRefresh.documents} 篇` : '全部'}文档进行分块、向量编码并写入检索索引…`
            : activeFullPhase === 'SUCCEEDED'
              ? `已完成 RAG 编码入库${fullRefresh?.chunks ? `（共 ${fullRefresh.chunks} 个检索切片）` : ''}`
              : failedAtIndexing
                ? '文档已同步，但 RAG 索引重建失败，原检索快照已保留'
                : '等待七牛文档同步完成后开始切分与向量编码',
    },
    {
      title: '索引发布生效',
      content:
        rebuildMode === 'confirm'
          ? '切换最新检索快照并刷新文档列表'
          : activeFullPhase === 'SUCCEEDED'
            ? '全量检索快照已切换生效，客服检索已更新'
            : '等待索引重建完成后切换线上检索快照',
    },
  ];

  return (
    <PageContainer title="RAG 管理" subTitle="编辑后仅同步当前文档">
      {modalContext}
      <Card
        size="small"
        title={
          <Space wrap size="small">
            <span>知识文档</span>
            {pendingKey && !running ? (
              <Tag color="warning">有文档待同步</Tag>
            ) : null}
            {refresh && refresh.phase !== 'IDLE' ? (
              <Tooltip
                title={
                  <>
                    {refresh.documentKey
                      ? `${fileName(refresh.documentKey)}：`
                      : '全量任务：'}
                    {refresh.message}
                    {refresh.documents
                      ? `（${refresh.documents} 篇 · ${refresh.chunks} 切片）`
                      : ''}
                  </>
                }
              >
                <Tag
                  color={
                    refresh.phase === 'FAILED'
                      ? 'error'
                      : refresh.phase === 'SUCCEEDED'
                        ? 'success'
                        : 'processing'
                  }
                >
                  {PHASES[refresh.phase]}
                </Tag>
              </Tooltip>
            ) : null}
            {statusFailed ? (
              <Button
                size="small"
                type="link"
                danger
                onClick={() => void loadStatus()}
              >
                状态读取失败，重试
              </Button>
            ) : null}
          </Space>
        }
        extra={
          <Space wrap>
            <Button
              size="small"
              onClick={() => void load(pageIndex, markers[pageIndex])}
              disabled={loading}
            >
              刷新列表
            </Button>
            <Button
              size="small"
              type={fullRunning ? 'primary' : 'default'}
              loading={fullRunning || (submitting && rebuildOpen)}
              disabled={
                fullRunning
                  ? false
                  : !refresh?.available || running || submitting || statusFailed
              }
              onClick={openRebuildModal}
            >
              {fullRunning ? '全量同步中，查看进度' : '全量同步并重建索引'}
            </Button>
          </Space>
        }
      >
        <Input.Search
          aria-label="搜索全部文档"
          placeholder="搜索全部文档文件名、产品、文档 ID 或路径（支持空格多词，回车搜索）"
          allowClear
          enterButton="搜索"
          loading={loading && Boolean(keyword.trim() || activeKeyword)}
          value={keyword}
          onChange={(event) => {
            const next = event.target.value;
            setKeyword(next);
            if (!next.trim() && activeKeyword) {
              void load(0, undefined, '');
            }
          }}
          onSearch={(value) => {
            const next = value.trim();
            setKeyword(value);
            void load(0, undefined, next);
          }}
        />
        {failed ? (
          <Alert
            type="error"
            title="云端文档列表读取失败"
            action={
              <Button
                onClick={() =>
                  void load(
                    failedPage.index,
                    failedPage.cursor,
                    failedPage.query ?? '',
                  )
                }
              >
                重试
              </Button>
            }
          />
        ) : null}
        <Table<KnowledgeItem>
          size="middle"
          rowKey="key"
          loading={loading}
          dataSource={page.items}
          pagination={false}
          scroll={{ x: 900 }}
          locale={{
            emptyText: (
              <Empty
                description={
                  activeKeyword
                    ? `未在全部云端文档中找到与“${activeKeyword}”匹配的文档`
                    : '本页没有中文 Markdown 文档，可继续翻页'
                }
              />
            ),
          }}
          columns={[
            {
              title: '文档',
              dataIndex: 'key',
              render: (key: string) => (
                <Space orientation="vertical" size={0}>
                  <Typography.Text>{fileName(key)}</Typography.Text>
                  <Typography.Text type="secondary" copyable>
                    {key}
                  </Typography.Text>
                </Space>
              ),
            },
            {
              title: '大小',
              dataIndex: 'size',
              width: 100,
              render: (size: number) => `${(size / 1024).toFixed(1)} KiB`,
            },
            {
              title: '操作',
              key: 'actions',
              width: 250,
              render: (_, row) => (
                <Space>
                  {refresh?.documentKey === row.key ? (
                    <Tooltip title={refresh.message}>
                      <Tag
                        color={
                          refresh.phase === 'FAILED'
                            ? 'error'
                            : refresh.phase === 'SUCCEEDED'
                              ? 'success'
                              : 'processing'
                        }
                      >
                        {PHASES[refresh.phase]}
                      </Tag>
                    </Tooltip>
                  ) : null}
                  <Button
                    type="link"
                    disabled={opening !== null}
                    loading={opening === row.key}
                    onClick={() => void open(row, false)}
                  >
                    查看
                  </Button>
                  <Button
                    type="link"
                    disabled={opening !== null || running}
                    onClick={() => void open(row, true)}
                  >
                    编辑
                  </Button>
                  <Button
                    type="link"
                    disabled={
                      running ||
                      submitting ||
                      !refresh?.available ||
                      statusFailed
                    }
                    onClick={() => void synchronize(row.key)}
                  >
                    同步
                  </Button>
                </Space>
              ),
            },
          ]}
        />
        <Space wrap>
          <Button
            disabled={loading || pageIndex === 0}
            onClick={() => void load(pageIndex - 1, markers[pageIndex - 1])}
          >
            上一页
          </Button>
          <Typography.Text>
            {activeKeyword ? `搜索“${activeKeyword}” · ` : ''}第 {pageIndex + 1}{' '}
            页 · 本页 {page.items.length} 篇文档
          </Typography.Text>
          <Button
            disabled={loading || !page.nextMarker}
            onClick={() =>
              void load(pageIndex + 1, page.nextMarker ?? undefined)
            }
          >
            下一页
          </Button>
          <Typography.Text type="secondary">
            {activeKeyword
              ? '已跨全部云端中文文档匹配，每页最多展示 100 篇。'
              : '每页最多枚举 100 个云端对象，附件及历史备份自动跳过。'}
          </Typography.Text>
        </Space>
      </Card>
      <Modal
        title="全量同步并重建索引"
        open={rebuildOpen}
        width={560}
        onCancel={() => {
          if (!submitting) setRebuildOpen(false);
        }}
        mask={{ closable: !fullSyncActive }}
        keyboard={!submitting}
        closable={!submitting}
        footer={
          rebuildMode === 'confirm' ? (
            <Space>
              <Button onClick={() => setRebuildOpen(false)}>取消</Button>
              <Button
                type="primary"
                onClick={() => void startFullRebuild()}
                disabled={
                  !refresh?.available || running || submitting || statusFailed
                }
              >
                开始全量同步
              </Button>
            </Space>
          ) : fullSyncActive ? (
            <Button disabled={submitting} onClick={() => setRebuildOpen(false)}>
              后台运行
            </Button>
          ) : activeFullPhase === 'SUCCEEDED' ? (
            <Button type="primary" onClick={() => setRebuildOpen(false)}>
              完成
            </Button>
          ) : (
            <Space>
              <Button onClick={() => setRebuildOpen(false)}>关闭</Button>
              <Button
                type="primary"
                onClick={() => void startFullRebuild()}
                disabled={!refresh?.available || running || submitting}
              >
                重新同步
              </Button>
            </Space>
          )
        }
      >
        <Flex vertical gap="middle">
          {rebuildMode === 'confirm' ? (
            <Alert
              type="info"
              showIcon
              title="日常编辑会自动单篇同步，此操作用于初始化或整库重建，可能需要数分钟。"
              description="同步期间线上检索继续使用原快照，全部完成后自动切换生效。"
            />
          ) : null}
          {rebuildMode === 'progress' ? (
            <>
              {fullSyncActive ? (
                <Space align="center">
                  <Spin size="small" />
                  <Typography.Text strong>{fullSyncHeadline}</Typography.Text>
                </Space>
              ) : null}
              {activeFullPhase === 'SUCCEEDED' ? (
                <Alert
                  type="success"
                  showIcon
                  title="全量同步并重建索引已完成"
                  description={
                    fullRefresh?.documents
                      ? `已同步 ${fullRefresh.documents} 篇文档，生成 ${fullRefresh.chunks} 个检索切片，客服检索已生效。`
                      : fullRefresh?.message || '全量同步发布完成。'
                  }
                />
              ) : null}
              {activeFullPhase === 'FAILED' ? (
                <Alert
                  type="error"
                  showIcon
                  title="全量同步未完成"
                  description={
                    rebuildSubmitError ||
                    fullRefresh?.message ||
                    '全量同步失败，原检索快照已保留，请稍后重试。'
                  }
                />
              ) : null}
              {statusFailed && fullSyncActive ? (
                <Alert
                  type="warning"
                  showIcon
                  title="进度读取暂时失败"
                  description="后台任务可能仍在执行，请点击重试继续获取最新阶段。"
                  action={
                    <Button size="small" onClick={() => void loadStatus()}>
                      重试
                    </Button>
                  }
                />
              ) : null}
              <Progress
                percent={rebuildProgress}
                status={
                  activeFullPhase === 'SUCCEEDED'
                    ? 'success'
                    : activeFullPhase === 'FAILED'
                      ? 'exception'
                      : 'active'
                }
              />
              {fullSyncActive && fullRefresh?.message ? (
                <Typography.Text type="secondary">
                  当前状态：{fullRefresh.message}
                  {fullRefresh.documents
                    ? `（已同步 ${fullRefresh.documents} 篇文档）`
                    : ''}
                </Typography.Text>
              ) : null}
            </>
          ) : null}
          <Steps
            orientation="vertical"
            size="small"
            current={rebuildMode === 'confirm' ? -1 : fullSyncCurrentStep}
            status={rebuildMode === 'confirm' ? 'wait' : fullSyncStepStatus}
            items={fullSyncStepItems}
          />
        </Flex>
      </Modal>
      <Modal
        title={
          document?.title || (document ? fileName(document.key) : '知识文档')
        }
        open={document !== null}
        width={1100}
        onCancel={close}
        mask={{ closable: !dirty && !saving }}
        keyboard={!saving}
        closable={!saving}
        footer={
          <Space>
            <Button disabled={saving} onClick={close}>
              关闭
            </Button>
            {!editing && document?.editable ? (
              <Button
                type="primary"
                disabled={running}
                onClick={() => {
                  setEditing(true);
                  setTab('markdown');
                }}
              >
                编辑正文
              </Button>
            ) : null}
            {editing ? (
              <Button
                type="primary"
                loading={saving}
                disabled={!dirty || !draft.trim() || running}
                onClick={() => void save()}
              >
                保存并同步
              </Button>
            ) : null}
          </Space>
        }
      >
        {document ? (
          <>
            <Descriptions
              size="small"
              column={2}
              items={[
                {
                  key: 'product',
                  label: '产品',
                  children: document.product || '—',
                },
                {
                  key: 'status',
                  label: '入库状态',
                  children: document.ingestStatus || '—',
                },
                {
                  key: 'id',
                  label: '文档 ID',
                  children: document.docId || '—',
                },
                {
                  key: 'source',
                  label: '来源',
                  children: document.sourceUrl.startsWith('https://') ? (
                    <Typography.Link
                      href={document.sourceUrl}
                      target="_blank"
                      rel="noopener noreferrer"
                    >
                      查看来源文档
                    </Typography.Link>
                  ) : (
                    '—'
                  ),
                },
                {
                  key: 'key',
                  label: '云端路径',
                  span: 2,
                  children: (
                    <Typography.Text copyable>{document.key}</Typography.Text>
                  ),
                },
                {
                  key: 'etag',
                  label: '云端版本',
                  span: 2,
                  children: (
                    <Typography.Text copyable>{document.etag}</Typography.Text>
                  ),
                },
              ]}
            />
            {!document.editable ? (
              <Alert
                type="warning"
                showIcon
                title="此文档仅供审阅"
                description={document.readOnlyReason}
              />
            ) : null}
            {editing ? (
              <Alert
                type="info"
                showIcon
                title="编辑 Markdown 正文"
                description="保存到七牛后自动更新当前文档的检索索引，来源元数据只读。保存失败时保留编辑内容。"
              />
            ) : null}
            <Tabs
              activeKey={tab}
              onChange={setTab}
              items={[
                {
                  key: 'preview',
                  label: '阅读预览',
                  children: (
                    <XMarkdown
                      content={draft}
                      components={{
                        img: ({ alt }) => (
                          <Typography.Text type="secondary">
                            [图片：{String(alt || '请在来源文档查看')}]
                          </Typography.Text>
                        ),
                      }}
                    />
                  ),
                },
                {
                  key: 'markdown',
                  label: 'Markdown 正文',
                  children: (
                    <Input.TextArea
                      aria-label="Markdown 正文"
                      value={draft}
                      onChange={(event) => setDraft(event.target.value)}
                      readOnly={!editing || saving}
                      rows={22}
                      showCount
                      maxLength={2097152}
                    />
                  ),
                },
                {
                  key: 'metadata',
                  label: '来源元数据（只读）',
                  children: (
                    <Input.TextArea
                      aria-label="来源元数据"
                      value={document.metadata}
                      readOnly
                      rows={18}
                    />
                  ),
                },
              ]}
            />
          </>
        ) : null}
      </Modal>
    </PageContainer>
  );
}
