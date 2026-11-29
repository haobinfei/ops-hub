import { defineConfig } from 'vite';

// 开发时用 Vite（HMR + 代理），生产直接把 web/ 当静态目录交给 authd 托管，
// 所以没有构建产物也能跑——见 README「两种跑法」。
export default defineConfig({
  server: {
    port: 5173,
    proxy: {
      '/api': 'http://localhost:8080',
      '/oauth': 'http://localhost:8080',
      '/.well-known': 'http://localhost:8080',
    },
  },
  build: {
    rollupOptions: {
      input: { main: 'index.html', login: 'login.html' },
    },
  },
});
