import { customerFetch } from './api';

export const MEDIA_TYPES = [
  'image/jpeg',
  'image/png',
  'image/gif',
  'image/webp',
  'video/mp4',
  'video/webm',
  'video/quicktime',
];

export const MAX_IMAGE_COUNT = 10;
export const MAX_VIDEO_COUNT = 1;

export function validateMediaFile(file: File) {
  const limit = file.type.startsWith('image/') ? 20 : 200;
  if (!MEDIA_TYPES.includes(file.type) || file.size <= 0 || file.size > limit * 1024 * 1024) {
    throw new Error('请选择 20MB 内的 JPG、PNG、GIF、WebP 图片，或 200MB 内的 MP4、WebM、MOV 视频');
  }
}

export interface Attachment {
  id: string;
  name: string;
  mime: string;
  size: number;
  /** 本页直发消息持有的本地对象预览地址，服务端消息不带该字段 */
  previewUrl?: string;
  /** 乐观占位与服务端确认合并期间保持稳定的渲染键 */
  localKey?: string;
}

export interface UploadGrant {
  id: string;
  key: string;
  token: string;
  uploadUrl: string;
}

export function initiateUpload(conversationId: string, file: File) {
  return customerFetch<UploadGrant>(`/api/client/im/conversations/${conversationId}/attachments`, {
    method: 'POST', body: JSON.stringify({ name: file.name, mime: file.type, size: file.size }),
  });
}

export function completeUpload(id: string) {
  return customerFetch<Attachment>(`/api/client/im/attachments/${id}/complete`, { method: 'POST' });
}

export function attachmentUrl(id: string) {
  return customerFetch<string>(`/api/client/im/attachments/${id}/url`);
}

// 媒体直传不携带本站登录令牌，七牛云只收到受限上传凭证。
export function uploadFile(grant: UploadGrant, file: File, progress: (value: number) => void, signal: AbortSignal) {
  return new Promise<void>((resolve, reject) => {
    const xhr = new XMLHttpRequest();
    xhr.open('POST', grant.uploadUrl);
    xhr.upload.onprogress = event => { if (event.lengthComputable) progress(Math.round(event.loaded / event.total * 100)); };
    const abort = () => xhr.abort();
    signal.addEventListener('abort', abort, { once: true });
    xhr.onloadend = () => signal.removeEventListener('abort', abort);
    xhr.onload = () => xhr.status >= 200 && xhr.status < 300 ? resolve() : reject(new Error('文件上传失败'));
    xhr.onerror = () => reject(new Error('文件上传失败，请检查网络'));
    xhr.onabort = () => reject(new Error('上传已取消'));
    const form = new FormData();
    form.append('key', grant.key);
    form.append('token', grant.token);
    form.append('file', file);
    if (signal.aborted) { reject(new Error('上传已取消')); return; }
    xhr.send(form);
  });
}
