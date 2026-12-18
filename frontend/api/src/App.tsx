import { Loading } from '@chatui/core';
import { useEffect, useState } from 'react';
import { hasFreshAccount, refreshAccessToken, setUnauthorizedHandler } from './auth/session';
import { SupportLobby } from './components/SupportLobby';
import { LoginPanel } from './components/LoginPanel';
import { UserChatPanel } from './components/UserChatPanel';

type Phase = 'checking' | 'login' | 'lobby' | 'chat';

/**
 * 先确认长短令牌。有效就进智能客服介绍页，从那里进入对话。
 * 都没有就停在登录页。
 */
export default function App() {
  const [phase, setPhase] = useState<Phase>('checking');

  useEffect(() => {
    // 1. 聊天过程中短令牌和长令牌都失效时，回到登录
    setUnauthorizedHandler(() => setPhase('login'));
    if (hasFreshAccount()) {
      setPhase('lobby');
      return;
    }
    let cancelled = false;
    // 2. 本地短令牌过了，Cookie 里的长令牌可能还在
    refreshAccessToken()
      .then((account) => {
        if (!cancelled) setPhase(account ? 'lobby' : 'login');
      })
      .catch(() => {
        if (!cancelled) setPhase('login');
      });
    return () => {
      cancelled = true;
    };
  }, []);

  if (phase === 'checking') return <Loading tip="正在确认登录" />;
  if (phase === 'login') return <LoginPanel onSuccess={() => setPhase('lobby')} />;
  if (phase === 'lobby') return <SupportLobby onEnter={() => setPhase('chat')} />;
  return <UserChatPanel onLogout={() => setPhase('login')} />;
}
