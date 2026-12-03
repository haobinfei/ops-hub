<script setup>
import { computed, onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import { api } from '../lib/api';

const router = useRouter();

// 概览数字全部来自 /api/v1/overview（真实聚合）。
// 之前这里是硬编码示例 + 已删除的审批数据，页面上没有一个数字是真的。
const data = ref(null);
const loading = ref(true);
const err = ref('');

async function load() {
  loading.value = true;
  err.value = '';
  try {
    data.value = await api.overview();
  } catch (e) {
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}
onMounted(load);

const alerts = computed(() => data.value?.alerts || null);
const tickets = computed(() => data.value?.tickets || null);
const jobs = computed(() => data.value?.jobs || null);
const firingList = computed(() => alerts.value?.active || []);
const pendingTickets = computed(() =>
  tickets.value ? tickets.value.open + tickets.value.in_progress : null,
);

const num = (v) => (v == null ? '—' : v);
// firing_since 是 RFC3339，列表里只要「MM-DD HH:mm」
const when = (s) => (s ? s.replace('T', ' ').slice(5, 16) : '');
</script>

<template>
  <div class="page">
    <PageHead title="概览" sub="告警、工单、作业的真实数字，按你的权限范围统计">
      <button v-if="alerts" class="btn ghost" @click="router.push('/alert')">看活跃告警</button>
    </PageHead>

    <div v-if="err" class="card" style="margin-bottom:12px">
      <div class="taskrow">
        <div class="ts">概览数据加载失败：{{ err }}</div>
        <button class="btn ghost sm go" :disabled="loading" @click="load">重试</button>
      </div>
    </div>

    <div class="stats">
      <div class="card stat">
        <div class="k">活跃告警</div>
        <div class="v">{{ loading ? '…' : num(alerts?.firing) }}</div>
        <div class="d">
          {{ alerts ? `${alerts.apps} 个应用在响` : '无 alert:read，不可见' }}
        </div>
      </div>
      <div class="card stat">
        <div class="k">未关闭工单</div>
        <div class="v">{{ loading ? '…' : num(pendingTickets) }}</div>
        <div class="d">
          <template v-if="tickets">
            待处理 {{ tickets.open }} · 处理中 {{ tickets.in_progress }}
            <template v-if="tickets.assigned_to_me"> · 我的 {{ tickets.assigned_to_me }}</template>
          </template>
          <template v-else>无 ticket:read，不可见</template>
        </div>
      </div>
      <div class="card stat">
        <div class="k">今日作业</div>
        <div class="v">{{ loading ? '…' : num(jobs?.today) }}</div>
        <div class="d">
          <template v-if="jobs">
            成功 {{ jobs.succeeded }} · 失败 {{ jobs.failed }} · 进行中 {{ jobs.active }}
          </template>
          <template v-else>无 job:read，不可见</template>
        </div>
      </div>
    </div>

    <div class="card">
      <div class="sec"><h2>活跃告警</h2><RouterLink to="/alert">全部</RouterLink></div>
      <template v-if="firingList.length">
        <div v-for="a in firingList" :key="a.fingerprint" class="taskrow">
          <span class="dtag" style="color:var(--danger);border-color:#E8C4C4">{{ a.team_name || '告警' }}</span>
          <div>
            <div class="tt">{{ a.rule_name }}</div>
            <div class="ts">
              {{ a.app_service || a.app_id || '未归属应用' }}
              <template v-if="a.target"> · {{ a.target }}</template>
              · 触发于 {{ when(a.firing_since) }} · 值 {{ a.value }}
            </div>
          </div>
          <button class="btn ghost sm go" @click="router.push('/alert')">去看</button>
        </div>
      </template>
      <div v-else-if="alerts" class="taskrow"><div class="ts">当前没有在响的告警。</div></div>
      <div v-else class="taskrow"><div class="ts">当前身份没有 <code>alert:read</code>，看不到告警。</div></div>
    </div>
  </div>
</template>
