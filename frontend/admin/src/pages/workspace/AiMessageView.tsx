import XMarkdown, { type XMarkdownProps } from '@ant-design/x-markdown';
import { Card, Descriptions, Divider, Flex, Tag, Typography } from 'antd';
import type React from 'react';
import type { WorkOrderCardItemDto } from './imClient';
import type { DeskMessage } from './useSeatDesk';

function safeHttpUrl(value?: string): string | null {
  if (!value) return null;
  try {
    const parsed = new URL(value);
    return parsed.protocol === 'https:' || parsed.protocol === 'http:' ? parsed.href : null;
  } catch {
    return null;
  }
}

function compactText(text: string) {
  return text.replace(/[\s\p{P}\p{S}]+/gu, '');
}

function workOrderTag(status?: string, statusName?: string) {
  const code = status?.trim().toUpperCase() ?? '';
  if (code === 'SUBMITTED') return <Tag color="processing">{statusName || '已提交'}</Tag>;
  if (code === 'PROCESSING') return <Tag color="warning">{statusName || '处理中'}</Tag>;
  if (code === 'COMPLETED') return <Tag color="success">{statusName || '已完成'}</Tag>;
  if (code === 'CLOSED') return <Tag>{statusName || '已关闭'}</Tag>;
  if (code === 'CANCELLED') return <Tag>{statusName || '已取消'}</Tag>;
  return <Tag>{statusName || '处理中'}</Tag>;
}

const markdownComponents: XMarkdownProps['components'] = {
  img: ({ alt }) => (
    <Typography.Text type="secondary">
      [图片：{String(alt || '外部图片')}]
    </Typography.Text>
  ),
  a: ({ href, children }) => {
    const safe = typeof href === 'string' ? safeHttpUrl(href) : null;
    if (!safe) return <span>{children}</span>;
    return (
      <Typography.Link href={safe} target="_blank" rel="noopener noreferrer">
        {children}
      </Typography.Link>
    );
  },
};

function WorkOrderItemsCard({
  title,
  description,
  orders,
}: {
  title?: string;
  description?: string;
  orders: WorkOrderCardItemDto[];
}) {
  return (
    <Card size="small" title={title || '工单进度通知'}>
      <Flex vertical gap="small">
        {description ? <Typography.Text type="secondary">{description}</Typography.Text> : null}
        {orders.map((order, index) => {
          const timeLabel = order.finished_at ? '完成时间' : order.updated_at ? '更新时间' : '提交时间';
          const timeValue = order.finished_at || order.updated_at || order.created_at;
          return (
            <div key={order.work_order_id ?? `${order.scene_code ?? 'wo'}-${index}`}>
              {index > 0 ? <Divider /> : null}
              <Descriptions size="small" column={1}>
                <Descriptions.Item label={order.scene_name || '客服工单'}>
                  {workOrderTag(order.status, order.status_name)}
                </Descriptions.Item>
                {order.work_order_id != null ? (
                  <Descriptions.Item label="工单编号">#{order.work_order_id}</Descriptions.Item>
                ) : null}
                {order.title_summary ? (
                  <Descriptions.Item label="摘要">{order.title_summary}</Descriptions.Item>
                ) : null}
                {order.progress ? (
                  <Descriptions.Item label="进展">{order.progress}</Descriptions.Item>
                ) : null}
                {order.result ? (
                  <Descriptions.Item label="结果">{order.result}</Descriptions.Item>
                ) : null}
                {timeValue ? (
                  <Descriptions.Item label={timeLabel}>{timeValue}</Descriptions.Item>
                ) : null}
              </Descriptions>
            </div>
          );
        })}
      </Flex>
    </Card>
  );
}

/** 坐席侧展示智能助手历史消息的头部状态标签（客户评价与生成异常状态）。 */
export function AiMessageBadges({ item }: { item: DeskMessage }) {
  return (
    <>
      {item.feedback === 'UP' ? <Tag color="success">客户评价：有用</Tag> : null}
      {item.feedback === 'DOWN' ? <Tag color="error">客户评价：没用</Tag> : null}
      {item.aiReplyStatus === 'MODEL_TIMEOUT' ? <Tag color="warning">响应超时</Tag> : null}
      {item.aiReplyStatus === 'MODEL_ERROR' ? <Tag color="error">模型异常</Tag> : null}
      {item.aiReplyStatus === 'RETRIEVAL_ERROR' ? <Tag color="error">检索异常</Tag> : null}
      {item.aiReplyStatus === 'NO_EVIDENCE' ? <Tag>无知识依据</Tag> : null}
    </>
  );
}

/** 坐席工作台渲染智能助手回答：支持安全 Markdown、FAQ 补充详情与三类业务卡片。 */
export const AiMessageView: React.FC<{ item: DeskMessage }> = ({ item }) => {
  const body = item.content.trim();
  const rawDetail = item.detail?.trim() ?? '';
  const displayDetail = rawDetail.startsWith(body) ? rawDetail.slice(body.length).trim() : rawDetail;
  const hasDetail = Boolean(
    item.faqId
      && displayDetail
      && compactText(displayDetail) !== compactText(body)
      && compactText(displayDetail).length >= 20,
  );

  const card = item.card;
  const cardDesc = card?.description?.trim() ?? '';
  const showBody = Boolean(
    body && (!card || !cardDesc || compactText(body) !== compactText(cardDesc)),
  );

  return (
    <Flex vertical gap="small">
      {showBody ? <XMarkdown content={body} components={markdownComponents} /> : null}
      {hasDetail ? (
        <>
          <Divider />
          <XMarkdown content={displayDetail} components={markdownComponents} />
        </>
      ) : null}
      {card?.type === 'work_order' ? (
        <WorkOrderItemsCard
          title={card.title}
          description={cardDesc || (!showBody ? body : undefined)}
          orders={card.work_orders ?? []}
        />
      ) : card?.type === 'faq_list' && card.items?.length ? (
        <Card size="small" title="常见问题推荐">
          <Flex vertical gap={4}>
            {card.items.map((faq) => (
              <Typography.Text key={faq.faq_id}>• {faq.question}</Typography.Text>
            ))}
          </Flex>
        </Card>
      ) : card?.type === 'human_handoff' ? (
        <Card size="small" title={card.title || '转接人工客服'}>
          <Typography.Text type="secondary">
            {cardDesc || body || '已向客户下发转接人工客服卡片'}
          </Typography.Text>
        </Card>
      ) : null}
    </Flex>
  );
};
