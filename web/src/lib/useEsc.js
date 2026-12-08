import { onMounted, onUnmounted, unref, watch } from 'vue';

/**
 * Esc 关闭浮层。抽屉与弹窗共用，页面不再各自监听。
 * active 可以是 ref、computed 或 getter：只有为真时才占用全局 Esc。
 */
export function useEsc(active, handler) {
  const onKey = (e) => {
    if (e.key !== 'Escape') return;
    handler(e);
  };
  const bind = (on) => {
    if (on) document.addEventListener('keydown', onKey);
    else document.removeEventListener('keydown', onKey);
  };
  onMounted(() => bind(!!unref(active)));
  onUnmounted(() => bind(false));
  watch(() => unref(active), bind);
}
