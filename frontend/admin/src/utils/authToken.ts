/** 短令牌存在本地。长会话是 HttpOnly Cookie，前端不能读写。 */
const ACCESS_TOKEN_KEY = 'accessToken';

export function readAccessToken(): string | null {
  if (typeof localStorage === 'undefined') {
    return null;
  }
  return localStorage.getItem(ACCESS_TOKEN_KEY);
}

export function saveAccessToken(token: string) {
  localStorage.setItem(ACCESS_TOKEN_KEY, token);
}

export function clearAccessToken() {
  if (typeof localStorage === 'undefined') {
    return;
  }
  localStorage.removeItem(ACCESS_TOKEN_KEY);
}
