import { Button, Image, Loading, Video } from '@chatui/core';
import { useEffect, useState } from 'react';
import { attachmentUrl, type Attachment } from '../im/attachments';

// 私有链接按需获取，消息与数据库只保留稳定附件 ID；本页直发媒体优先复用本地预览地址避免闪烁。
export function ChatAttachment({ file }: { file: Attachment }) {
  const [url, setUrl] = useState(file.previewUrl ?? '');
  const [failed, setFailed] = useState(false);
  const [attempt, setAttempt] = useState(0);
  useEffect(() => {
    if (file.previewUrl && attempt === 0) {
      setUrl(file.previewUrl);
      setFailed(false);
      return;
    }
    let active = true;
    setFailed(false);
    void attachmentUrl(file.id).then(value => { if (active) setUrl(value); })
      .catch(() => { if (active) setFailed(true); });
    return () => { active = false; };
  }, [file.id, file.previewUrl, attempt]);
  if (failed) return <Button icon="refresh" onClick={() => setAttempt(value => value + 1)}>重新加载</Button>;
  if (!url) return <Loading />;
  const refresh = () => { setUrl(''); setFailed(true); };
  return file.mime.startsWith('image/')
    ? <Image src={url} alt={file.name} width={280} onError={refresh} />
    : <Video src={url} preload="metadata" onError={refresh} />;
}
