import { PageContainer } from '@ant-design/pro-components';
import { request } from '@umijs/max';
import {
  Alert,
  Button,
  Card,
  Flex,
  Form,
  Input,
  message,
  Popconfirm,
  Space,
  Tag,
} from 'antd';
import React, { useEffect, useState } from 'react';

/**
 * 欢迎语管理。
 * 用户登录进入客户侧智能客服并创建新助手小会话时，机器人会先下发这里配置的欢迎语，再下发 FAQ 卡片。
 * 留空保存或点击“恢复默认”会清空自定义内容，重新生效系统默认的飞书智能客服欢迎语。
 */

interface WelcomeConfig {
  welcome_message?: string | null;
  effective_welcome_message: string;
  default_welcome_message: string;
  using_default: boolean;
  updated_by?: string | null;
  updated_at?: string | null;
}

interface WelcomeForm {
  welcomeMessage: string;
}

interface ApiBody {
  code?: string;
  data: WelcomeConfig;
}

const DEFAULT_WELCOME =
  '您好，欢迎使用飞书智能客服！我可以为您解答飞书消息沟通、云文档协作、日历与视频会议、多维表格、审批流程等产品使用与账号配置问题。请直接输入您的问题或点击下方常见问题，如需人工协助也可随时转接人工客服。';

const MAX_LENGTH = 2000;

const WelcomeConfigPage: React.FC = () => {
  const [form] = Form.useForm<WelcomeForm>();
  const [loading, setLoading] = useState(true);
  const [failed, setFailed] = useState(false);
  const [saving, setSaving] = useState(false);
  const [config, setConfig] = useState<WelcomeConfig>({
    welcome_message: null,
    effective_welcome_message: DEFAULT_WELCOME,
    default_welcome_message: DEFAULT_WELCOME,
    using_default: true,
  });

  // 1. 将服务端状态同步到表单与预览状态；表单始终展示当前生效文案以便直接微调
  const apply = (next: WelcomeConfig) => {
    setConfig(next);
    form.setFieldsValue({
      welcomeMessage: next.effective_welcome_message,
    });
  };

  const load = async () => {
    setLoading(true);
    setFailed(false);
    try {
      const body = await request<ApiBody>('/api/admin/config/welcome');
      apply(body.data);
    } catch {
      setFailed(true);
      message.error('欢迎语配置加载失败');
    } finally {
      setLoading(false);
    }
  };

  useEffect(() => {
    void load();
  }, []);

  // 2. 提交保存：留空保存时传 null 给后端以恢复默认欢迎语
  const save = async (values: WelcomeForm) => {
    setSaving(true);
    try {
      const trimmed = values.welcomeMessage?.trim() ?? '';
      const body = await request<ApiBody>('/api/admin/config/welcome', {
        method: 'PUT',
        data: {
          welcome_message: trimmed.length > 0 ? trimmed : null,
        },
      });
      apply(body.data);
      message.success(
        body.data.using_default ? '已恢复默认欢迎语' : '欢迎语已保存',
      );
    } finally {
      setSaving(false);
    }
  };

  // 3. 显式恢复系统内置的飞书智能客服默认欢迎语
  const resetDefault = async () => {
    setSaving(true);
    try {
      const body = await request<ApiBody>('/api/admin/config/welcome', {
        method: 'PUT',
        data: {
          welcome_message: null,
        },
      });
      apply(body.data);
      message.success('已恢复系统默认欢迎语');
    } finally {
      setSaving(false);
    }
  };

  return (
    <PageContainer
      title="欢迎语管理"
      content="配置客户进入飞书智能客服时机器人首条下发的欢迎语。新建助手会话时，机器人会先发送欢迎语，再发送 FAQ 常见问题卡片。"
    >
      <Flex vertical gap="middle">
        {failed ? (
          <Alert
            type="error"
            title="欢迎语配置加载失败"
            action={<Button onClick={() => void load()}>重试</Button>}
          />
        ) : null}
        <Card
          loading={loading}
          title="欢迎语内容"
          extra={
            <Tag color={config.using_default ? 'blue' : 'green'}>
              {config.using_default ? '当前生效：系统默认' : '当前生效：自定义'}
            </Tag>
          }
        >
          <Form form={form} layout="vertical" onFinish={save} disabled={saving}>
            <Form.Item
              name="welcomeMessage"
              label="飞书智能客服欢迎语"
              extra="支持围绕飞书产品能力自定义引导语；清空后保存或点击“恢复默认”可切回系统默认欢迎语。"
              rules={[
                {
                  max: MAX_LENGTH,
                  message: `欢迎语不能超过 ${MAX_LENGTH} 个字符`,
                },
              ]}
            >
              <Input.TextArea
                rows={5}
                maxLength={MAX_LENGTH}
                showCount
                placeholder={config.default_welcome_message}
              />
            </Form.Item>
            <Space>
              <Button type="primary" htmlType="submit" loading={saving}>
                保存
              </Button>
              <Popconfirm
                title="恢复系统默认欢迎语？"
                description="将清空当前自定义欢迎语，后续新会话重新使用默认文案。"
                okText="确定"
                cancelText="取消"
                onConfirm={() => void resetDefault()}
                disabled={saving || config.using_default}
              >
                <Button disabled={saving || config.using_default}>
                  恢复默认
                </Button>
              </Popconfirm>
            </Space>
          </Form>
        </Card>
      </Flex>
    </PageContainer>
  );
};

export default WelcomeConfigPage;
