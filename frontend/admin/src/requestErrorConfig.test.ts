import { message, notification } from 'antd';
import axios from 'axios';
import { afterEach, beforeEach, describe, expect, it, vi } from 'vitest';
import {
  clearAccessToken,
  readAccessToken,
  saveAccessToken,
} from '@/utils/authToken';
import { errorConfig } from './requestErrorConfig';

vi.mock('antd', () => ({
  message: {
    warning: vi.fn(),
    error: vi.fn(),
  },
  notification: {
    open: vi.fn(),
  },
}));

vi.mock('@umijs/max', () => ({
  getIntl: vi.fn(() => ({
    formatMessage: vi.fn(({ defaultMessage }) => defaultMessage),
  })),
  history: {
    location: { pathname: '/', search: '', hash: '' },
    replace: vi.fn(),
  },
  Link: () => null,
}));

vi.mock('@/components', () => ({
  AvatarDropdown: () => null,
  ErrorBoundary: () => null,
  OfflineBanner: () => null,
}));

vi.mock('@/services/ant-design-pro/api', () => ({
  currentUser: vi.fn(),
}));

describe('requestErrorConfig', () => {
  // biome-ignore lint/style/noNonNullAssertion: config handlers are always defined
  const errorThrower = errorConfig.errorConfig!.errorThrower!;
  // biome-ignore lint/style/noNonNullAssertion: config handlers are always defined
  const errorHandler = errorConfig.errorConfig!.errorHandler!;

  beforeEach(() => {
    vi.clearAllMocks();
  });

  describe('errorThrower', () => {
    it('should throw error when success is false', () => {
      const response = {
        success: false,
        data: null,
        errorCode: 400,
        errorMessage: 'Bad Request',
        showType: 2,
      };

      expect(() => {
        errorThrower(response);
      }).toThrow('Bad Request');
    });

    it('should not throw error when success is true', () => {
      const response = {
        success: true,
        data: { id: 1 },
      };

      expect(() => {
        errorThrower(response);
      }).not.toThrow();
    });

    it('should throw BizError with correct info', () => {
      const response = {
        success: false,
        data: { detail: 'more info' },
        errorCode: 403,
        errorMessage: 'Forbidden',
        showType: 3,
      };

      expect.assertions(5);
      try {
        errorThrower(response);
      } catch (error: any) {
        expect(error.name).toBe('BizError');
        expect(error.info.errorCode).toBe(403);
        expect(error.info.errorMessage).toBe('Forbidden');
        expect(error.info.showType).toBe(3);
        expect(error.info.data).toEqual({ detail: 'more info' });
      }
    });
  });

  describe('errorHandler', () => {
    it('should rethrow error when skipErrorHandler is true', () => {
      const error = new Error('Test error');
      const opts = { skipErrorHandler: true };

      expect(() => {
        errorHandler(error, opts);
      }).toThrow('Test error');
    });

    it('should handle SILENT showType', () => {
      const error: any = new Error('Silent error');
      error.name = 'BizError';
      error.info = {
        errorCode: 1001,
        errorMessage: 'Silent error',
        showType: 0,
      };

      errorHandler(error, {});

      expect(message.warning).not.toHaveBeenCalled();
      expect(message.error).not.toHaveBeenCalled();
      expect(notification.open).not.toHaveBeenCalled();
    });

    it('should handle WARN_MESSAGE showType', () => {
      const error: any = new Error('Warning');
      error.name = 'BizError';
      error.info = {
        errorCode: 1002,
        errorMessage: 'This is a warning',
        showType: 1,
      };

      errorHandler(error, {});

      expect(message.warning).toHaveBeenCalledWith('This is a warning');
    });

    it('should handle ERROR_MESSAGE showType', () => {
      const error: any = new Error('Error message');
      error.name = 'BizError';
      error.info = {
        errorCode: 1003,
        errorMessage: 'This is an error',
        showType: 2,
      };

      errorHandler(error, {});

      expect(message.error).toHaveBeenCalledWith('This is an error');
    });

    it('should handle NOTIFICATION showType', () => {
      const error: any = new Error('Notification');
      error.name = 'BizError';
      error.info = {
        errorCode: 1004,
        errorMessage: 'This is a notification',
        showType: 3,
      };

      errorHandler(error, {});

      expect(notification.open).toHaveBeenCalledWith({
        title: 1004,
        description: 'This is a notification',
      });
    });

    it('should handle REDIRECT showType', () => {
      const error: any = new Error('Redirect');
      error.name = 'BizError';
      error.info = {
        errorCode: 401,
        errorMessage: 'Unauthorized',
        showType: 9,
      };

      errorHandler(error, {});

      // REDIRECT 分支不应触发任何消息/通知提示
      expect(message.warning).not.toHaveBeenCalled();
      expect(message.error).not.toHaveBeenCalled();
      expect(notification.open).not.toHaveBeenCalled();
    });

    it('should handle default case for unknown showType', () => {
      const error: any = new Error('Unknown type');
      error.name = 'BizError';
      error.info = {
        errorCode: 1005,
        errorMessage: 'Unknown error type',
        showType: 99,
      };

      errorHandler(error, {});

      expect(message.error).toHaveBeenCalledWith('Unknown error type');
    });

    it('should handle axios response error', () => {
      const error: any = new Error('Axios error');
      error.response = {
        status: 500,
        data: {},
      };

      errorHandler(error, {});

      expect(message.error).toHaveBeenCalledWith('Response status:500');
    });

    it('should handle offline error', () => {
      const error: any = new Error('Network error');
      error.request = {};

      const originalOnLine = navigator.onLine;
      Object.defineProperty(navigator, 'onLine', {
        writable: true,
        value: false,
      });

      try {
        errorHandler(error, {});

        expect(message.error).toHaveBeenCalledWith(
          'Network unavailable. Please check your connection and try again.',
        );
      } finally {
        Object.defineProperty(navigator, 'onLine', {
          writable: true,
          value: originalOnLine,
        });
      }
    });

    it('should handle request error with no response', () => {
      const error: any = new Error('Request error');
      error.request = {};

      errorHandler(error, {});

      expect(message.error).toHaveBeenCalledWith(
        'None response! Please retry.',
      );
    });

    it('should handle generic error', () => {
      const error: any = new Error('Generic error');

      errorHandler(error, {});

      expect(message.error).toHaveBeenCalledWith(
        'Request error, please retry.',
      );
    });
  });

  describe('requestInterceptors', () => {
    // The interceptor is registered as a plain function (not a tuple),
    // so narrow the union type to a callable for the test.
    const interceptor = errorConfig.requestInterceptors?.[0] as (config: {
      url?: string;
      method?: string;
    }) => { url?: string };

    it('should keep the request url', () => {
      const config = {
        url: 'https://api.example.com/users',
        method: 'GET',
      };

      const result = interceptor(config);

      expect(result.url).toBe('https://api.example.com/users');
    });

    it('should attach the short access token', () => {
      localStorage.setItem('accessToken', 'short-token');
      const config = {
        url: '/api/currentUser',
        method: 'GET',
        headers: {},
      };

      const result = interceptor(config) as {
        headers?: { Authorization?: string };
      };

      expect(result.headers?.Authorization).toBe('Bearer short-token');
      localStorage.removeItem('accessToken');
    });

    it('should handle URL without config', () => {
      const config = {};

      const result = interceptor(config);

      expect(result.url).toBeUndefined();
    });
  });

  describe('admin response code', () => {
    const checkCode = errorConfig.responseInterceptors?.[0] as (response: {
      data?: Record<string, unknown>;
    }) => unknown;

    it('should pass a 0000 response through', () => {
      const response = { data: { code: '0000', msg: '成功' } };

      expect(checkCode(response)).toBe(response);
    });

    it('should throw BizError when code is not 0000', () => {
      expect(() =>
        checkCode({ data: { code: 'B0001', msg: '验证码错误或已过期' } }),
      ).toThrow('验证码错误或已过期');
    });

    it('should ignore responses that have no code', () => {
      const response = { data: { success: true } };

      expect(checkCode(response)).toBe(response);
    });
  });

  describe('401 refresh retry interceptor', () => {
    function createConfiguredAxios() {
      const instance = axios.create();
      errorConfig.responseInterceptors?.forEach((interceptor) => {
        if (Array.isArray(interceptor)) {
          instance.interceptors.response.use(interceptor[0], interceptor[1]);
        } else {
          instance.interceptors.response.use(interceptor);
        }
      });
      return instance;
    }

    beforeEach(() => {
      saveAccessToken('old-token');
    });

    afterEach(() => {
      clearAccessToken();
      vi.restoreAllMocks();
    });

    it('401 刷新后重试返回非 0000 业务码时抛 BizError 且不踢登录', async () => {
      vi.spyOn(axios, 'post').mockResolvedValueOnce({
        data: { code: '0000', data: { accessToken: 'new-token' } },
      });
      vi.spyOn(axios, 'request').mockResolvedValueOnce({
        status: 200,
        data: { code: 'B0001', msg: '参数错误', data: null },
      });

      const instance = createConfiguredAxios();
      await expect(
        instance.get('/api/admin/demo', {
          adapter: async (config) => {
            const error: any = new Error('Unauthorized');
            error.config = config;
            error.response = {
              status: 401,
              data: { code: 'B0002', msg: '未登录' },
            };
            throw error;
          },
        }),
      ).rejects.toMatchObject({
        name: 'BizError',
        message: '参数错误',
        info: expect.objectContaining({ errorCode: 'B0001' }),
      });

      expect(readAccessToken()).toBe('new-token');
    });

    it('401 刷新后重试返回 0000 时正常返回响应', async () => {
      vi.spyOn(axios, 'post').mockResolvedValueOnce({
        data: { code: '0000', data: { accessToken: 'new-token' } },
      });
      vi.spyOn(axios, 'request').mockResolvedValueOnce({
        status: 200,
        data: { code: '0000', data: { ok: true } },
      });

      const instance = createConfiguredAxios();
      const response = await instance.get('/api/admin/demo', {
        adapter: async (config) => {
          const error: any = new Error('Unauthorized');
          error.config = config;
          error.response = { status: 401 };
          throw error;
        },
      });

      expect(response.data).toEqual({ code: '0000', data: { ok: true } });
      expect(readAccessToken()).toBe('new-token');
    });

    it.each([
      [
        '403 无权限',
        Object.assign(new Error('Forbidden'), { response: { status: 403 } }),
      ],
      [
        '500 服务异常',
        Object.assign(new Error('Server Error'), { response: { status: 500 } }),
      ],
      ['网络抖动', new Error('Network Error')],
    ])(
      '401 刷新后重试遇到 %s 时不清空令牌、不踢回登录页',
      async (_label, retryError) => {
        vi.spyOn(axios, 'post').mockResolvedValueOnce({
          data: { code: '0000', data: { accessToken: 'new-token' } },
        });
        vi.spyOn(axios, 'request').mockRejectedValueOnce(retryError);

        const instance = createConfiguredAxios();
        await expect(
          instance.get('/api/admin/demo', {
            adapter: async (config) => {
              const error: any = new Error('Unauthorized');
              error.config = config;
              error.response = { status: 401 };
              throw error;
            },
          }),
        ).rejects.toBe(retryError);

        expect(readAccessToken()).toBe('new-token');
      },
    );

    it('401 刷新后重试仍返回 401 时清空令牌', async () => {
      vi.spyOn(axios, 'post').mockResolvedValueOnce({
        data: { code: '0000', data: { accessToken: 'new-token' } },
      });
      const secondUnauthorized: any = new Error('Still Unauthorized');
      secondUnauthorized.response = { status: 401 };
      vi.spyOn(axios, 'request').mockRejectedValueOnce(secondUnauthorized);

      const instance = createConfiguredAxios();
      await expect(
        instance.get('/api/admin/demo', {
          adapter: async (config) => {
            const error: any = new Error('Unauthorized');
            error.config = config;
            error.response = { status: 401 };
            throw error;
          },
        }),
      ).rejects.toBe(secondUnauthorized);

      expect(readAccessToken()).toBeNull();
    });
  });

  describe('app.tsx 生产环境 baseURL', () => {
    it('非开发环境不指向外部演示域名', async () => {
      const previousEnv = process.env.NODE_ENV;
      process.env.NODE_ENV = 'production';
      try {
        vi.resetModules();
        const { request } = await import('./app');
        expect(request.baseURL).toBe('');
        expect(String(request.baseURL)).not.toContain('ant-design-demo');
      } finally {
        process.env.NODE_ENV = previousEnv;
      }
    });
  });
});
