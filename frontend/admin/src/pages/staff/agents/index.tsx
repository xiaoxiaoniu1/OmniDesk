import { EditOutlined, TeamOutlined } from '@ant-design/icons';
import {
  PageContainer,
  ProTable,
  type ActionType,
  type ProColumns,
} from '@ant-design/pro-components';
import { Button, Form, Input, InputNumber, Modal, Switch, message } from 'antd';
import React, { useRef, useState } from 'react';
import {
  listStaffConfigs,
  updateStaffConfig,
  type StaffConfigDto,
} from '@/pages/workspace/imClient';

/**
 * 客服人员。优先级越大越先分配，压力值是同时能接待的用户数。
 * 停用后不再进入自动分配，已经接上的会话不受影响。
 */
const StaffAgentsPage: React.FC = () => {
  const actionRef = useRef<ActionType>(null);
  const [form] = Form.useForm<StaffConfigDto>();
  const [editing, setEditing] = useState<StaffConfigDto | null>(null);
  const [saving, setSaving] = useState(false);
  const [switching, setSwitching] = useState<string | null>(null);

  const reload = () => actionRef.current?.reload();

  const saveRow = async (row: StaffConfigDto, enabled: boolean) => {
    await updateStaffConfig(row.staff_id, {
      nickname: row.nickname,
      priority: row.priority,
      capacity: row.capacity,
      skill_group: row.skill_group ?? '',
      enabled,
    });
  };

  const toggle = async (row: StaffConfigDto, enabled: boolean) => {
    setSwitching(row.staff_id);
    try {
      await saveRow(row, enabled);
      message.success(enabled ? '已启用' : '已停用');
      reload();
    } catch (error) {
      message.error(error instanceof Error ? error.message : '启停失败');
    } finally {
      setSwitching(null);
    }
  };

  const submit = async () => {
    if (!editing) return;
    const values = await form.validateFields();
    setSaving(true);
    try {
      await updateStaffConfig(editing.staff_id, {
        nickname: values.nickname.trim(),
        priority: values.priority,
        capacity: values.capacity,
        skill_group: values.skill_group ?? '',
        enabled: editing.enabled,
      });
      message.success('已保存');
      setEditing(null);
      reload();
    } catch (error) {
      message.error(error instanceof Error ? error.message : '保存失败');
    } finally {
      setSaving(false);
    }
  };

  const centerHeader = () => ({ style: { textAlign: 'center' as const } });

  const columns: ProColumns<StaffConfigDto>[] = [
    { title: '客服名', dataIndex: 'nickname', align: 'center', ellipsis: true, onHeaderCell: centerHeader },
    {
      title: '客服账号',
      dataIndex: 'email',
      align: 'center',
      ellipsis: true,
      copyable: true,
      onHeaderCell: centerHeader,
    },
    { title: '优先级', dataIndex: 'priority', width: 100, align: 'center', onHeaderCell: centerHeader },
    {
      title: '压力值',
      dataIndex: 'capacity',
      width: 100,
      align: 'center',
      tooltip: '同时能接待的用户数',
      onHeaderCell: centerHeader,
    },
    {
      title: '技能组',
      dataIndex: 'skill_group',
      ellipsis: true,
      onHeaderCell: centerHeader,
      render: (_, row) => row.skill_group || '—',
    },
    {
      title: '启停状态',
      dataIndex: 'enabled',
      width: 120,
      align: 'center',
      onHeaderCell: centerHeader,
      render: (_, row) => (
        <Switch
          checked={row.enabled}
          checkedChildren="启用"
          unCheckedChildren="停用"
          loading={switching === row.staff_id}
          onChange={(checked) => void toggle(row, checked)}
        />
      ),
    },
    {
      title: '操作',
      width: 100,
      align: 'center',
      onHeaderCell: centerHeader,
      render: (_, row) => (
        <Button
          type="link"
          icon={<EditOutlined />}
          onClick={() => {
            setEditing(row);
            form.setFieldsValue(row);
          }}
        >
          编辑
        </Button>
      ),
    },
  ];

  return (
    <PageContainer title="客服人员">
      <ProTable<StaffConfigDto>
        rowKey="staff_id"
        actionRef={actionRef}
        columns={columns}
        search={false}
        options={{ reload: true, density: false, setting: false }}
        pagination={{ pageSize: 20, showSizeChanger: false }}
        headerTitle={
          <span>
            <TeamOutlined style={{ marginRight: 8 }} />
            客服人员
          </span>
        }
        request={async () => {
          try {
            const data = await listStaffConfigs();
            return { data, success: true, total: data.length };
          } catch (error) {
            message.error(error instanceof Error ? error.message : '客服人员加载失败');
            return { data: [], success: false, total: 0 };
          }
        }}
      />
      <Modal
        title={editing ? `编辑 ${editing.nickname}` : '编辑客服'}
        open={editing != null}
        confirmLoading={saving}
        okText="保存"
        cancelText="取消"
        onCancel={() => setEditing(null)}
        onOk={() => void submit()}
        destroyOnHidden
      >
        <Form form={form} layout="vertical" preserve={false}>
          <Form.Item
            label="客服名"
            name="nickname"
            rules={[
              { required: true, whitespace: true, message: '请填写客服名' },
              { max: 64, message: '客服名最多 64 个字' },
            ]}
          >
            <Input maxLength={64} />
          </Form.Item>
          <Form.Item
            label="优先级"
            name="priority"
            rules={[{ required: true, message: '请填写优先级' }]}
            extra="数值越大，分配时越靠前"
          >
            <InputNumber min={0} max={999} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item
            label="压力值"
            name="capacity"
            rules={[{ required: true, message: '请填写压力值' }]}
            extra="同时能接待的用户数，到了就不再分配新会话"
          >
            <InputNumber min={1} max={50} precision={0} style={{ width: '100%' }} />
          </Form.Item>
          <Form.Item label="技能组" name="skill_group">
            <Input maxLength={32} placeholder="例如售前、售后" allowClear />
          </Form.Item>
        </Form>
      </Modal>
    </PageContainer>
  );
};

export default StaffAgentsPage;
