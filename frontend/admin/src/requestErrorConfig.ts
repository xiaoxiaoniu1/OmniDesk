import type { RequestOptions } from '@@/plugin-request/request';
import type { RequestConfig } from '@umijs/max';
import { getIntl } from '@umijs/max';
import { message, notification } from 'antd';
import axios from 'axios';
import {
  clearAccessToken,
  readAccessToken,
  saveAccessToken,
} from '@/utils/authToken';

// 错误处理方案： 错误类型
enum ErrorShowType {
  SILENT = 0,
  WARN_MESSAGE = 1,
  ERROR_MESSAGE = 2,
  NOTIFICATION = 3,
  REDIRECT = 9,
}
// 与后端约定的响应数据格式
interface ResponseStructure {
  success: boolean;
  data: unknown;
  errorCode?: number;
  errorMessage?: string;
  showType?: ErrorShowType;
}

/** 多个请求同时 401 时只刷新一次，避免把同一张长会话换掉好几次。 */
let refreshing: Promise<string | null> | null = null;

/** 统一校验后端 code/msg/data 业务响应，非 0000 统一转为 BizError。 */
function validateBusinessResponse<T extends { data?: unknown }>(response: T): T {
  const data = response?.data as { code?: string; msg?: string } | undefined;
  // 1. 没有 code 的旧响应继续走原来的 success 判断
  if (!data || typeof data.code !== 'string') {
    return response;
  }
  // 2. 非 0000 当成业务错误，交给现有 errorHandler 弹 msg
  if (data.code !== '0000') {
    const error: any = new Error(data.msg || '请求失败');
    error.name = 'BizError';
    error.info = {
      errorCode: data.code,
      errorMessage: data.msg,
      showType: ErrorShowType.ERROR_MESSAGE,
      data,
    };
    throw error;
  }
  return response;
}

/** 工作台 IM 也走这一次刷新。两处同时刷新会把同一张长会话换掉。 */
export function refreshAccessToken() {
  if (!refreshing) {
    refreshing = axios
      .post('/api/login/refresh', null, {
        baseURL: process.env.UMI_APP_API_BASE_URL || '',
        withCredentials: true,
      })
      .then((res) => {
        // 1. 刷新接口走统一外壳，成功码是字符串 0000
        const token = res.data?.data?.accessToken;
        if (res.data?.code !== '0000' || !token) {
          return null;
        }
        // 2. 换到的新短令牌覆盖本地旧的
        saveAccessToken(token);
        return token as string;
      })
      .catch(() => null)
      .finally(() => {
        refreshing = null;
      });
  }
  return refreshing;
}

export function redirectToLogin() {
  clearAccessToken();
  if (typeof window === 'undefined') {
    return;
  }
  if (window.location.pathname === '/user/login') {
    return;
  }
  const redirect = encodeURIComponent(
    window.location.pathname + window.location.search + window.location.hash,
  );
  window.location.href = `/user/login?redirect=${redirect}`;
}

/**
 * @name 错误处理
 * pro 自带的错误处理， 可以在这里做自己的改动
 * @doc https://umijs.org/docs/max/request#配置
 */
export const errorConfig: RequestConfig = {
  // 带上长会话 Cookie。本地经代理后仍是同源，跨域时也需要它
  withCredentials: true,
  // 错误处理： umi@3 的错误处理方案。
  errorConfig: {
    // 错误抛出
    errorThrower: (res) => {
      const { success, data, errorCode, errorMessage, showType } =
        res as unknown as ResponseStructure;
      if (!success) {
        const error: any = new Error(errorMessage);
        error.name = 'BizError';
        error.info = { errorCode, errorMessage, showType, data };
        throw error; // 抛出自制的错误
      }
    },
    // 错误接收及处理
    errorHandler: (error: any, opts: any) => {
      if (opts?.skipErrorHandler) throw error;
      // 我们的 errorThrower 抛出的错误。
      if (error.name === 'BizError') {
        const errorInfo: ResponseStructure | undefined = error.info;
        if (errorInfo) {
          const { errorMessage, errorCode } = errorInfo;
          switch (errorInfo.showType) {
            case ErrorShowType.SILENT:
              // do nothing
              break;
            case ErrorShowType.WARN_MESSAGE:
              message.warning(errorMessage);
              break;
            case ErrorShowType.ERROR_MESSAGE:
              message.error(errorMessage);
              break;
            case ErrorShowType.NOTIFICATION:
              notification.open({
                title: errorCode,
                description: errorMessage,
              });
              break;
            case ErrorShowType.REDIRECT:
              window.location.href = '/user/login';
              break;
            default:
              message.error(errorMessage);
          }
        }
      } else if (error.response) {
        // 401 由下面的响应拦截器刷新短令牌或跳登录，这里不再弹状态码
        if (error.response.status === 401) {
          return;
        }
        // Axios 的错误
        // 请求成功发出且服务器也响应了状态码，但状态代码超出了 2xx 的范围
        message.error(`Response status:${error.response.status}`);
      } else if (typeof navigator !== 'undefined' && !navigator.onLine) {
        message.error(
          getIntl().formatMessage({
            id: 'app.request.offline',
            defaultMessage:
              'Network unavailable. Please check your connection and try again.',
          }),
        );
      } else if (error.request) {
        message.error('None response! Please retry.');
      } else {
        message.error('Request error, please retry.');
      }
    },
  },

  // 请求拦截器
  requestInterceptors: [
    (config: RequestOptions) => {
      const token = readAccessToken();
      if (token) {
        config.headers = {
          ...config.headers,
          Authorization: `Bearer ${token}`,
        };
      }
      return config;
    },
  ],

  // 响应拦截器。umi 只在 success===false 时调 errorThrower，认不出 code/msg/data
  responseInterceptors: [
    validateBusinessResponse,
    [
      (response) => response,
      async (error: any) => {
        const config = error?.config;
        const url = String(config?.url || '');
        if (
          error?.response?.status !== 401 ||
          !config ||
          config._retried ||
          url.includes('/api/login/')
        ) {
          return Promise.reject(error);
        }
        config._retried = true;
        const token = await refreshAccessToken();
        if (!token) {
          redirectToLogin();
          return Promise.reject(error);
        }
        if (typeof config.headers?.set === 'function') {
          config.headers.set('Authorization', `Bearer ${token}`);
        } else {
          config.headers = {
            ...config.headers,
            Authorization: `Bearer ${token}`,
          };
        }
        config.withCredentials = true;
        let retryResponse;
        try {
          retryResponse = await axios.request(config);
        } catch (retryError: any) {
          // 只有重放仍然 401 才判定登录态失效；403/500/网络抖动交回正常错误处理，不误踢登录
          if (retryError?.response?.status === 401) {
            redirectToLogin();
          }
          return Promise.reject(retryError);
        }
        // 重放走裸 axios.request，显式复走业务码校验（同时后续 umi 内置 success===false 拦截器仍会执行）
        return validateBusinessResponse(retryResponse) as any;
      },
    ],
  ],
};
