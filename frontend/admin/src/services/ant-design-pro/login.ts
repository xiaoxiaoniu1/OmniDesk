// @ts-ignore
/* eslint-disable */
import { request } from '@umijs/max';

/** 发送邮箱登录验证码 POST /api/login/captcha */
export async function getEmailCaptcha(
  body: {
    /** 登录邮箱 */
    email: string;
  },
  options?: { [key: string]: any },
) {
  return request<API.FakeCaptcha>('/api/login/captcha', {
    method: 'POST',
    data: body,
    ...(options || {}),
  });
}
