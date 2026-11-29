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
