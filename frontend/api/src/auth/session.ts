/**
 * 客户长短令牌。
 * 短令牌放在本地，每次请求放进 Authorization。
 * 长令牌在 HttpOnly Cookie 里，页面脚本读不到，只在刷新和退出时由浏览器带上。
 */

const ACCESS_TOKEN = 'cs_access_token';
const USER_ID = 'cs_user_id';
const USERNAME = 'cs_username';
const EXPIRES_AT = 'cs_expires_at';

interface ApiBody<T> {
  code?: string;
  msg?: string;
  data?: T;
}

interface LoginDto {
  user_id: string;
  username: string;
  access_token: string;
  expires_at: number;
}

interface RefreshDto {
  access_token: string;
  expires_at: number;
}

export interface CustomerAccount {
  accessToken: string;
  userId: string;
  username: string;
  expiresAt: number;
}

export class AuthError extends Error {
  status: number;

  constructor(message: string, status: number) {
    super(message);
    this.status = status;
  }
}

let refreshing: Promise<CustomerAccount | null> | null = null;
let onUnauthorized: (() => void) | null = null;

/** 短令牌失效且长令牌也换不出来时，页面回到登录。 */
export function setUnauthorizedHandler(handler: () => void) {
  onUnauthorized = handler;
}

export function notifyUnauthorized() {
  clearAccount();
  onUnauthorized?.();
}

export function readAccount(): CustomerAccount | null {
  const accessToken = localStorage.getItem(ACCESS_TOKEN);
  const userId = localStorage.getItem(USER_ID) || '';
  const username = localStorage.getItem(USERNAME) || '';
  const expiresAt = Number(localStorage.getItem(EXPIRES_AT) || 0);
  if (!accessToken || expiresAt <= Date.now() + 5000) return null;
  return { accessToken, userId, username, expiresAt };
}

export function hasFreshAccount() {
  return readAccount() != null;
}

function saveAccount(account: CustomerAccount) {
  // 1. 短令牌只留在本地。旧的访客键不再使用
  localStorage.setItem(ACCESS_TOKEN, account.accessToken);
  localStorage.setItem(USER_ID, account.userId);
  localStorage.setItem(USERNAME, account.username);
  localStorage.setItem(EXPIRES_AT, String(account.expiresAt));
  localStorage.removeItem('cs_visitor_key');
}

function clearAccount() {
  localStorage.removeItem(ACCESS_TOKEN);
  localStorage.removeItem(USER_ID);
  localStorage.removeItem(USERNAME);
  localStorage.removeItem(EXPIRES_AT);
}

async function readBody<T>(response: Response): Promise<T> {
  const body = (await response.json().catch(() => ({}))) as ApiBody<T>;
  if (response.status === 401 || body.code === 'B0002') {
    throw new AuthError(body.msg || '请先登录', 401);
  }
  if (!response.ok || body.code !== '0000' || body.data === undefined) {
    throw new AuthError(body.msg || '请求失败', response.status);
  }
  return body.data;
}

/** 没有这个用户名会由服务端注册。长令牌写在 Cookie，这里只收短令牌。 */
export async function login(username: string, password: string): Promise<CustomerAccount> {
  const response = await fetch('/api/client/login/account', {
    method: 'POST',
    credentials: 'include',
    headers: { 'Content-Type': 'application/json' },
    body: JSON.stringify({ username, password }),
  });
  const data = await readBody<LoginDto>(response);
  const account: CustomerAccount = {
    accessToken: data.access_token,
    userId: data.user_id,
    username: data.username,
    expiresAt: data.expires_at,
  };
  saveAccount(account);
  return account;
}

/**
 * 用 Cookie 里的长令牌换一张新短令牌。
 * 多个请求一起 401 时只换一次。换失败返回 null，不把 7 天往后推。
 */
export function refreshAccessToken(): Promise<CustomerAccount | null> {
  if (!refreshing) {
    refreshing = doRefresh().finally(() => {
      refreshing = null;
    });
  }
  return refreshing;
}

async function doRefresh(): Promise<CustomerAccount | null> {
  const response = await fetch('/api/client/login/refresh', {
    method: 'POST',
    credentials: 'include',
  });
  if (response.status === 401) {
    clearAccount();
    return null;
  }
  try {
    const data = await readBody<RefreshDto>(response);
    const previous = readAccount();
    const account: CustomerAccount = {
      accessToken: data.access_token,
      userId: previous?.userId || localStorage.getItem(USER_ID) || '',
      username: previous?.username || localStorage.getItem(USERNAME) || '',
      expiresAt: data.expires_at,
    };
    saveAccount(account);
    return account;
  } catch (error) {
    if (error instanceof AuthError && error.status === 401) {
      clearAccount();
      return null;
    }
    throw error;
  }
}

/** 退出删服务端会话，并清掉本地短令牌。 */
export async function logout() {
  try {
    await fetch('/api/client/login/outLogin', {
      method: 'POST',
      credentials: 'include',
    });
  } finally {
    clearAccount();
  }
}

/** 拿到还能用的短令牌。本地过期就用长令牌换一次。 */
export async function ensureAccess(): Promise<CustomerAccount> {
  const cached = readAccount();
  if (cached) return cached;
  const refreshed = await refreshAccessToken();
  if (!refreshed) {
    notifyUnauthorized();
    throw new AuthError('请先登录', 401);
  }
  return refreshed;
}
