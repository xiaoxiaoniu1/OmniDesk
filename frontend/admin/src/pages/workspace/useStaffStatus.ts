import { message } from 'antd';
import { useCallback, useEffect, useState } from 'react';
import { getStaffStatus, updateStaffStatus, type StaffStatus } from './imClient';

/**
 * 坐席自己的工作状态。只有在线和离开。
 * 在线是绿点，离开是红点。离开后不再被派新会话，手上已经接入的还能继续回。
 */

export interface StaffStatusOption {
  value: StaffStatus;
  label: string;
  color: string;
  hint: string;
}

export const STAFF_STATUS_OPTIONS: StaffStatusOption[] = [
  { value: 'AVAILABLE', label: '在线', color: 'green', hint: '参与分配，新会话要自己点接入' },
  { value: 'AWAY', label: '离开', color: 'red', hint: '不接新会话，已接入的可以继续' },
];

/** 旧数据里的忙碌、离线都按离开显示，下一次保存会写成离开。 */
export function shownStatus(status: StaffStatus): StaffStatus {
  return status === 'AVAILABLE' ? 'AVAILABLE' : 'AWAY';
}

export function statusOption(status: StaffStatus): StaffStatusOption {
  const shown = shownStatus(status);
  return STAFF_STATUS_OPTIONS.find((item) => item.value === shown) ?? STAFF_STATUS_OPTIONS[0];
}

export function useStaffStatus() {
  const [status, setStatus] = useState<StaffStatus>('AVAILABLE');
  const [saving, setSaving] = useState(false);

  useEffect(() => {
    let cancelled = false;
    // 1. 进来先读一次。没有记录时服务端返回 AVAILABLE，读失败就按默认在线显示
    void getStaffStatus()
      .then((data) => {
        if (!cancelled) setStatus(shownStatus(data.status));
      })
      .catch(() => undefined);
    return () => {
      cancelled = true;
    };
  }, []);

  const change = useCallback(async (next: StaffStatus) => {
    setSaving(true);
    try {
      // 1. 以服务端返回为准，不先本地改，避免写失败后界面和实际不一致
      const data = await updateStaffStatus(shownStatus(next));
      setStatus(shownStatus(data.status));
      message.success(`已切换为${statusOption(data.status).label}`);
      return data.status;
    } catch (error) {
      message.error(error instanceof Error ? error.message : '切换状态失败');
      return null;
    } finally {
      setSaving(false);
    }
  }, []);

  return { status, change, saving, option: statusOption(status) };
}
