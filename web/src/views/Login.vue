<script setup>
import { ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import { api } from '../lib/api';
import { hydrateMe, loadMe } from '../lib/store';
import { isDark } from '../lib/theme';
import logo from '../assets/logo.svg';
import logoDark from '../assets/logo-dark.svg';

const router = useRouter();
const route = useRoute();
const email = ref('');
const password = ref('');
const err = ref('');
const busy = ref(false);

function safeNext() {
  const raw = route.query.next;
  if (typeof raw !== 'string' || !raw.startsWith('/') || raw.startsWith('//')) return '/';
  return raw;
}

async function submit() {
  err.value = '';
  busy.value = true;
  try {
    const data = await api.login(email.value.trim(), password.value);
    hydrateMe(data);
    // authd 只回答「你是谁」；能力要问 core（按角色绑定算）。
    // 失败不阻塞登录，页面会退化成"什么都看不见"而不是报错。
    await loadMe().catch(() => {});
    router.replace(safeNext());
  } catch (e) {
    err.value = e.status === 429 ? '尝试过于频繁，请稍后再试' : e.message || '登录失败';
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <div class="login-wrap">
    <form class="login-card" @submit.prevent="submit">
      <div class="lbrand">
        <img class="llogo" :src="isDark ? logoDark : logo" alt="运维中枢" />
        <div><b>运维中枢</b><span>统一认证</span></div>
      </div>
      <h1>登录</h1>
      <p class="lsub">使用内部账号，登录后进入工作台</p>

      <div v-if="err" class="lerr" role="alert">{{ err }}</div>

      <div class="lfld">
        <label for="email">邮箱</label>
        <input id="email" v-model="email" class="input" type="email" autocomplete="username" required />
      </div>
      <div class="lfld">
        <label for="password">密码</label>
        <input id="password" v-model="password" class="input" type="password" autocomplete="current-password" required />
      </div>

      <button type="submit" class="btn block" :disabled="busy">{{ busy ? '登录中…' : '登录' }}</button>
      <div class="lfoot">连续失败 5 次会被限速一分钟</div>
    </form>
  </div>
</template>

<style scoped>
.login-wrap { position: fixed; inset: 0; display: grid; place-items: center; background: var(--bg); z-index: 100; }
.login-card {
  width: 372px; background: var(--surface); border: 1px solid var(--border);
  border-radius: var(--r-lg); padding: 28px 28px 24px; box-shadow: var(--sh-md);
}
.lbrand { display: flex; align-items: center; gap: 10px; margin-bottom: 22px; }
.llogo { width: 48px; height: 48px; display: block; flex: 0 0 auto; }
.lbrand b { font-size: var(--fs-h3); font-weight: 600; }
.lbrand span { display: block; font-size: var(--fs-micro); color: var(--text-3); }
h1 { font-size: var(--fs-h1); font-weight: 600; margin: 0 0 4px; letter-spacing: -.2px; }
.lsub { font-size: var(--fs-cap); color: var(--text-3); margin: 0 0 18px; }
.lfld { margin-bottom: 14px; }
.lfld label { display: block; font-size: var(--fs-cap); color: var(--text-2); margin-bottom: 5px; }
.lerr {
  margin-bottom: 14px; padding: 8px 10px; border-radius: var(--r-sm);
  background: var(--danger-soft); color: var(--danger); font-size: var(--fs-cap);
}
.lfoot { margin-top: 16px; font-size: var(--fs-micro); color: var(--text-3); text-align: center; }
</style>
