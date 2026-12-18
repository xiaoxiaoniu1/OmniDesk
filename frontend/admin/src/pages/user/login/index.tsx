import { LockOutlined, MailOutlined } from '@ant-design/icons';
import {
  LoginForm,
  ProFormCaptcha,
  ProFormText,
} from '@ant-design/pro-components';
import { Helmet, useIntl, useModel } from '@umijs/max';
import { Alert, App, ConfigProvider } from 'antd';
import { createStyles } from 'antd-style';
import React, { startTransition, useState } from 'react';
import { login } from '@/services/ant-design-pro/api';
import { getEmailCaptcha } from '@/services/ant-design-pro/login';
import { saveAccessToken } from '@/utils/authToken';
import Settings from '../../../../config/defaultSettings';

const defaultRedirectUrl = '/workspace';
const loginTheme = {
  token: {
    colorPrimary: '#128258',
    colorPrimaryHover: '#0D704B',
    colorPrimaryActive: '#0D704B',
  },
};

/**
 * 只允许站内相对路径，避免登录后被重定向到外部站点。
 */
const getSafeRedirectUrl = (redirect: string | null): string => {
  if (!redirect?.startsWith('/')) return defaultRedirectUrl;

  if (redirect.startsWith('//')) return defaultRedirectUrl;

  try {
    const parsed = new URL(redirect, window.location.origin);
    if (parsed.origin !== window.location.origin) return defaultRedirectUrl;
    return `${parsed.pathname}${parsed.search}${parsed.hash}`;
  } catch {
    return defaultRedirectUrl;
  }
};

const useStyles = createStyles(({ token }) => {
  return {
    container: {
      display: 'flex',
      minHeight: '100vh',
      padding: '32px 16px 80px',
      overflow: 'auto',
      backgroundImage:
        'linear-gradient(145deg, #F3FAF6 0%, #F3FAF6 28%, #DCEFE3 100%)',
    },
    content: {
      width: '100%',
      maxWidth: 328,
      margin: 'auto',
    },
    brand: {
      display: 'flex',
      flexDirection: 'column',
      alignItems: 'center',
      gap: 12,
      marginBottom: 32,
      textAlign: 'center',
    },
    logo: {
      display: 'block',
      width: 280,
      maxWidth: '100%',
      height: 'auto',
    },
    title: {
      margin: 0,
      color: token.colorText,
      fontSize: 20,
      fontWeight: 600,
      lineHeight: '28px',
    },
  };
});

const LoginMessage: React.FC<{
  content: string;
}> = ({ content }) => {
  return (
    <Alert
      style={{
        marginBottom: 24,
      }}
      title={content}
      type="error"
      showIcon
    />
  );
};

const Login: React.FC = () => {
  const [loginError, setLoginError] = useState<string>();
  const { initialState, setInitialState } = useModel('@@initialState');
  const { styles } = useStyles();
  const { message } = App.useApp();
  const intl = useIntl();

  const fetchUserInfo = async () => {
    const userInfo = await initialState?.fetchUserInfo?.();
    if (userInfo) {
      startTransition(() => {
        setInitialState((s) => ({
          ...s,
          currentUser: userInfo,
        }));
      });
    }
  };

  const handleSubmit = async (values: API.LoginParams) => {
    try {
      // 1. 跳过全局弹窗，验证码错误改在表单里展示
      const res = await login(
        { ...values, type: 'email' },
        { skipErrorHandler: true },
      );
      // 2. 成功码 0000，短令牌在 data 里。长会话已经写进 HttpOnly Cookie
      if (res.code === '0000' && res.data?.accessToken) {
        saveAccessToken(res.data.accessToken);
        setLoginError(undefined);
        message.success(
          intl.formatMessage({
            id: 'pages.login.success',
            defaultMessage: '登录成功！',
          }),
        );
        await fetchUserInfo();
        const urlParams = new URL(window.location.href).searchParams;
        window.location.href = getSafeRedirectUrl(urlParams.get('redirect'));
        return;
      }
      setLoginError(res.msg || '登录失败，请重试！');
    } catch (error) {
      // 3. 业务失败带 msg。其它异常再弹一层通用提示
      const bizError = error as {
        name?: string;
        info?: { errorMessage?: string };
      };
      if (bizError?.name === 'BizError') {
        setLoginError(bizError.info?.errorMessage || '登录失败，请重试！');
        return;
      }
      message.error(
        error instanceof Error && error.message
          ? error.message
          : intl.formatMessage({
              id: 'pages.login.failure',
              defaultMessage: '登录失败，请重试！',
            }),
      );
    }
  };

  return (
    <ConfigProvider theme={loginTheme}>
      <div className={styles.container}>
        <Helmet>
          <title>
            {intl.formatMessage({
              id: 'menu.login',
              defaultMessage: '登录页',
            })}
            {Settings.title && ` - ${Settings.title}`}
          </title>
        </Helmet>
        <div className={styles.content}>
          <header className={styles.brand}>
            <img
              className={styles.logo}
              alt="OmniDesk"
              src="/omnidesk.svg"
            />
            <h1 className={styles.title}>客服管理后台</h1>
          </header>
          <LoginForm
            containerStyle={{
              height: 'auto',
              padding: 0,
              overflow: 'visible',
            }}
            contentStyle={{
              width: '100%',
              minWidth: 0,
              maxWidth: '100%',
            }}
            onFinish={async (values) => {
              await handleSubmit(values as API.LoginParams);
            }}
          >
            {loginError && <LoginMessage content={loginError} />}
            <ProFormText
              name="email"
              fieldProps={{
                size: 'large',
                prefix: <MailOutlined />,
              }}
              placeholder="邮箱"
              rules={[
                {
                  required: true,
                  message: '请输入邮箱',
                },
                {
                  type: 'email',
                  message: '邮箱格式不正确',
                },
              ]}
            />
            <ProFormCaptcha
              fieldProps={{
                size: 'large',
                prefix: <LockOutlined />,
              }}
              captchaProps={{
                size: 'large',
              }}
              placeholder={intl.formatMessage({
                id: 'pages.login.captcha.placeholder',
                defaultMessage: '请输入验证码',
              })}
              captchaTextRender={(timing, count) => {
                if (timing) {
                  return `${count} ${intl.formatMessage({
                    id: 'pages.getCaptchaSecondText',
                    defaultMessage: '秒后重新获取',
                  })}`;
                }
                return intl.formatMessage({
                  id: 'pages.login.phoneLogin.getVerificationCode',
                  defaultMessage: '获取验证码',
                });
              }}
              phoneName="email"
              name="captcha"
              rules={[
                {
                  required: true,
                  message: intl.formatMessage({
                    id: 'pages.login.captcha.required',
                    defaultMessage: '请输入验证码！',
                  }),
                },
              ]}
              onGetCaptcha={async (email) => {
                await getEmailCaptcha({ email });
                message.success('验证码已发送，请查收邮箱');
              }}
            />
          </LoginForm>
        </div>
      </div>
    </ConfigProvider>
  );
};

export default Login;
