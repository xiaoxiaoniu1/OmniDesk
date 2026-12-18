import { Button, Image, Modal, Spin } from 'antd';
import { PlayCircleOutlined, ReloadOutlined } from '@ant-design/icons';
import { useEffect, useState } from 'react';
import { staffFetch, type AttachmentDto } from './imClient';

// 坐席查看附件沿用后台登录态，私有链接不进入消息存储。
export function ChatMedia({ file }: { file: AttachmentDto }) {
  const [url, setUrl] = useState('');
  const [failed, setFailed] = useState(false);
  const [attempt, setAttempt] = useState(0);
  const [open, setOpen] = useState(false);
  useEffect(() => {
    let active = true;
    setFailed(false);
    void staffFetch<string>(`/api/admin/im/attachments/${file.id}/url`)
      .then(value => { if (active) setUrl(value); }).catch(() => { if (active) setFailed(true); });
    return () => { active = false; };
  }, [file.id, attempt]);
  if (failed) return <Button icon={<ReloadOutlined />} onClick={() => setAttempt(value => value + 1)}>重新加载附件</Button>;
  if (!url) return <Spin size="small" />;
  const error = () => { setUrl(''); setFailed(true); };
  if (file.mime.startsWith('image/')) return <Image src={url} alt={file.name} width={220} onError={error} />;
  return <>
    <Button icon={<PlayCircleOutlined />} onClick={() => setOpen(true)}>{file.name}</Button>
    <Modal open={open} title={file.name} footer={null} onCancel={() => setOpen(false)} destroyOnHidden width={680}>
      <video src={url} controls preload="metadata" width="100%" onError={error} />
    </Modal>
  </>;
}
