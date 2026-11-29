<script setup>
import { ref } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import { api } from '../lib/api';
import { hydrateMe, loadMe } from '../lib/store';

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
        <div class="lmark">ops</div>
        <div><b>运维中枢</b><span>统一认证</span></div>
      </div>
      <h1>登录</h1>
      <p class="lsub">使用内部账号，登录后进入工作台</p>

      <div v-if="err" class="lerr">{{ err }}</div>

      <div class="lfld">
        <label for="email">邮箱</label>
        <input id="email" v-model="email" type="email" autocomplete="username" required />
      </div>
      <div class="lfld">
        <label for="password">密码</label>
        <input id="password" v-model="password" type="password" autocomplete="current-password" required />
      </div>

      <button type="submit" :disabled="busy">{{ busy ? '登录中…' : '登录' }}</button>
      <div class="lfoot">连续失败 5 次会被限速一分钟</div>
    </form>
  </div>
</template>

<style scoped>
.login-wrap { position: fixed; inset: 0; display: grid; place-items: center; background: var(--bg); z-index: 100; }
.login-card {
  width: 372px; background: var(--surface); border: 1px solid var(--border);
  border-radius: 14px; padding: 28px 28px 24px;
}
.lbrand { display: flex; align-items: center; gap: 10px; margin-bottom: 22px; }
.lmark {
  width: 30px; height: 30px; border-radius: 8px; background: var(--text); color: #fff;
  display: grid; place-items: center; font-family: var(--mono); font-size: 10px; letter-spacing: .5px;
}
.lbrand b { font-size: 14px; font-weight: 500; }
.lbrand span { display: block; font-size: 11px; color: var(--text-3); }
h1 { font-size: 16px; font-weight: 500; margin: 0 0 4px; }
.lsub { font-size: 12px; color: var(--text-3); margin: 0 0 18px; }
.lfld { margin-bottom: 14px; }
.lfld label { display: block; font-size: 12px; color: var(--text-2); margin-bottom: 5px; }
.lfld input {
  width: 100%; padding: 8px 10px; font-size: 13px; font-family: inherit; color: var(--text);
  border: 1px solid var(--border-2); border-radius: 8px; outline: none; background: var(--surface);
}
.lfld input:focus { border-color: var(--accent); box-shadow: 0 0 0 3px var(--accent-soft); }
button {
  width: 100%; padding: 9px; border: none; border-radius: 8px; background: var(--accent);
  color: #fff; font-size: 13px; font-weight: 500; font-family: inherit; cursor: pointer;
}
button:disabled { opacity: .55; cursor: default; }
.lerr {
  margin-bottom: 14px; padding: 8px 10px; border-radius: 8px;
  background: var(--danger-soft); color: var(--danger); font-size: 12px;
}
.lfoot { margin-top: 16px; font-size: 11px; color: var(--text-3); text-align: center; }
</style>
