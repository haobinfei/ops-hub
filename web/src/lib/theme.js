import { computed, ref, watch } from 'vue';

const STORAGE_KEY = 'ops-hub-theme';
const MODES = ['light', 'dark', 'system'];
const media = typeof window !== 'undefined' && window.matchMedia
  ? window.matchMedia('(prefers-color-scheme: dark)')
  : null;

function savedMode() {
  try {
    const value = localStorage.getItem(STORAGE_KEY);
    return MODES.includes(value) ? value : null;
  } catch {
    return null;
  }
}

export const themeMode = ref(savedMode() || 'system');
const systemDark = ref(media?.matches ?? false);

media?.addEventListener?.('change', (event) => {
  systemDark.value = event.matches;
});

export const isDark = computed(
  () => themeMode.value === 'dark' || (themeMode.value === 'system' && systemDark.value),
);

export function setTheme(mode) {
  if (!MODES.includes(mode)) return;
  themeMode.value = mode;
  try {
    localStorage.setItem(STORAGE_KEY, mode);
  } catch {
    // 隐私模式下写入失败不影响本次会话
  }
}

export function cycleTheme() {
  const next = MODES[(MODES.indexOf(themeMode.value) + 1) % MODES.length];
  setTheme(next);
}

watch(
  isDark,
  (dark) => document.documentElement.setAttribute('data-theme', dark ? 'dark' : 'light'),
  { immediate: true },
);
