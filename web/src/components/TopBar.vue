<script setup>
import { computed, onMounted, onUnmounted, ref } from 'vue';
import { useRouter } from 'vue-router';
import Icon from './Icon.vue';
import { store, can, roleLabel, initials, logout, closePanels } from '../lib/store';
import { ALL_CAPS } from '../data/mock';
import { ds } from '../lib/datasource';
import { themeMode, isDark, cycleTheme } from '../lib/theme';
import { Sun, Moon, Monitor } from '@lucide/vue';
import logo from '../assets/logo.svg';
import logoDark from '../assets/logo-dark.svg';

const router = useRouter();
const q = ref('');
const inputEl = ref(null);

const groups = computed(() => {
  const kw = q.value.trim().toLowerCase();
  if (!kw) return [];
  const hits = ds.searchIndex().filter(
    (i) => can(i.cap) && `${i.t} ${i.s} ${i.d}`.toLowerCase().includes(kw),
  );
  return ['告警', '作业', '效能', '资产']
    .map((d) => ({ d, items: hits.filter((h) => h.d === d).slice(0, 3) }))
    .filter((g) => g.items.length);
});

const capCount = computed(() =>
  store.caps.includes('*') ? `全部 ${ALL_CAPS.length} 项` : `${store.caps.length} / ${ALL_CAPS.length}`,
);
const capHas = (c) => store.caps.includes('*') || store.caps.includes(c);

const themeIcon = computed(() =>
  themeMode.value === 'light' ? Sun : themeMode.value === 'dark' ? Moon : Monitor,
);
const themeTitle = computed(() =>
  ({ light: '切换到暗色', dark: '跟随系统', system: '切换到亮色' })[themeMode.value],
);
// 手动指定过主题才点亮按钮：跟随系统是默认态，不该看起来像被按下了
const themePinned = computed(() => themeMode.value !== 'system');

function openResult(go) {
  q.value = '';
  closePanels();
  router.push(go);
}

function toggle(name) {
  const was = store.panels[name];
  closePanels();
  store.panels[name] = !was;
}

function onKey(e) {
  if (e.key === '/' && document.activeElement !== inputEl.value) {
    e.preventDefault();
    inputEl.value?.focus();
  }
  if (e.key === 'Escape') {
    closePanels();
    q.value = '';
    inputEl.value?.blur();
  }
}
onMounted(() => document.addEventListener('keydown', onKey));
onUnmounted(() => document.removeEventListener('keydown', onKey));
</script>

<template>
  <header class="topbar">
    <div class="brand">
      <img class="mark-logo" :src="isDark ? logoDark : logo" alt="运维中枢" />
      <div class="bname">运维中枢</div>
    </div>

    <div class="gsearch">
      <span class="sicon"><Icon name="search" :size="14" /></span>
      <input
        ref="inputEl"
        v-model="q"
        placeholder="搜索服务名、告警、作业、发布单…"
        aria-label="全局搜索"
        autocomplete="off"
        spellcheck="false"
        @focus="store.panels.search = !!q"
        @input="store.panels.search = !!q"
        @click.stop
      />
      <span class="kbd">/</span>

      <div v-if="groups.length" class="results on" @click.stop>
        <template v-for="g in groups" :key="g.d">
          <div class="rgrp">{{ g.d }}</div>
          <div v-for="h in g.items" :key="h.t" class="res" @click="openResult(h.go)">
            <div>
              <div class="rt">{{ h.t }}</div>
              <div class="rs">{{ h.s }}</div>
            </div>
            <span class="rd">{{ g.d }}</span>
          </div>
        </template>
      </div>
    </div>

    <div class="tools">
      <button
        class="iconbtn"
        :class="{ on: themePinned }"
        :title="themeTitle"
        :aria-label="themeTitle"
        @click.stop="cycleTheme"
      >
        <component :is="themeIcon" :size="16" :stroke-width="1.6" />
      </button>
      <button class="iconbtn" title="账号" aria-label="账号" @click.stop="toggle('user')">
        <span class="avatar">{{ initials() }}</span>
      </button>
    </div>

    <div class="panel" :class="{ on: store.panels.user }" id="panel-user" @click.stop>
      <div class="ph"><h3>当前身份</h3><span>authd 会话</span></div>
      <div class="who-row on static">
        <span class="avatar">{{ initials() }}</span>
        <div class="nm">{{ store.me?.name }}<span>{{ store.me?.email }}</span></div>
        <span class="cur">{{ roleLabel() }}</span>
      </div>
      <div class="pbody">
        <button class="btn ghost sm block" @click="logout">退出登录</button>
      </div>
      <div class="ph top">
        <h3>能力清单</h3><span>{{ capCount }}</span>
      </div>
      <div class="caps">
        <span v-for="c in ALL_CAPS" :key="c" class="capchip" :class="{ no: !capHas(c) }">{{ c }}</span>
      </div>
      <div class="capnote">壳只用这份清单决定「看不看得见」。真正的授权校验在接口里。</div>
    </div>
  </header>
</template>
