<script setup>
import { computed, onMounted, onUnmounted, ref } from 'vue';
import { useRouter } from 'vue-router';
import Icon from './Icon.vue';
import { store, can, roleLabel, initials, logout, closePanels } from '../lib/store';
import { ALL_CAPS } from '../data/mock';
import { ds } from '../lib/datasource';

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

const todoCount = computed(() => store.approvals.filter((a) => can(a.cap)).length);
const capCount = computed(() =>
  store.caps.includes('*') ? `全部 ${ALL_CAPS.length} 项` : `${store.caps.length} / ${ALL_CAPS.length}`,
);
const capHas = (c) => store.caps.includes('*') || store.caps.includes(c);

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
      <div class="mark">ops</div>
      <div class="bname">运维中枢</div>
    </div>

    <div class="gsearch">
      <span class="sicon"><Icon name="search" :size="14" /></span>
      <input
        ref="inputEl"
        v-model="q"
        placeholder="搜索服务名、告警、作业、发布单…"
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
      <button class="iconbtn" title="待办" @click.stop="toggle('bell')">
        <Icon name="bell" :size="16" />
        <span v-if="todoCount" class="badge">{{ todoCount }}</span>
      </button>
      <button class="iconbtn" title="账号" @click.stop="toggle('user')">
        <span class="avatar">{{ initials() }}</span>
      </button>
    </div>

    <div class="panel" :class="{ on: store.panels.bell }" id="panel-bell" @click.stop>
      <div class="ph"><h3>待我处理</h3><span>{{ todoCount }} 条</span></div>
      <template v-if="todoCount">
        <div v-for="a in store.approvals.filter((x) => can(x.cap))" :key="a.id" class="taskrow">
          <span class="dtag">{{ a.d }}</span>
          <div>
            <div class="tt">{{ a.t }}</div>
            <div class="ts">{{ a.by }} · 等待 {{ a.wait }} 分钟</div>
          </div>
          <button class="btn ghost sm go" @click="openResult('/approve/' + a.id)">处理</button>
        </div>
      </template>
      <div v-else class="taskrow"><div class="ts">没有需要你处理的事。你的能力清单里不含审批类权限。</div></div>
    </div>

    <div class="panel" :class="{ on: store.panels.user }" id="panel-user" @click.stop>
      <div class="ph"><h3>当前身份</h3><span>authd 会话</span></div>
      <div class="who-row on" style="cursor:default">
        <span class="avatar">{{ initials() }}</span>
        <div class="nm">{{ store.me?.name }}<span>{{ store.me?.email }}</span></div>
        <span class="cur">{{ roleLabel() }}</span>
      </div>
      <div style="padding:2px 14px 12px">
        <button class="btn ghost sm" style="width:100%" @click="logout">退出登录</button>
      </div>
      <div class="ph" style="border-top:1px solid var(--border)">
        <h3>能力清单</h3><span>{{ capCount }}</span>
      </div>
      <div class="caps">
        <span v-for="c in ALL_CAPS" :key="c" class="capchip" :class="{ no: !capHas(c) }">{{ c }}</span>
      </div>
      <div class="capnote">壳只用这份清单决定「看不看得见」。真正的授权校验在接口里。</div>
    </div>
  </header>
</template>
