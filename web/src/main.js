// 发版期间打开着的页面，主包是旧的，但路由 chunk 会按需从新构建里拉取，
// 于是新旧混用：chunk 调用主包里不存在的函数，报 “xxx is not a function”。
// 这类错误没法在业务代码里兜住，只能整体重载一次拿到一致的版本。
window.addEventListener('vite:preloadError', () => window.location.reload());

import { createApp } from 'vue';
import App from './App.vue';
import router from './router';
import './styles.css';

const app = createApp(App);

// 组件渲染抛错时给出可见反馈，而不是留一片空白（大屏和无人值守场景尤其重要）
app.config.errorHandler = (err, _inst, info) => {
  console.error('[ops-hub]', info, err);
  const toast = document.createElement('div');
  toast.className = 'toast in';
  toast.style.cssText = 'position:fixed;left:50%;bottom:48px;transform:translateX(-50%);z-index:999;background:#24241F;color:#fff;padding:8px 14px;border-radius:999px;font:12px system-ui';
  toast.textContent = '页面出错：' + (err?.message || info || '未知错误');
  document.body.appendChild(toast);
  setTimeout(() => toast.remove(), 4000);
};

app.use(router).mount('#app');
