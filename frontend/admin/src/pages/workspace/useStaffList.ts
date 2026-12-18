import { useEffect, useRef, useState } from 'react';
import { listStaff, type StaffOverviewDto } from './imClient';

/**
 * 坐席列表：谁在线、什么状态、接了几条 / 上限几条。
 * 每 10 秒拉一次，跟工作台其它列表一样靠轮询，不额外开推送。
 */
export function useStaffList() {
  const [staff, setStaff] = useState<StaffOverviewDto[]>([]);
  const loading = useRef(false);

  useEffect(() => {
    let stopped = false;
    const refresh = async () => {
      if (loading.current) return;
      loading.current = true;
      try {
        const list = await listStaff();
        if (!stopped) setStaff(list);
      } catch {
        // 拉不到就保持上一次的结果，不打断工作台
      } finally {
        loading.current = false;
      }
    };
    void refresh();
    const timer = window.setInterval(() => void refresh(), 10000);
    return () => {
      stopped = true;
      window.clearInterval(timer);
    };
  }, []);

  return staff;
}
