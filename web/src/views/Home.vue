<script setup>
import { computed } from 'vue';
import { useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import { store, can } from '../lib/store';
import { ALERTS } from '../data/mock';

const router = useRouter();

const mine = computed(() => store.approvals.filter((a) => can(a.cap)));
const domCount = computed(() => new Set(mine.value.map((a) => a.domain)).size);
const canAlert = computed(() => can('alert:read'));

function open(id) {
  store.drawerId = id;
}
</script>

<template>
  <div class="page">
    <PageHead title="概览" sub="四个域的今天，收在一个页面上">
      <button v-if="canAlert" class="btn ghost" @click="router.push('/alert')">看活跃告警</button>
    </PageHead>

    <div class="stats">
      <div class="card stat">
        <div class="k">活跃告警</div>
        <div class="v">{{ canAlert ? 3 : '—' }}</div>
        <div class="d">{{ canAlert ? '1 条 P1 持续 12 分钟' : '无 alert:read，不可见' }}</div>
      </div>
      <div class="card stat">
        <div class="k">今日作业</div><div class="v">12</div>
        <div class="d">成功 10 · 待审批 2</div>
      </div>
      <div class="card stat">
        <div class="k">灰度中</div><div class="v">1</div>
        <div class="d">serving-next v1.8.3 · 10%</div>
      </div>
      <div class="card stat">
        <div class="k">待我处理</div><div class="v">{{ mine.length }}</div>
        <div class="d">{{ mine.length ? `跨 ${domCount} 个域` : '无审批类权限' }}</div>
      </div>
    </div>

    <div class="grid2" :style="canAlert ? '' : 'grid-template-columns:1fr'">
      <div class="card">
        <div class="sec">
          <h2>待我处理</h2>
          <RouterLink to="/approve">全部 {{ mine.length }} 条</RouterLink>
        </div>
        <template v-if="mine.length">
          <div v-for="a in mine.slice(0, 4)" :key="a.id" class="taskrow">
            <span class="dtag">{{ a.d }}</span>
            <div>
              <div class="tt">{{ a.t }}</div>
              <div class="ts">{{ a.by }} · 等待 {{ a.wait }} 分钟</div>
            </div>
            <button class="btn ghost sm go" @click="open(a.id)">去看</button>
          </div>
        </template>
        <div v-else class="taskrow"><div class="ts">当前身份没有待办。你的能力清单里没有审批类权限。</div></div>
      </div>

      <div v-if="canAlert" class="card">
        <div class="sec"><h2>活跃告警</h2><RouterLink to="/alert">全部</RouterLink></div>
        <div v-for="a in ALERTS.slice(0, 3)" :key="a.t" class="taskrow">
          <span class="dtag" style="color:var(--danger);border-color:#E8C4C4">{{ a.lv }}</span>
          <div>
            <div class="tt">{{ a.t }}</div>
            <div class="ts">{{ a.tg }} · 持续 {{ a.du }}</div>
          </div>
          <button class="btn ghost sm go" @click="router.push(a.go)">{{ a.act }}</button>
        </div>
      </div>
    </div>
  </div>
</template>
