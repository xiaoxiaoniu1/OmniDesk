/**
 * @name 代理的配置
 * @see 在生产环境 代理是无法生效的，所以这里没有生产环境的配置
 * -------------------------------
 * The agent cannot take effect in the production environment
 * so there is no configuration of the production environment
 * For details, please see
 * https://pro.ant.design/docs/deploy
 *
 * @doc https://umijs.org/docs/guides/proxy
 */
export default {
  // 本地后台。mock 仍会截走同名接口，联调时用 npm run start:no-mock
  dev: {
    '/api/': {
      target: 'http://127.0.0.1:8091',
      changeOrigin: true,
    },
    // Go WebSocket IM 实时网关（:8092）。一次性票据放在查询参数里，代理保持原路径。
    '/ws/': {
      target: 'http://127.0.0.1:8092',
      changeOrigin: true,
      ws: true,
    },
  },
  /**
   * @name 详细的代理配置
   * @doc https://github.com/chimurai/http-proxy-middleware
   */
  test: {
    // localhost:8000/api/** -> https://pro-api.ant-design-demo.workers.dev/api/**
    '/api/': {
      target: 'https://pro-api.ant-design-demo.workers.dev',
      changeOrigin: true,
    },
  },
  pre: {
    '/api/': {
      target: 'your pre url',
      changeOrigin: true,
    },
  },
};
