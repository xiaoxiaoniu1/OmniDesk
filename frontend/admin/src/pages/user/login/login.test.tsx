// @ts-ignore
import { startMock } from '@@/requestRecordMock';
import { TestBrowser } from '@@/testBrowser';
import { render } from '@testing-library/react';
import React, { act } from 'react';

let server: {
  close: () => void;
};

describe('Login Page', () => {
  beforeAll(async () => {
    server = await startMock({
      port: 8000,
      scene: 'login',
    });
  });

  afterAll(() => {
    server?.close();
  });

  it('should show login form', async () => {
    const historyRef = React.createRef<any>();
    const rootContainer = render(
      <TestBrowser
        historyRef={historyRef}
        location={{
          pathname: '/user/login',
        }}
      />,
    );

    expect(await rootContainer.findByAltText('OmniDesk')).toHaveAttribute(
      'src',
      '/omnidesk.svg',
    );

    act(() => {
      historyRef.current?.push('/user/login');
    });

    expect(
      rootContainer.getByRole('heading', { name: '客服管理后台' }),
    ).toBeTruthy();

    rootContainer.unmount();
  });

  it('should show email captcha fields', async () => {
    const historyRef = React.createRef<any>();
    const rootContainer = render(
      <TestBrowser
        historyRef={historyRef}
        location={{
          pathname: '/user/login',
        }}
      />,
    );

    expect(await rootContainer.findByPlaceholderText('邮箱')).toBeTruthy();
    expect(
      await rootContainer.findByPlaceholderText('Verification Code'),
    ).toBeTruthy();
    expect(await rootContainer.findByText('Get Code')).toBeTruthy();

    rootContainer.unmount();
  });
});
