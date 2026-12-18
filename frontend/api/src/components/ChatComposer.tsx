import { Button, IconButton, Input } from '@chatui/core';
import type { ComposerProps } from '@chatui/core/lib/components/Composer';
import { createContext, useContext } from 'react';

export const ChatComposerCanSend = createContext(false);

// ChatUI 默认要求输入框有文字。待发附件也可以启用同一个发送按钮。
export function ChatComposer({
  text = '', placeholder, toolbar, onToolbarClick, onFocus, onBlur, onChange, onImageSend, onSend,
}: ComposerProps) {
  const canSend = useContext(ChatComposerCanSend);

  const send = () => {
    if (canSend) onSend('text', text);
  };

  return (
    <div className="Composer Composer--lg">
      {toolbar?.map(item => (
        <div className="Composer-actions" key={item.type}>
          <IconButton
            size="lg"
            icon={item.icon}
            aria-label={item.title}
            onClick={event => onToolbarClick?.(item, event)}
          />
        </div>
      ))}
      <div className="Composer-inputWrap">
        <Input
          className="Composer-input"
          multiline
          rows={1}
          autoSize
          enterKeyHint="send"
          value={text}
          placeholder={placeholder}
          onFocus={onFocus}
          onBlur={onBlur}
          onChange={onChange}
          onPaste={event => {
            if (!onImageSend) return;
            const image = Array.from(event.clipboardData.items)
              .find(item => item.kind === 'file' && item.type.startsWith('image/'))?.getAsFile();
            if (!image) return;
            event.preventDefault();
            void onImageSend(image);
          }}
          onKeyDown={event => {
            if (event.key !== 'Enter' || event.shiftKey || event.nativeEvent.isComposing || event.keyCode === 229) return;
            event.preventDefault();
            if (!event.repeat) send();
          }}
        />
      </div>
      <div className="Composer-actions" data-action="send">
        <Button
          className="Composer-sendBtn"
          color="primary"
          disabled={!canSend}
          onMouseDown={event => event.preventDefault()}
          onClick={send}
        >
          发送
        </Button>
      </div>
    </div>
  );
}
