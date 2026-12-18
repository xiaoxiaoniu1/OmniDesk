import { useEffect, useRef, useState } from 'react';
import {
  completeUpload,
  initiateUpload,
  MAX_IMAGE_COUNT,
  MAX_VIDEO_COUNT,
  uploadFile,
  validateMediaFile,
  type Attachment,
  type UploadGrant,
} from '../im/attachments';
import { randomId } from '../im/protocol';

export interface PendingMedia {
  localId: string;
  file: File;
  url: string;
  progress: number;
  state: 'uploading' | 'ready' | 'error';
  error?: string;
  attachment?: Attachment;
  grant?: UploadGrant;
  controller: AbortController;
}

// AI、排队和人工模式共用上传队列，切换模式不会重新上传。
export function useMediaUpload(conversationId?: string) {
  const [items, setItems] = useState<PendingMedia[]>([]);
  const current = useRef(items);
  const publish = (next: PendingMedia[]) => { current.current = next; setItems(next); };
  const update = (id: string, change: Partial<PendingMedia>) => {
    publish(current.current.map(item => item.localId === id ? { ...item, ...change } : item));
  };
  const upload = async (item: PendingMedia) => {
    if (!conversationId) {
      update(item.localId, {
        state: 'error',
        progress: 0,
        error: '会话尚未初始化完成，请稍后重试',
      });
      return;
    }
    const controller = new AbortController();
    update(item.localId, { state: 'uploading', progress: 0, error: undefined, controller });
    try {
      const grant = item.grant ?? await initiateUpload(conversationId, item.file);
      if (controller.signal.aborted) return;
      update(item.localId, { grant });
      // 上次可能上传成功但回执丢失，先核实对象，避免重复传大文件。
      let attachment = item.grant ? await completeUpload(grant.id).catch(() => undefined) : undefined;
      if (!attachment) {
        try {
          await uploadFile(grant, item.file, value => update(item.localId, { progress: value }), controller.signal);
          attachment = await completeUpload(grant.id);
        } catch (error) {
          // 上传响应丢失时仅核实一次对象状态，成功则直接复用结果，避免重复调用 completeUpload
          attachment = await completeUpload(grant.id).catch(() => {
            throw error;
          });
        }
      }
      if (controller.signal.aborted) return;
      update(item.localId, { state: 'ready', attachment, progress: 100 });
    } catch (error) {
      if (!controller.signal.aborted) update(item.localId, { state: 'error', error: error instanceof Error ? error.message : '上传失败' });
    }
  };
  const remove = (id: string) => {
    const item = current.current.find(item => item.localId === id);
    item?.controller.abort();
    if (item) URL.revokeObjectURL(item.url);
    publish(current.current.filter(item => item.localId !== id));
  };
  const add = (files: File[]) => {
    // 会话尚未初始化时直接拒绝添加，避免附件永久卡在“上传中 0%”并锁死发送按钮。
    if (!conversationId) {
      throw new Error('会话尚未初始化完成，请稍后再试');
    }
    let imageCount = current.current.filter(item => item.file.type.startsWith('image/')).length;
    let videoCount = current.current.filter(item => item.file.type.startsWith('video/')).length;
    for (const file of files) {
      validateMediaFile(file);
      if (file.type.startsWith('image/')) imageCount += 1;
      else if (file.type.startsWith('video/')) videoCount += 1;
    }
    if (imageCount > MAX_IMAGE_COUNT) throw new Error(`每次最多添加 ${MAX_IMAGE_COUNT} 张图片`);
    if (videoCount > MAX_VIDEO_COUNT) throw new Error(`每次最多添加 ${MAX_VIDEO_COUNT} 个视频`);
    const next = files.map(file => ({ localId: randomId(), file, url: URL.createObjectURL(file), progress: 0,
      state: 'uploading' as const, controller: new AbortController() }));
    publish([...current.current, ...next]);
    next.forEach(item => void upload(item));
  };
  useEffect(() => () => {
    current.current.forEach(item => { item.controller.abort(); URL.revokeObjectURL(item.url); });
  }, []);
  return { items, add, remove, retry: (item: PendingMedia) => void upload(item),
    clear: () => current.current.slice().forEach(item => remove(item.localId)),
    ready: items.every(item => item.state === 'ready') };
}
