import { Button } from '@chatui/core';
import { useEffect, useRef } from 'react';
import { createPortal } from 'react-dom';
import './chat-media-menu.css';

interface ChatMediaMenuProps {
  target: HTMLElement | null;
  onClose: () => void;
  onImage: () => void;
  onVideo: () => void;
}

// 附件入口在输入框下方展开，图标沿用已确认的 18px 尺寸。
export function ChatMediaMenu({ target, onClose, onImage, onVideo }: ChatMediaMenuProps) {
  const menu = useRef<HTMLDivElement>(null);
  useEffect(() => {
    if (!target) return;
    const dismiss = (event: PointerEvent) => {
      const node = event.target as Node;
      if (!target.contains(node) && !menu.current?.contains(node)) onClose();
    };
    const keydown = (event: KeyboardEvent) => { if (event.key === 'Escape') onClose(); };
    target.classList.add('cs-media-trigger-open');
    target.setAttribute('aria-expanded', 'true');
    target.setAttribute('aria-controls', 'chat-media-panel');
    document.addEventListener('pointerdown', dismiss);
    document.addEventListener('keydown', keydown);
    return () => {
      target.classList.remove('cs-media-trigger-open');
      target.setAttribute('aria-expanded', 'false');
      target.removeAttribute('aria-controls');
      document.removeEventListener('pointerdown', dismiss);
      document.removeEventListener('keydown', keydown);
    };
  }, [target, onClose]);
  const footer = target?.closest('.ChatFooter');
  if (!target || !footer) return null;
  return createPortal(
    <div ref={menu} id="chat-media-panel" className="cs-media-panel" role="region" aria-label="选择附件类型">
      <div className="cs-media-entry">
        <Button className="cs-media-option" variant="text" aria-label="上传图片" title="图片" onClick={() => { onImage(); onClose(); }}>
          <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="#4c667e" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
            <rect width="18" height="18" x="3" y="3" rx="2" ry="2" />
            <circle cx="9" cy="9" r="2" />
            <path d="m21 15-3.086-3.086a2 2 0 0 0-2.828 0L6 21" />
          </svg>
        </Button>
        <span className="cs-media-caption">图片</span>
      </div>
      <div className="cs-media-entry">
        <Button className="cs-media-option" variant="text" aria-label="上传视频" title="视频" onClick={() => { onVideo(); onClose(); }}>
          <svg width="18" height="18" viewBox="0 0 24 24" fill="none" stroke="#4c667e" strokeWidth="2" strokeLinecap="round" strokeLinejoin="round" aria-hidden="true">
            <path d="m16 13 5.223 3.482a.5.5 0 0 0 .777-.416V7.87a.5.5 0 0 0-.752-.432L16 10.5" />
            <rect x="2" y="6" width="14" height="12" rx="2" />
          </svg>
        </Button>
        <span className="cs-media-caption">视频</span>
      </div>
    </div>, footer,
  );
}
