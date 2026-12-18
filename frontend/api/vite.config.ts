import react from '@vitejs/plugin-react';
import { defineConfig } from 'vite';

export default defineConfig({
  plugins: [react()],
  server: {
    port: 5173,
    proxy: {
      // 客户 HTTP (:8091) 与 WebSocket (:8092) 代理至 Go 核心网关服务。
      '/api': {
        target: 'http://127.0.0.1:8091',
        changeOrigin: true,
      },
      '/ws': {
        target: 'http://127.0.0.1:8092',
        ws: true,
        changeOrigin: true,
      },
    },
  },
});
