import { PageContainer } from '@ant-design/pro-components';
import { request } from '@umijs/max';
import { Button, Card, Form, InputNumber, message } from 'antd';
import React, { useEffect, useState } from 'react';

/**
 * 对话管理。智能助手小会话和人工小会话分开配置。
 * 留空保存就是这一类恢复默认：助手 13 小时，人工 24 小时。
 * 已经开始的小会话不跟着这次修改改到期时间。
 */

interface DialogConfig {
  agent_session_ttl_hours?: number | null;
  human_session_ttl_hours?: number | null;
  agent_effective_hours: number;
  human_effective_hours: number;
  agent_default_hours: number;
  human_default_hours: number;
}

interface DialogForm {
  agentSessionTtlHours?: number | null;
  humanSessionTtlHours?: number | null;
}

interface ApiBody {
  code?: string;
  data: DialogConfig;
}

const hourRule = (label: string) => ({
  validator: async (_: unknown, value: number | null | undefined) => {
    if (value == null || (value as unknown) === '') return;
    if (!Number.isInteger(value) || value < 1 || value > 8760) {
      throw new Error(`${label}请填写 1 到 8760 的整数小时，或留空使用默认`);
    }
  },
});

const DialogConfigPage: React.FC = () => {
  const [form] = Form.useForm<DialogForm>();
  const [loading, setLoading] = useState(true);
  const [saving, setSaving] = useState(false);
  const [config, setConfig] = useState<DialogConfig>({
    agent_effective_hours: 13,
    human_effective_hours: 24,
    agent_default_hours: 13,
    human_default_hours: 24,
  });

  const apply = (next: DialogConfig) => {
    // 1. 库存是空就让输入框空着，不把默认值填进去，否则无法区分“没填”和“填了默认”
    form.setFieldsValue({
      agentSessionTtlHours: next.agent_session_ttl_hours ?? null,
      humanSessionTtlHours: next.human_session_ttl_hours ?? null,
    });
    setConfig(next);
  };

  useEffect(() => {
    let cancelled = false;
    // 1. 进来先读当前配置。失败时留下默认说明，不把页面卡在转圈
    request<ApiBody>('/api/admin/config/dialog')
      .then((body) => {
        if (!cancelled) apply(body.data);
      })
      .catch(() => {
        if (!cancelled) message.error('对话管理加载失败');
      })
      .finally(() => {
        if (!cancelled) setLoading(false);
      });
    return () => {
      cancelled = true;
    };
  }, [form]);

  const save = async (values: DialogForm) => {
    setSaving(true);
    try {
      // 1. 清空输入框时显式传 null，后端才会把这一类收回默认
      const body = await request<ApiBody>('/api/admin/config/dialog', {
        method: 'PUT',
        data: {
          agent_session_ttl_hours: values.agentSessionTtlHours ?? null,
          human_session_ttl_hours: values.humanSessionTtlHours ?? null,
        },
      });
      apply(body.data);
      message.success('已保存');
    } finally {
      setSaving(false);
    }
  };

  return (
    <PageContainer title="对话管理">
      <Card loading={loading}>
        <Form form={form} layout="vertical" onFinish={save}>
          <Form.Item
            name="agentSessionTtlHours"
            label="智能助手小会话"
            rules={[hourRule('智能助手小会话')]}
          >
            <InputNumber
              min={1}
              max={8760}
              precision={0}
              placeholder={String(config.agent_default_hours)}
              addonAfter="小时"
              style={{ width: 240 }}
            />
          </Form.Item>
          <Form.Item
            name="humanSessionTtlHours"
            label="人工小会话"
            rules={[hourRule('人工小会话')]}
          >
            <InputNumber
              min={1}
              max={8760}
              precision={0}
              placeholder={String(config.human_default_hours)}
              addonAfter="小时"
              style={{ width: 240 }}
            />
          </Form.Item>
          <Button type="primary" htmlType="submit" loading={saving}>
            保存
          </Button>
        </Form>
      </Card>
    </PageContainer>
  );
};

export default DialogConfigPage;
