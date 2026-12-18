import Chat, {
  Button,
  Card,
  ConfigProvider,
  Flex,
  Image,
  List,
  ListItem,
  Navbar,
  Notice,
  Popup,
  Tag,
  Toast,
  type MessageProps,
  type ToolbarItemProps,
} from '@chatui/core';
import { useCallback, useEffect, useMemo, useRef, useState } from 'react';
import {
  useHybridChat,
  type ChatThread,
  type UiMessage,
} from '../hooks/useHybridChat';
import {
  searchFaqSuggestions,
  type FaqSuggestionDto,
} from '../im/api';
import { MessageContent } from './MessageContent';
import { logout } from '../auth/session';
import { avatarBot, avatarStaff, avatarUser } from './media';
import { useMediaUpload } from '../hooks/useMediaUpload';
import { ChatMediaMenu } from './ChatMediaMenu';
import { ChatComposer, ChatComposerCanSend } from './ChatComposer';
import { ChatMessageList, type ChatMessageListHandle } from './ChatMessageList';

const ATTACHMENT_THUMBNAIL_SIZE = 100;
const MESSAGE_TIME_GAP_MS = 5 * 60 * 1000;

function modeTitle(mode: ChatThread['mode']) {
  if (mode === 'QUEUEING') return '正在排队';
  if (mode === 'HUMAN_AGENT') return '人工客服';
  if (mode === 'CLOSED') return '会话已结束';
  return '智能客服助手';
}

function modeDesc(mode: ChatThread['mode'], online: boolean) {
  if (!online && mode !== 'CLOSED') return '正在连接客服';
  if (mode === 'QUEUEING') return '排队中，接入后会保留刚才的对话';
  if (mode === 'HUMAN_AGENT') return '人工客服服务中';
  if (mode === 'CLOSED') return '本次会话已结束';
  return '智能助手在线';
}

export function UserChatPanel({ onLogout }: { onLogout: () => void }) {
  // 只有一场大会话。上滑 loadOlder 拉更早的记录，没有新建会话。
  const {
    active,
    online,
    hasMore,
    loadOlder,
    send,
    sendFiles,
    retrySend,
    selectFaq,
    transferring,
    transferToHuman,
    feedback,
    cacheFaqFeedback,
  } = useHybridChat();
  const messageListRef = useRef<ChatMessageListHandle>(null);
  const imageRef = useRef<HTMLInputElement>(null);
  const videoRef = useRef<HTMLInputElement>(null);
  const [mediaTarget, setMediaTarget] = useState<HTMLElement | null>(null);
  const [noticeOpen, setNoticeOpen] = useState(true);
  const media = useMediaUpload(active?.key);
  const pendingFiles = media.items;
  const [previewId, setPreviewId] = useState<string | null>(null);
  const previewImage = pendingFiles.find(item => item.localId === previewId);
  const [composerText, setComposerText] = useState('');
  const [faqSuggestions, setFaqSuggestions] = useState<FaqSuggestionDto[]>([]);
  const suggestionSeq = useRef(0);
  const [tip, setTip] = useState<{
    key: number;
    content: string;
    type?: 'success' | 'error';
  } | null>(null);
  const clearTip = useCallback((key: number) => {
    setTip((current) => (current?.key === key ? null : current));
  }, []);

  const showToast = useCallback((content: string, type?: 'success' | 'error') => {
    setTip({ key: Date.now(), content, type });
  }, []);

  const transferringLock = useRef(false);
  const handleTransfer = useCallback(async () => {
    if (transferringLock.current) return;
    transferringLock.current = true;
    try {
      const ok = await transferToHuman();
      showToast(ok ? '正在为您转接人工客服' : '暂时无法转接', ok ? 'success' : 'error');
    } finally {
      transferringLock.current = false;
    }
  }, [showToast, transferToHuman]);

  const mode = active?.mode ?? 'AI_AGENT';
  const modeIsAi = mode === 'AI_AGENT';

  const ask = useCallback((text: string) => {
    if (mode === 'CLOSED') {
      showToast('会话已结束');
      return;
    }
    if (send(text)) messageListRef.current?.scrollToLatest();
  }, [mode, send, showToast]);

  const chooseFaq = useCallback((question: string, faqId: string) => {
    if (selectFaq(question, faqId)) messageListRef.current?.scrollToLatest();
  }, [selectFaq]);

  const chatMessageCache = useRef(new WeakMap<UiMessage, MessageProps>());
  const welcomeMessage = useMemo<MessageProps>(() => ({
    _id: 'sys-welcome',
    type: 'system',
    content: { text: '智能客服助手 为您服务' },
  }), []);

  const messages = useMemo<MessageProps[]>(() => {
    if (!active) return [];
    const cache = chatMessageCache.current;
    const toChatMessage = (message: UiMessage, hasTime: boolean): MessageProps => {
      const cached = cache.get(message);
      if (cached && cached.hasTime === hasTime) return cached;
      let created: MessageProps;
      if (message.role === 'system') {
        created = {
          _id: message.id,
          type: 'system',
          position: 'center',
          createdAt: message.timestamp,
          hasTime: false,
          content: {
            text: message.content,
            action: message.content.includes('排队')
              ? {
                  text: '排队说明',
                  onClick: () => showToast('接入后会保留刚才的对话'),
                }
              : undefined,
          },
        };
      } else {
        const user =
          message.role === 'user'
            ? { name: '我', avatar: avatarUser, avatarAlt: '用户头像' }
            : message.role === 'staff'
              ? { name: '人工客服', avatar: avatarStaff, avatarAlt: '人工客服头像' }
              : { name: '智能助手', avatar: avatarBot, avatarAlt: '智能助手头像' };
        created = {
          _id: message.id,
          type: message.role,
          position: message.role === 'user' ? 'right' : 'left',
          createdAt: message.timestamp,
          hasTime,
          user,
          content: message,
        };
      }
      cache.set(message, created);
      return created;
    };

    const next: MessageProps[] = [];
    if (active.messages.every((message) => message.role !== 'user')) {
      next.push(welcomeMessage);
    }
    let lastShownAt: number | null = null;
    for (const message of active.messages) {
      if (message.role === 'system') {
        next.push(toChatMessage(message, false));
        continue;
      }
      const hasTime = lastShownAt === null || message.timestamp - lastShownAt >= MESSAGE_TIME_GAP_MS;
      if (hasTime) {
        lastShownAt = message.timestamp;
      }
      next.push(toChatMessage(message, hasTime));
    }
    return next;
  }, [active, showToast, welcomeMessage]);

  const retryQuestions = useMemo(() => {
    const map = new Map<string, string>();
    if (!active) return map;
    let latestUserText = '';
    for (const item of active.messages) {
      if (item.role === 'user') {
        // 媒体需要原附件才能重试，不将其错误回复关联到此前的文本问题。
        latestUserText = item.attachments?.length ? '' : item.content.trim();
      } else if (item.role === 'ai' && latestUserText) {
        map.set(item.id, latestUserText);
      }
    }
    return map;
  }, [active]);

  const renderMessageContent = useCallback((msg: MessageProps) => {
    const message = msg.content as UiMessage;
    if (!message?.role) return null;
    return (
      <MessageContent
        message={message}
        allowTransfer={modeIsAi}
        transferring={transferring}
        retryQuestion={retryQuestions.get(message.id)}
        onTransfer={handleTransfer}
        onToast={showToast}
        onAsk={ask}
        onRetry={retrySend}
        onSelectFaq={chooseFaq}
        onFeedback={feedback}
        onFaqFeedbackSaved={cacheFaqFeedback}
      />
    );
  }, [
    ask,
    cacheFaqFeedback,
    chooseFaq,
    feedback,
    handleTransfer,
    modeIsAi,
    retryQuestions,
    retrySend,
    showToast,
    transferring,
  ]);

  // 输入停顿 500ms 后，在全部词条里做一次联想；新输入会取消上一次请求
  useEffect(() => {
    const key = active?.key;
    const keyword = composerText.trim();
    if (!key || active?.mode !== 'AI_AGENT' || !keyword) {
      suggestionSeq.current += 1;
      setFaqSuggestions([]);
      return;
    }
    const seq = suggestionSeq.current + 1;
    suggestionSeq.current = seq;
    const timer = window.setTimeout(() => {
      void searchFaqSuggestions(key, keyword, 6)
        .then((rows) => {
          if (suggestionSeq.current === seq) setFaqSuggestions(rows);
        })
        .catch(() => {
          if (suggestionSeq.current === seq) setFaqSuggestions([]);
        });
    }, 500);
    return () => window.clearTimeout(timer);
  }, [composerText, active?.key, active?.mode]);

  const previousMode = useRef(active?.mode);
  useEffect(() => {
    const previous = previousMode.current;
    previousMode.current = active?.mode;
    if (previous !== 'HUMAN_AGENT' && active?.mode === 'HUMAN_AGENT' && document.hidden) {
      if (!('Notification' in window) || Notification.permission !== 'granted') return;
      new Notification('客服已接入', { body: '人工客服已开始为您服务' });
    }
  }, [active?.mode]);

  // 助手会话才展示词条；进入人工后不再联想
  useEffect(() => {
    if (active?.mode !== 'AI_AGENT') setFaqSuggestions([]);
  }, [active?.mode]);

  if (!active) {
    return (
      <Chat
        wideBreakpoint="0px"
        navbar={{ title: '智能客服助手', desc: '正在打开对话', align: 'left' }}
        messages={[]}
        renderMessageContent={() => null}
        placeholder="正在打开对话"
        onSend={() => undefined}
      />
    );
  }

  const addFiles = (files: File[]) => {
    try { media.add(files); }
    catch (error) { showToast(error instanceof Error ? error.message : '添加失败', 'error'); }
  };

  const sendSelectedMedia = (files: File[]) => {
    if (!files.length) return;
    if (mode === 'CLOSED') {
      showToast('会话已结束');
      return;
    }
    try {
      if (sendFiles(files)) messageListRef.current?.scrollToLatest();
    } catch (error) {
      showToast(error instanceof Error ? error.message : '发送失败', 'error');
    }
  };

  const canSend = active.historyReady && mode !== 'CLOSED' && media.ready
    && (Boolean(composerText.trim()) || pendingFiles.length > 0);

  const sendPending = (text: string) => {
    if (!canSend) return false;
    const attachments = pendingFiles.flatMap(item => item.attachment ? [item.attachment] : []);
    const images = attachments.filter(file => file.mime.startsWith('image/'));
    const videos = attachments.filter(file => file.mime.startsWith('video/'));
    // 图片和视频各发一条，服务端才能按消息类型选模型。说明文字跟第一条走。
    let sent: boolean;
    if (images.length > 0 && videos.length > 0) {
      const imageSent = send(text, { attachments: images });
      const videoSent = send('', { attachments: videos });
      sent = imageSent || videoSent;
    } else {
      sent = send(text, { attachments });
    }
    if (sent) {
      messageListRef.current?.scrollToLatest();
      media.clear();
    }
    return sent;
  };

  return (
    <ChatComposerCanSend.Provider value={canSend}>
      <ConfigProvider locale="zh-CN" colorScheme="light">
        <div className="ChatApp">
          <Navbar
            title={modeTitle(mode)}
            desc={modeDesc(mode, online)}
            align="left"
            rightContent={[
              {
                icon: 'sign-out',
                'aria-label': '退出登录',
                onClick: () => {
                  void logout().finally(onLogout);
                },
              },
            ]}
          />
          <ChatMessageList
            key={active.key}
            ref={messageListRef}
            messages={messages}
            incomingReplyCount={active.incomingReplyCount ?? 0}
            onRefresh={hasMore ? loadOlder : undefined}
            beforeMessages={noticeOpen ? (
              <Notice
                content="客服工作时间 9:00–22:00，非工作时间由智能助手接待"
                onClose={() => setNoticeOpen(false)}
              />
            ) : null}
            renderMessageContent={renderMessageContent}
          />
          <div className="ChatFooter">
            {modeIsAi && faqSuggestions.length > 0 ? (
              <div className="cs-faq-picker" role="listbox" aria-label="匹配到的问题">
                <Card fluid className="cs-faq-picker-card">
                  <List>
                    {faqSuggestions.map((item) => (
                      <ListItem
                        key={item.faq_id}
                        content={(
                          <span className="cs-faq-question">
                            {item.question}
                            {item.product ? <span className="cs-faq-product">{item.product}</span> : null}
                          </span>
                        )}
                        rightIcon="chevron-right"
                        onClick={() => {
                          setFaqSuggestions([]);
                          setComposerText('');
                          chooseFaq(item.question, item.faq_id);
                        }}
                      />
                    ))}
                  </List>
                </Card>
              </div>
            ) : null}
            {pendingFiles.length > 0 ? (
              <div className="QuickReplies">
                <Flex className="ScrollView-inner" wrap="wrap" role="list" aria-label="待发送附件">
                  {pendingFiles.map(item => (
                    <Flex key={item.localId} align="center" role="listitem" title={item.error || item.file.name}>
                      {item.file.type.startsWith('image/')
                        ? <AttachmentImageThumbnail
                            src={item.url}
                            name={item.file.name}
                            onPreview={() => setPreviewId(item.localId)}
                          />
                        : <Tag>视频</Tag>}
                      {item.state === 'uploading' ? <Tag>上传中 {Math.round(item.progress)}%</Tag> : null}
                      {item.state === 'error' ? (
                        <Button size="sm" variant="text" icon="refresh" onClick={() => media.retry(item)}>
                          上传失败，重试
                        </Button>
                      ) : null}
                      <Button
                        size="sm"
                        variant="text"
                        icon="close"
                        aria-label={`移除 ${item.file.name}`}
                        onClick={() => media.remove(item.localId)}
                      />
                    </Flex>
                  ))}
                </Flex>
              </div>
            ) : null}
            <ChatComposer
              text={composerText}
              placeholder={
                mode === 'QUEUEING'
                  ? '排队中也可以先留言'
                  : mode === 'CLOSED'
                    ? '会话已结束'
                    : '请输入您的问题'
              }
              toolbar={[
                { type: 'media', title: '添加图片或视频', icon: 'plus' },
              ]}
              onToolbarClick={(item: ToolbarItemProps, event) => {
                if (item.type === 'media') {
                  const target = event.currentTarget as HTMLElement;
                  setMediaTarget(current => current === target ? null : target);
                } else {
                  setMediaTarget(null);
                }
              }}
              onFocus={() => setMediaTarget(null)}
              onChange={setComposerText}
              onImageSend={async (file: File) => addFiles([file])}
              onSend={(_type, content) => {
                if (!sendPending(content)) return;
                setFaqSuggestions([]);
                setComposerText('');
              }}
            />
          </div>
        </div>
      </ConfigProvider>
      <ChatMediaMenu target={mediaTarget} onClose={() => setMediaTarget(null)}
        onImage={() => imageRef.current?.click()} onVideo={() => videoRef.current?.click()} />
      <input
        ref={imageRef}
        className="cs-hidden"
        type="file"
        accept="image/jpeg,image/png,image/gif,image/webp"
        multiple
        onChange={(event) => {
          sendSelectedMedia(Array.from(event.target.files ?? []));
          event.target.value = '';
        }}
      />
      <input
        ref={videoRef}
        className="cs-hidden"
        type="file"
        accept="video/mp4,video/webm,video/quicktime"
        onChange={(event) => {
          sendSelectedMedia(Array.from(event.target.files ?? []));
          event.target.value = '';
        }}
      />
      {previewImage && (
        <AttachmentImagePreview
          src={previewImage.url}
          name={previewImage.file.name}
          onClose={() => setPreviewId(null)}
        />
      )}
      {tip ? (
        <TipToast
          key={tip.key}
          tipKey={tip.key}
          content={tip.content}
          type={tip.type}
          onClear={clearTip}
        />
      ) : null}
    </ChatComposerCanSend.Provider>
  );
}

function AttachmentImageThumbnail({ src, name, onPreview }: { src: string; name: string; onPreview: () => void }) {
  const [size, setSize] = useState({ width: ATTACHMENT_THUMBNAIL_SIZE, height: ATTACHMENT_THUMBNAIL_SIZE });

  return (
    <Button variant="text" size="sm" aria-haspopup="dialog" aria-label={`预览 ${name}`} onClick={onPreview}>
      <Image
        src={src}
        alt={name}
        width={size.width}
        height={size.height}
        onLoad={event => {
          const { naturalWidth, naturalHeight } = event.currentTarget;
          const longerSide = Math.max(naturalWidth, naturalHeight);
          if (!longerSide) return;
          const scale = ATTACHMENT_THUMBNAIL_SIZE / longerSide;
          setSize({
            width: Math.max(1, Math.round(naturalWidth * scale)),
            height: Math.max(1, Math.round(naturalHeight * scale)),
          });
        }}
      />
    </Button>
  );
}

function AttachmentImagePreview({ src, name, onClose }: { src: string; name: string; onClose: () => void }) {
  useEffect(() => {
    const dismiss = (event: KeyboardEvent) => {
      if (event.key === 'Escape') onClose();
    };
    window.addEventListener('keydown', dismiss);
    return () => window.removeEventListener('keydown', dismiss);
  }, [onClose]);

  return (
    <Popup active title="图片预览" showClose onClose={onClose}>
      <Flex justify="center">
        <Image src={src} alt={name} fluid />
      </Flex>
    </Popup>
  );
}

function TipToast({
  tipKey,
  content,
  type,
  onClear,
}: {
  tipKey: number;
  content: string;
  type?: 'success' | 'error';
  onClear: (key: number) => void;
}) {
  const handleUnmount = useCallback(() => {
    onClear(tipKey);
  }, [onClear, tipKey]);
  return <Toast content={content} type={type} onUnmount={handleUnmount} />;
}

