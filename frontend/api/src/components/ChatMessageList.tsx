import { Message, PullToRefresh, useConfig, type MessageProps } from '@chatui/core';
import { BackBottom } from '@chatui/core/lib/components/BackBottom';
import { ConfigProvider as BackBottomConfigProvider } from '@chatui/core/lib/components/ConfigProvider';
import {
  useCallback, useImperativeHandle, useLayoutEffect, useRef, useState,
  type ComponentRef, type ReactNode, type Ref, type UIEvent,
} from 'react';

const NEW_MESSAGE_HINT_MS = 5000;
const SCROLL_TOLERANCE_PX = 2;

export interface ChatMessageListHandle {
  scrollToLatest: () => void;
}

interface ChatMessageListProps {
  ref?: Ref<ChatMessageListHandle>;
  messages: MessageProps[];
  incomingReplyCount: number;
  onRefresh?: () => Promise<void>;
  beforeMessages?: ReactNode;
  renderMessageContent: (message: MessageProps) => ReactNode;
}

function isAtBottom(element: HTMLDivElement) {
  return element.scrollHeight - element.clientHeight - element.scrollTop <= SCROLL_TOLERANCE_PX;
}

function canFollowBottom(element: HTMLDivElement, lastBottomScrollTop: number) {
  return isAtBottom(element) || element.scrollTop >= lastBottomScrollTop - SCROLL_TOLERANCE_PX;
}

function messageKey(message: MessageProps) {
  const content = message.content as { generationId?: string } | undefined;
  return content?.generationId ? `gen_${content.generationId}` : message._id;
}

export function ChatMessageList({
  ref, messages, incomingReplyCount, onRefresh, beforeMessages, renderMessageContent,
}: ChatMessageListProps) {
  const chatConfig = useConfig();
  const scrollerRef = useRef<ComponentRef<typeof PullToRefresh>>(null);
  const listRef = useRef<HTMLDivElement>(null);
  const atBottom = useRef(true);
  const lastBottomScrollTop = useRef(0);
  const previousReplyCount = useRef(incomingReplyCount);
  const hintTimer = useRef(0);
  const touchStartY = useRef<number | null>(null);
  const [backBottomCount, setBackBottomCount] = useState<number | null>(null);
  const [scrollRequest, setScrollRequest] = useState(0);

  const markAtBottom = useCallback((scrollTop: number) => {
    atBottom.current = true;
    lastBottomScrollTop.current = scrollTop;
    window.clearTimeout(hintTimer.current);
    setBackBottomCount(null);
  }, []);

  const pinToBottom = useCallback(() => {
    const scroller = scrollerRef.current;
    const wrapper = scroller?.wrapperRef.current;
    if (!scroller || !wrapper) return;
    scroller.scrollToEnd({ animated: false });
    markAtBottom(wrapper.scrollTop);
  }, [markAtBottom]);
  useImperativeHandle(ref, () => ({
    scrollToLatest: () => setScrollRequest(request => request + 1),
  }), []);

  useLayoutEffect(() => {
    // 发送后等新消息和输入框一起更新，再用新的列表高度跳到底部。
    if (scrollRequest > 0) pinToBottom();
  }, [pinToBottom, scrollRequest]);

  const scheduleBackBottom = useCallback(() => {
    window.clearTimeout(hintTimer.current);
    hintTimer.current = window.setTimeout(() => {
      setBackBottomCount(count => count === null ? null : 0);
    }, NEW_MESSAGE_HINT_MS);
  }, []);

  useLayoutEffect(() => {
    const added = incomingReplyCount - previousReplyCount.current;
    previousReplyCount.current = incomingReplyCount;
    if (added <= 0) return;
    const wrapper = scrollerRef.current?.wrapperRef.current;
    // 收到回复时，上滑可能已经改变了坐标，滚动事件还没派发。
    if (atBottom.current && wrapper && canFollowBottom(wrapper, lastBottomScrollTop.current)) {
      pinToBottom();
    } else {
      atBottom.current = false;
      setBackBottomCount(count => (count ?? 0) + added);
      scheduleBackBottom();
    }
  }, [incomingReplyCount, pinToBottom, scheduleBackBottom]);

  useLayoutEffect(() => {
    const scroller = scrollerRef.current;
    const wrapper = scroller?.wrapperRef.current;
    const list = listRef.current;
    if (!scroller || !wrapper || !list) return;
    pinToBottom();
    const observer = new ResizeObserver(() => {
      if (atBottom.current && canFollowBottom(wrapper, lastBottomScrollTop.current)) {
        pinToBottom();
      } else if (isAtBottom(wrapper)) {
        markAtBottom(wrapper.scrollTop);
      } else if (atBottom.current) {
        atBottom.current = false;
        setBackBottomCount(count => count ?? 0);
      }
    });
    observer.observe(wrapper);
    observer.observe(list);
    return () => {
      observer.disconnect();
      window.clearTimeout(hintTimer.current);
    };
  }, [markAtBottom, pinToBottom]);

  const handleScroll = (event: UIEvent<HTMLDivElement>) => {
    const wrapper = event.currentTarget;
    if (isAtBottom(wrapper)) {
      markAtBottom(wrapper.scrollTop);
      return;
    }
    // 跳底后的滚动事件可能晚于消息渲染。只要未向上滚动，继续跟到流式撑高后的新底部。
    if (atBottom.current && canFollowBottom(wrapper, lastBottomScrollTop.current)) {
      pinToBottom();
      return;
    }
    atBottom.current = false;
    if (backBottomCount) scheduleBackBottom();
    else setBackBottomCount(count => count ?? 0);
  };

  return (
    <div
      className="MessageContainer"
      onTouchStartCapture={event => {
        touchStartY.current = document.activeElement instanceof HTMLTextAreaElement
          ? event.touches[0].clientY
          : null;
      }}
      onTouchMoveCapture={event => {
        const startY = touchStartY.current;
        if (startY === null || Math.abs(event.touches[0].clientY - startY) <= 20) return;
        touchStartY.current = null;
        if (document.activeElement instanceof HTMLTextAreaElement) document.activeElement.blur();
      }}
      onTouchEndCapture={() => { touchStartY.current = null; }}
      onTouchCancelCapture={() => { touchStartY.current = null; }}
    >
      <div className="MessageContainer-before">{beforeMessages}</div>
      <PullToRefresh ref={scrollerRef} loadMoreText="查看更早的消息" onRefresh={onRefresh} onScroll={handleScroll}>
        <div className="MessageList" ref={listRef}>
          {messages.map(message => (
            <Message {...message} key={messageKey(message)} renderMessageContent={renderMessageContent} />
          ))}
        </div>
      </PullToRefresh>
      {backBottomCount !== null ? (
        <BackBottomConfigProvider {...chatConfig}>
          <BackBottom count={backBottomCount} onClick={pinToBottom} />
        </BackBottomConfigProvider>
      ) : null}
    </div>
  );
}
