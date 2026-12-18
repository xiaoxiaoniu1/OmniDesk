import { PageContainer } from '@ant-design/pro-components';
import { Bubble, Conversations, Sender, XProvider } from '@ant-design/x';
import type { BubbleListProps } from '@ant-design/x/es/bubble/interface';
import { useModel } from '@umijs/max';
import {
  Badge,
  Button,
  Empty,
  Flex,
  Input,
  message,
  Modal,
  Select,
  Space,
  Tabs,
  Typography,
} from 'antd';
import { createStyles } from 'antd-style';
import React, { useEffect, useMemo, useState } from 'react';
import { STAFF_STATUS_OPTIONS, useStaffStatus } from './useStaffStatus';
import { AiMessageBadges, AiMessageView } from './AiMessageView';
import { ChatMedia } from './ChatMedia';
import { useSeatDesk, type DeskMessage, type QueueTab, type SeatConversation } from './useSeatDesk';

const useStyles = createStyles(({ token, css }) => ({
  shell: css`
    height: 100%;
    display: flex;
    min-height: 0;
    overflow: hidden;
    background: ${token.colorBgContainer};
  `,
  side: css`
    width: 300px;
    flex-shrink: 0;
    display: flex;
    flex-direction: column;
    min-height: 0;
    border-right: 1px solid ${token.colorBorderSecondary};
  `,
  presence: css`
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
    padding: 10px 16px 10px 28px;
    border-bottom: 1px solid ${token.colorBorderSecondary};
  `,
  presenceLabel: css`
    color: ${token.colorTextSecondary};
    font-size: 13px;
  `,
  presenceSelect: css`
    width: auto;
    .ant-select-selector {
      padding-inline: 0 !important;
    }
    .ant-select-selection-item {
      padding-inline-end: 16px !important;
    }
  `,
  presenceDropdown: css`
    .ant-select-item-option {
      min-width: 0;
      padding-inline: 8px;
    }
  `,
  queueTabs: css`
    flex-shrink: 0;
    .ant-tabs-nav {
      margin: 0;
    }
    .ant-tabs-content-holder {
      display: none;
    }
    .ant-tabs-nav-wrap,
    .ant-tabs-nav-list {
      width: 100%;
    }
    .ant-tabs-nav-list {
      display: flex;
    }
    .ant-tabs-tab {
      flex: 1 1 0 !important;
      display: flex !important;
      justify-content: center;
      margin: 0 !important;
      padding: 10px 0;
    }
    .ant-tabs-tab-btn {
      font-size: 12px;
      text-align: center;
    }
  `,
  tabLabel: css`
    display: inline-flex;
    align-items: center;
    gap: 2px;
    max-width: 100%;
    white-space: nowrap;
  `,
  tabCount: css`
    flex-shrink: 0;
    min-width: 14px;
    height: 14px;
    padding: 0 3px;
    border-radius: 7px;
    background: ${token.colorError};
    color: #fff;
    font-size: 10px;
    line-height: 14px;
    font-weight: 500;
    text-align: center;
  `,
  list: css`
    flex: 1;
    min-height: 0;
    overflow: hidden;
    .ant-conversations {
      padding: 4px 8px 8px;
    }
    .ant-conversations .ant-conversations-item {
      height: 72px;
      min-height: 72px;
      gap: 8px;
      padding-inline: 8px;
    }
    .ant-conversations-icon {
      flex-shrink: 0;
    }
    .ant-conversations-label {
      display: flex;
      align-items: center;
      min-width: 0;
      white-space: normal;
      text-overflow: clip;
    }
  `,
  conversationLabel: css`
    display: flex;
    align-items: center;
    gap: 8px;
    flex: 1;
    min-width: 0;
  `,
  conversationBody: css`
    display: flex;
    flex-direction: column;
    gap: 4px;
    flex: 1;
    min-width: 0;
  `,
  conversationHeading: css`
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  `,
  conversationName: css`
    flex: 1;
    min-width: 0;
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
    font-weight: 500;
  `,
  conversationTime: css`
    flex-shrink: 0;
    font-size: 12px;
    color: ${token.colorTextDescription};
    font-variant-numeric: tabular-nums;
  `,
  conversationMeta: css`
    display: flex;
    align-items: center;
    gap: 8px;
    min-width: 0;
  `,
  conversationPreview: css`
    flex: 1 1 0;
    min-width: 0;
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
    color: ${token.colorTextDescription};
    font-size: 13px;
    line-height: 20px;
  `,
  hosting: css`
    flex: 0 1 auto;
    max-width: 46%;
    overflow: hidden;
    white-space: nowrap;
    text-overflow: ellipsis;
    font-size: 12px;
    line-height: 20px;
    color: ${token.colorPrimary};
  `,
  main: css`
    flex: 1;
    min-width: 0;
    min-height: 0;
    display: flex;
    flex-direction: column;
  `,
  toolbar: css`
    padding: 12px 16px;
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 12px;
    border-bottom: 1px solid ${token.colorBorderSecondary};
  `,
  customerName: css`
    font-weight: 500;
  `,
  messages: css`
    flex: 1;
    min-height: 0;
    display: flex;
    flex-direction: column;
    padding: 16px;
    .ant-bubble-header {
      align-items: baseline;
      gap: 8px;
    }
    .ant-bubble-extra {
      align-self: flex-end;
      margin-bottom: 12px;
    }
  `,
  messageTime: css`
    font-size: 12px;
    line-height: 20px;
    color: ${token.colorTextDescription};
    white-space: nowrap;
  `,
  composer: css`
    padding: 12px 16px 16px;
    border-top: 1px solid ${token.colorBorderSecondary};
  `,
  receipt: css`
    font-size: 12px;
    line-height: 20px;
    color: ${token.colorTextDescription};
    white-space: nowrap;
  `,
  unread: css`
    font-size: 12px;
    line-height: 20px;
    color: ${token.colorPrimary};
    white-space: nowrap;
  `,
  failed: css`
    font-size: 12px;
    line-height: 20px;
    color: ${token.colorError};
    white-space: nowrap;
  `,
  profile: css`
    width: 300px;
    min-height: 0;
    display: flex;
    flex-direction: column;
    border-left: 1px solid ${token.colorBorderSecondary};
    .ant-tabs {
      height: 100%;
    }
    .ant-tabs-content,
    .ant-tabs-tabpane {
      height: 100%;
    }
    .ant-tabs-nav {
      margin: 0;
      padding: 0 8px;
    }
  `,
  profileBody: css`
    height: 100%;
    overflow: auto;
    padding: 8px 16px 16px;
  `,
  infoRow: css`
    display: flex;
    flex-direction: column;
    gap: 4px;
    padding: 12px 0;
    border-bottom: 1px solid ${token.colorBorderSecondary};
  `,
  infoLabel: css`
    color: ${token.colorTextDescription};
    font-size: 12px;
  `,
  noteHeader: css`
    display: flex;
    align-items: center;
    justify-content: space-between;
    gap: 8px;
  `,
  noteTitle: css`
    font-weight: 500;
  `,
  noteList: css`
    display: flex;
    flex-direction: column;
    gap: 8px;
    margin-top: 16px;
  `,
  noteCard: css`
    padding: 10px 12px;
    border-radius: ${token.borderRadius}px;
    background: ${token.colorFillAlter};
  `,
  noteTime: css`
    display: block;
    margin-top: 6px;
    font-size: 12px;
    color: ${token.colorTextDescription};
  `,
}));

/**
 * 系统消息走 Bubble 自带的居中样式，不再加「系统」标题。
 * 正文按文字收拢。标题里的时间不参与撑宽，避免短消息右侧留白。
 * 标题用 width:0 + min-width:100%，宽度跟正文走，多出来的时间向外侧溢出。
 */
const bubbleStyles = {
  start: {
    body: { alignItems: 'flex-start', width: 'fit-content', maxWidth: '100%' },
    content: { width: 'fit-content', maxWidth: '100%' },
    header: { width: 0, minWidth: '100%', whiteSpace: 'nowrap' },
  },
  end: {
    body: { alignItems: 'flex-end', width: 'fit-content', maxWidth: '100%' },
    content: { width: 'fit-content', maxWidth: '100%' },
    header: { width: 0, minWidth: '100%', whiteSpace: 'nowrap' },
  },
} satisfies Record<'start' | 'end', NonNullable<BubbleListProps['styles']>>;

const role: BubbleListProps['role'] = {
  user: {
    placement: 'start',
    styles: bubbleStyles.start,
  },
  ai: {
    placement: 'end',
    variant: 'outlined',
    styles: bubbleStyles.end,
  },
  staff: {
    placement: 'end',
    styles: bubbleStyles.end,
  },
  system: {
    variant: 'filled',
    shape: 'round',
    styles: {
      content: {
        background: '#f3f5f7',
        color: 'rgba(0, 0, 0, 0.55)',
        fontSize: 12,
        lineHeight: '20px',
        boxShadow: 'none',
      },
    },
  },
};

/** 页签上的数量跟在文字后面，避免角标叠到下一个页签。 */
function queueTab(text: string, count: number, label: string, countClass: string, color?: string) {
  return (
    <span className={label}>
      {text}
      {count > 0 ? (
        <span className={countClass} style={color ? { background: color } : undefined}>
          {count > 99 ? '99+' : count}
        </span>
      ) : null}
    </span>
  );
}

function formatClock(timestamp: number) {
  const date = new Date(timestamp);
  return `${`${date.getHours()}`.padStart(2, '0')}:${`${date.getMinutes()}`.padStart(2, '0')}`;
}

/** 消息时间带到秒。今年省略年份。 */
function formatMessageTime(timestamp: number) {
  const date = new Date(timestamp);
  const pad = (value: number) => `${value}`.padStart(2, '0');
  const clock = `${pad(date.getHours())}:${pad(date.getMinutes())}:${pad(date.getSeconds())}`;
  const monthDay = `${pad(date.getMonth() + 1)}-${pad(date.getDate())}`;
  return date.getFullYear() === new Date().getFullYear()
    ? `${monthDay} ${clock}`
    : `${date.getFullYear()}-${monthDay} ${clock}`;
}

function formatConversationTime(timestamp: number) {
  if (!timestamp) return '';
  const date = new Date(timestamp);
  const today = new Date();
  if (date.toDateString() === today.toDateString()) return formatClock(timestamp);
  return `${date.getFullYear() === today.getFullYear() ? '' : `${date.getFullYear()}/`}${date.getMonth() + 1}/${date.getDate()}`;
}

/**
 * 客户消息看坐席自己读到哪。坐席消息看客户读到哪。
 * 还没有序号的消息还没落库，不能标成未读。
 */
/** 旧的固定接入提示改成客服名。新写入的句子本身已经带名字。 */
function shownContent(content: string, staffName?: string) {
  if (content === '人工客服已接入' && staffName) return `客服 ${staffName} 接入`;
  return content;
}

function readMark(item: DeskMessage, conversation?: SeatConversation) {
  if (item.internal || (item.role !== 'user' && item.role !== 'staff')) return null;
  if (item.seq == null) {
    if (item.status === 'error') return { text: '发送失败', tone: 'failed' as const };
    if (item.status === 'loading') return { text: '发送中', tone: 'pending' as const };
    return null;
  }
  if (!conversation) return null;
  const cursor = item.role === 'staff' ? conversation.customerReadSeq : conversation.selfReadSeq;
  return item.seq <= cursor
    ? { text: '已读', tone: 'read' as const }
    : { text: '未读', tone: 'unread' as const };
}

function CopyField({ label, value }: { label: string; value: string }) {
  return (
    <div>
      <div style={{ color: 'rgba(0,0,0,0.45)', fontSize: 12, marginBottom: 4 }}>{label}</div>
      <Typography.Text copyable={value ? { text: value } : false} style={{ wordBreak: 'break-all' }}>
        {value || '—'}
      </Typography.Text>
    </div>
  );
}

/**
 * 坐席工作台。顶栏以下整页铺开，不套 Pro 页头和页脚。
 * 处理备注只在操作页，不进客户能看到的消息。
 */
const WorkspacePage: React.FC = () => {
  const { styles } = useStyles();
  const { initialState } = useModel('@@initialState');
  const staffId = initialState?.currentUser?.userid;
  const desk = useSeatDesk(staffId);
  const staffStatus = useStaffStatus();
  const [messageApi, contextHolder] = message.useMessage();
  const [tab, setTab] = useState<QueueTab>('active');
  const [replyText, setReplyText] = useState('');
  const [noteOpen, setNoteOpen] = useState(false);
  const [noteDraft, setNoteDraft] = useState('');

  useEffect(() => {
    if (!desk.fault) return;
    messageApi.error(desk.fault);
    desk.clearFault();
    // clearFault 每次渲染都是新函数。只在 fault 变化时提示一次。
    // eslint-disable-next-line react-hooks/exhaustive-deps
  }, [desk.fault, messageApi]);

  const visible = desk.conversations.filter((item) => item.tab === tab);
  const counts = useMemo(
    () => ({
      queue: desk.conversations.filter((item) => item.tab === 'queue').length,
      others: desk.conversations.filter((item) => item.tab === 'others').length,
    }),
    [desk.conversations],
  );
  const notes = desk.messages.filter((item) => item.internal);
  const canReply = desk.current?.accepted === true;
  const waitingAccept = desk.current?.tab === 'active' && !desk.current.accepted;

  const run = async (task: () => Promise<unknown>, success: string) => {
    try {
      await task();
      messageApi.success(success);
    } catch (error) {
      messageApi.error(error instanceof Error ? error.message : '操作失败');
    }
  };

  const saveNote = () => {
    const text = noteDraft.trim();
    if (!text) {
      messageApi.warning('请填写处理备注');
      return;
    }
    desk.send(text, true);
    setNoteDraft('');
    setNoteOpen(false);
  };

  return (
    <PageContainer
      className="cs-desk"
      ghost
      title={false}
      breadcrumbRender={false}
      pageHeaderRender={false}
      childrenContentStyle={{ padding: 0, height: '100%' }}
    >
      {contextHolder}
      <XProvider>
        <div className={styles.shell}>
          <div className={styles.side}>
            <div className={styles.presence}>
              <span className={styles.presenceLabel}>我的状态</span>
              <Select
                className={styles.presenceSelect}
                popupClassName={styles.presenceDropdown}
                size="small"
                value={staffStatus.status}
                loading={staffStatus.saving}
                variant="borderless"
                popupMatchSelectWidth
                onChange={(value) => void staffStatus.change(value)}
                options={STAFF_STATUS_OPTIONS.map((item) => ({
                  value: item.value,
                  label: (
                    <Space size={6}>
                      <Badge color={item.color} />
                      {item.label}
                    </Space>
                  ),
                }))}
              />
            </div>
            <Tabs
              className={styles.queueTabs}
              activeKey={tab}
              onChange={(key) => setTab(key as QueueTab)}
              size="small"
              tabBarGutter={0}
              items={[
                { key: 'active', label: '接待中' },
                {
                  key: 'queue',
                  label: queueTab('排队中', counts.queue, styles.tabLabel, styles.tabCount, '#fa8c16'),
                },
                {
                  key: 'others',
                  label: queueTab('其他人接待', counts.others, styles.tabLabel, styles.tabCount),
                },
                { key: 'closed', label: '已结束' },
              ]}
            />
            <div className={styles.list}>
              <Conversations
                style={{ height: '100%' }}
                activeKey={desk.activeKey}
                onActiveChange={desk.setActiveKey}
                items={visible.map((item) => {
                  const unread = item.tab === 'closed' || item.tab === 'others' ? 0 : item.unreadCount;
                  return {
                    key: item.key,
                    label: (
                      <span className={styles.conversationLabel}>
                        <span className={styles.conversationBody}>
                          <span className={styles.conversationHeading}>
                            <span className={styles.conversationName}>{item.name}</span>
                            <span className={styles.conversationTime}>
                              {formatConversationTime(item.latestCustomerAt)}
                            </span>
                          </span>
                          <span className={styles.conversationMeta}>
                            <span className={styles.conversationPreview} title={item.preview}>
                              {item.preview}
                            </span>
                            {item.tab === 'others' ? (
                              <span className={styles.hosting}>
                                {item.assignedStaffName || '其他客服'} 接待中
                              </span>
                            ) : item.tab === 'active' && !item.accepted ? (
                              <span className={styles.hosting}>待接入</span>
                            ) : null}
                          </span>
                        </span>
                        {unread > 0 ? (
                          <span className={styles.tabCount} title={`${unread} 条未读客户消息`}>
                            {unread > 99 ? '99+' : unread}
                          </span>
                        ) : null}
                      </span>
                    ),
                  };
                })}
              />
            </div>
          </div>

          <div className={styles.main}>
            {desk.current ? (
            <>
            <div className={styles.toolbar}>
              <span className={styles.customerName}>
                {desk.current?.name ?? (desk.loading ? '正在加载会话' : '未选择会话')}
              </span>
              <Space>
                {(desk.current?.tab === 'queue' || waitingAccept) && (
                  <Button
                    type="primary"
                    onClick={() => {
                      void run(async () => {
                        await desk.claim();
                        setTab('active');
                      }, '已接入该会话');
                    }}
                  >
                    接入
                  </Button>
                )}
                <Button
                  disabled={!canReply}
                  onClick={() => void run(() => desk.requeue(), '已转回排队')}
                >
                  转回排队
                </Button>
                <Button
                  danger
                  type="primary"
                  disabled={!canReply}
                  onClick={() => void run(() => desk.close(), '会话已结束')}
                >
                  结束接待
                </Button>
              </Space>
            </div>
            <div className={styles.messages}>
              <Bubble.List
                autoScroll
                role={role}
                items={desk.messages
                  .filter((item) => !item.internal)
                  .map((item) => {
                    const mark = readMark(item, desk.current);
                    return {
                      key: item.id,
                      role: item.role,
                      content: item.role === 'ai' ? (
                        <AiMessageView item={item} />
                      ) : item.attachments?.length ? (
                        <Space direction="vertical">
                          {item.content ? <span>{shownContent(item.content, desk.current?.assignedStaffName)}</span> : null}
                          {item.attachments.map(file => <ChatMedia key={file.id} file={file} />)}
                        </Space>
                      ) : shownContent(item.content, desk.current?.assignedStaffName),
                      header:
                        item.role === 'system' ? undefined : (
                          <>
                            <span>
                              {item.role === 'ai'
                                ? '智能助手'
                                : item.role === 'staff'
                                  ? '我'
                                  : desk.current?.name}
                            </span>
                            {item.role === 'ai' ? <AiMessageBadges item={item} /> : null}
                            <span className={styles.messageTime}>{formatMessageTime(item.timestamp)}</span>
                          </>
                        ),
                      extra: mark ? (
                        <span
                          className={
                            mark.tone === 'unread'
                              ? styles.unread
                              : mark.tone === 'failed'
                                ? styles.failed
                                : styles.receipt
                          }
                        >
                          {mark.text}
                        </span>
                      ) : undefined,
                    };
                  })}
              />
            </div>
            <div className={styles.composer}>
              <Sender
                value={replyText}
                disabled={!canReply}
                placeholder=""
                onChange={setReplyText}
                onSubmit={(content) => {
                  desk.send(content, false);
                  setReplyText('');
                }}
              />
            </div>
            </>
            ) : (
              <Flex flex={1} align="center" justify="center">
                <Empty
                  image={Empty.PRESENTED_IMAGE_SIMPLE}
                  description={desk.loading ? '正在加载会话' : '从左侧选择会话'}
                />
              </Flex>
            )}
          </div>

          <div className={styles.profile}>
            <Tabs
              items={[
                {
                  key: 'session',
                  label: '会话',
                  children: (
                    <div className={styles.profileBody}>
                      {desk.current ? (
                        <Space direction="vertical" size={0} style={{ width: '100%' }}>
                          <div className={styles.infoRow}>
                            <span className={styles.infoLabel}>用户名</span>
                            <span>{desk.current.name}</span>
                          </div>
                          <div className={styles.infoRow}>
                            <CopyField label="uid" value={desk.current.customerId} />
                          </div>
                          <div className={styles.infoRow}>
                            <CopyField label="会话 ID" value={desk.current.sessionId} />
                          </div>
                          <div className={styles.infoRow}>
                            <CopyField label="咨询 ID" value={desk.current.key} />
                          </div>
                        </Space>
                      ) : (
                        <Empty
                          image={Empty.PRESENTED_IMAGE_SIMPLE}
                          description={desk.loading ? '正在读取会话' : '还没有选择会话'}
                        />
                      )}
                    </div>
                  ),
                },
                {
                  key: 'ops',
                  label: '操作',
                  children: (
                    <div className={styles.profileBody}>
                      <div className={styles.noteHeader}>
                        <span className={styles.noteTitle}>处理备注</span>
                        <Button size="small" disabled={!canReply} onClick={() => setNoteOpen(true)}>
                          填写
                        </Button>
                      </div>
                      <div className={styles.noteList}>
                        {notes.length === 0 ? (
                          <Empty image={Empty.PRESENTED_IMAGE_SIMPLE} description="还没有处理备注" />
                        ) : (
                          notes.map((item) => (
                            <div key={item.id} className={styles.noteCard}>
                              <div>{item.content}</div>
                              <span className={styles.noteTime}>{formatClock(item.timestamp)}</span>
                            </div>
                          ))
                        )}
                      </div>
                    </div>
                  ),
                },
              ]}
            />
          </div>
        </div>
        <Modal
          title="处理备注"
          open={noteOpen}
          okText="保存"
          cancelText="取消"
          onCancel={() => setNoteOpen(false)}
          onOk={saveNote}
          destroyOnHidden
        >
          <Input.TextArea
            value={noteDraft}
            rows={4}
            maxLength={1000}
            onChange={(event) => setNoteDraft(event.target.value)}
          />
        </Modal>
      </XProvider>
    </PageContainer>
  );
};

export default WorkspacePage;
