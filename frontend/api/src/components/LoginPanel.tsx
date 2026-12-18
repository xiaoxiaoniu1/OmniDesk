import { FormEvent, useState } from 'react';
import { AuthError, login } from '../auth/session';
import './login-panel.css';

/**
 * 客户登录。没有这个用户名时，服务端会注册并进入会话，页面不说明这件事。
 */
export function LoginPanel({ onSuccess }: { onSuccess: () => void }) {
  const [username, setUsername] = useState('');
  const [password, setPassword] = useState('');
  const [loading, setLoading] = useState(false);
  const [error, setError] = useState('');
  const [invalid, setInvalid] = useState<'username' | 'password' | ''>('');

  const submit = async (event: FormEvent) => {
    event.preventDefault();
    if (loading) return;
    const name = username.trim();
    // 1. 先挡掉明显填错的，少打一次接口
    if (name.length < 2) {
      setInvalid('username');
      setError('用户名至少 2 位');
      return;
    }
    if (password.length < 6 || password.length > 64) {
      setInvalid('password');
      setError('密码长度为 6 到 64 位');
      return;
    }
    setLoading(true);
    setError('');
    setInvalid('');
    try {
      // 2. 服务端没有这个用户名会注册，有则核对密码
      await login(name, password);
      onSuccess();
    } catch (err) {
      setInvalid('');
      setError(err instanceof AuthError || err instanceof Error ? err.message : '登录失败');
    } finally {
      setLoading(false);
    }
  };

  return (
    <main className="cs-login">
      <div className="cs-login__visual">
        <span className="cs-login__brand">OmniDesk</span>
        <svg className="cs-login__illustration" viewBox="0 0 600 500" aria-hidden="true" focusable="false">
          <defs>
            <linearGradient id="login-plane-upper" x1="87" y1="83" x2="480" y2="190" gradientUnits="userSpaceOnUse">
              <stop stopColor="#6b91ed" />
              <stop offset="1" stopColor="#6087e6" />
            </linearGradient>
            <linearGradient id="login-plane-lower" x1="168" y1="225" x2="506" y2="218" gradientUnits="userSpaceOnUse">
              <stop stopColor="#b8c9f2" />
              <stop offset="0.48" stopColor="#86a4eb" />
              <stop offset="1" stopColor="#658ce8" />
            </linearGradient>
            <linearGradient id="login-plane-fold" x1="146" y1="217" x2="204" y2="209" gradientUnits="userSpaceOnUse">
              <stop stopColor="#b9cbf5" />
              <stop offset="1" stopColor="#8ba9ed" />
            </linearGradient>
            <linearGradient id="login-plane-paper" x1="179" y1="175" x2="448" y2="56" gradientUnits="userSpaceOnUse">
              <stop stopColor="#fafbf6" />
              <stop offset="1" stopColor="#e9f0ef" />
            </linearGradient>
            <linearGradient id="login-plane-trail" x1="32" y1="330" x2="203" y2="230" gradientUnits="userSpaceOnUse">
              <stop stopColor="#a8c2f3" stopOpacity="0" />
              <stop offset="1" stopColor="#9bb8ef" stopOpacity="0.7" />
            </linearGradient>
            <radialGradient id="login-plane-shadow">
              <stop stopColor="#6788bf" stopOpacity="0.3" />
              <stop offset="0.55" stopColor="#6788bf" stopOpacity="0.12" />
              <stop offset="1" stopColor="#6788bf" stopOpacity="0" />
            </radialGradient>
          </defs>
          <ellipse className="cs-login__shadow" cx="300" cy="405" rx="190" ry="27" fill="url(#login-plane-shadow)" />
          <g className="cs-login__trails" fill="url(#login-plane-trail)">
            <path d="M73 295 204 228 109 282Z" />
            <path d="M28 345 153 281 98 316Z" />
          </g>
          <g className="cs-login__plane">
            <path d="M87 83 480 55 159 226Z" fill="url(#login-plane-upper)" />
            <path d="M480 55 506 378 159 226Z" fill="url(#login-plane-lower)" />
            <path d="M159 226 421 85 177 214Z" fill="#214ebd" />
            <path d="M142 217 191 198 207 206 159 234Z" fill="url(#login-plane-fold)" />
            <path d="M179 175 448 56 225 210Z" fill="url(#login-plane-paper)" />
            <path d="M448 56 480 55 506 378" fill="none" stroke="#aac1f4" strokeOpacity="0.55" strokeWidth="1.5" />
          </g>
        </svg>
      </div>
      <section className="cs-login__plate" aria-labelledby="login-title">
        <form className="cs-login__form" onSubmit={(event) => void submit(event)} noValidate>
          <header className="cs-login__header">
            <h1 id="login-title" className="cs-login__title">
              智能客服
            </h1>
            <p className="cs-login__description">支持实时咨询与自动回复，转人工时保留对话记录。</p>
          </header>
          <div className="cs-login__field">
            <label htmlFor="login-username">用户名</label>
            <input
              id="login-username"
              name="username"
              value={username}
              placeholder="请输入用户名"
              maxLength={32}
              autoComplete="username"
              autoCapitalize="none"
              autoCorrect="off"
              spellCheck={false}
              aria-invalid={invalid === 'username'}
              aria-describedby={error ? 'login-error' : undefined}
              onChange={(event) => setUsername(event.target.value)}
            />
          </div>
          <div className="cs-login__field">
            <label htmlFor="login-password">密码</label>
            <input
              id="login-password"
              name="password"
              type="password"
              value={password}
              placeholder="请输入密码"
              maxLength={64}
              autoComplete="current-password"
              aria-invalid={invalid === 'password'}
              aria-describedby={error ? 'login-error' : undefined}
              onChange={(event) => setPassword(event.target.value)}
            />
          </div>
          {error ? (
            <p id="login-error" className="cs-login__error" role="alert">
              {error}
            </p>
          ) : null}
          <button className="cs-login__submit" type="submit" disabled={loading} aria-busy={loading}>
            {loading ? '正在登录' : '登录'}
          </button>
        </form>
      </section>
    </main>
  );
}
