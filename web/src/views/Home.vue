<script setup>
import { computed, onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import StateBlock from '../components/StateBlock.vue';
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
// 级别只在告警标签里带出来时才显示；接口没有就退回团队名，不编造级别
const sevOf = (a) => String(a.labels?.severity || '').toUpperCase();
const sevCls = (s) => (s === 'S1' || s === 'P1' ? 'p1' : s === 'S2' || s === 'P2' ? 'p2' : 'p3');
</script>

<template>
  <div class="page">
    <PageHead title="概览" sub="告警、工单、作业的真实数字，按你的权限范围统计">
      <button v-if="alerts" class="btn ghost" @click="router.push('/alert')">看活跃告警</button>
    </PageHead>

    <div v-if="err" class="card mb-4">
      <StateBlock kind="error" title="概览数据加载失败" :desc="err">
        <button class="btn ghost sm" :disabled="loading" @click="load">重试</button>
      </StateBlock>
    </div>

    <!-- 统计卡：接口只有告警 / 工单 / 作业三个域，按能力分别返回，缺哪个就是无权限 -->
    <div class="stats c3">
      <template v-if="loading">
        <div v-for="i in 3" :key="i" class="card sk-stat">
          <div class="sk sk-line w40"></div>
          <div class="sk sk-v"></div>
          <div class="sk sk-line w60"></div>
        </div>
      </template>
      <template v-else>
        <div class="card stat">
          <div class="k">活跃告警</div>
          <div class="v">{{ num(alerts?.firing) }}</div>
          <div class="d">{{ alerts ? `${alerts.apps} 个应用在响` : '无 alert:read，不可见' }}</div>
        </div>
        <div class="card stat">
          <div class="k">未关闭工单</div>
          <div class="v">{{ num(pendingTickets) }}</div>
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
          <div class="v">{{ num(jobs?.today) }}</div>
          <div class="d">
            <template v-if="jobs">
              成功 {{ jobs.succeeded }} · 失败 {{ jobs.failed }} · 进行中 {{ jobs.active }}
            </template>
            <template v-else>无 job:read，不可见</template>
          </div>
        </div>
      </template>
    </div>

    <div class="card">
      <div class="sec"><h2>活跃告警</h2><RouterLink to="/alert">全部</RouterLink></div>

      <StateBlock v-if="loading" kind="loading" :rows="3" />

      <template v-else-if="firingList.length">
        <div v-for="a in firingList" :key="a.fingerprint" class="row">
          <span v-if="sevOf(a)" class="tag" :class="sevCls(sevOf(a))">{{ sevOf(a) }}</span>
          <span v-else class="dtag danger">{{ a.team_name || '告警' }}</span>
          <div class="mid">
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

      <StateBlock
        v-else-if="alerts"
        kind="empty"
        title="当前没有在响的告警"
        desc="指标都在阈值内。最近一次评估的结果可以在告警页的「最近事件」里看到。"
      />
      <StateBlock v-else kind="noperm" desc="当前身份没有 alert:read，看不到告警。" />
    </div>
  </div>
</template>
