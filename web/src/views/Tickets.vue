<script setup>
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import { api } from '../lib/api';
import { toast } from '../lib/store';

const route = useRoute();
const router = useRouter();

const tickets = ref([]);
const total = ref(0);
const PAGE = 50;
const groups = ref([]);
const loading = ref(false);
const statusFilter = ref('');
const detail = ref(null);

const STATUS = {
  open: { label: '待处理', cls: 'bad' },
  in_progress: { label: '处理中', cls: 'run' },
  resolved: { label: '已解决', cls: 'ok' },
  closed: { label: '已关闭', cls: 'idle' },
};
const SEVERITY_CLS = { S1: 'bad', S2: 'warn', S3: 'idle', S4: 'idle' };

const statusOf = (s) => STATUS[s] || { label: s, cls: 'idle' };

async function load() {
  loading.value = true;
  try {
    const d = await api.listTickets({ status: statusFilter.value, limit: PAGE, offset: 0 });
    tickets.value = d.tickets || [];
    total.value = d.total || 0;
    groups.value = d.groups || [];
  } catch (e) {
    toast(e.message || '加载工单失败', 'bad');
  } finally {
    loading.value = false;
  }
}

// 加载更多是追加，不是翻页 —— 工单流不需要页码
async function loadMore() {
  loading.value = true;
  try {
    const d = await api.listTickets({ status: statusFilter.value, limit: PAGE, offset: tickets.value.length });
    tickets.value = tickets.value.concat(d.tickets || []);
    total.value = d.total || 0;
  } catch (e) {
    toast(e.message || '加载失败', 'bad');
  } finally {
    loading.value = false;
  }
}

async function open(id) {
  try {
    detail.value = await api.getTicket(id);
  } catch (e) {
    toast(e.message || '加载详情失败', 'bad');
  }
}

function close() {
  detail.value = null;
  if (route.params.id) router.replace('/ticket');
}

const fmt = (s) => (s ? s.replace('T', ' ').slice(0, 16) : '—');

onMounted(load);
watch(statusFilter, load);
watch(
  () => route.params.id,
  (id) => { if (id) open(id); },
  { immediate: true },
);
</script>

<template>
  <div class="page">
    <PageHead title="工单" sub="从 portal 迁入；按业务组范围过滤，看不到的组连单子都不下发">
      <span class="tiny">共 {{ total }} 条 · 可见业务组 {{ groups.length }} 个</span>
    </PageHead>

    <div class="tabs" style="margin-bottom:12px">
      <span v-for="s in [['', '全部'], ['open', '待处理'], ['in_progress', '处理中'], ['resolved', '已解决'], ['closed', '已关闭']]"
            :key="s[0]" class="tab" :class="{ on: statusFilter === s[0] }" @click="statusFilter = s[0]">
        {{ s[1] }}
      </span>
    </div>

    <div class="card">
      <table>
        <thead>
          <tr><th style="width:150px">编号</th><th>标题</th><th style="width:80px">级别</th><th style="width:100px">状态</th><th style="width:140px">业务组</th><th style="width:110px">创建人</th><th style="width:140px">创建时间</th></tr>
        </thead>
        <tbody>
          <tr v-for="t in tickets" :key="t.id" style="cursor:pointer" @click="open(t.id)">
            <td class="mono dim" style="font-size:11.5px">{{ t.code }}</td>
            <td><div class="cell-main">{{ t.title }}</div></td>
            <td><span class="pill" :class="SEVERITY_CLS[t.severity] || 'idle'">{{ t.severity }}</span></td>
            <td><span class="pill" :class="statusOf(t.status).cls">{{ statusOf(t.status).label }}</span></td>
            <td class="dim mono" style="font-size:11.5px">{{ t.busi_group_id }}</td>
            <td class="dim">{{ t.creator_name || t.creator_email || '—' }}</td>
            <td class="dim mono" style="font-size:11px">{{ fmt(t.created_at) }}</td>
          </tr>
          <tr v-if="!tickets.length && !loading">
            <td colspan="7"><div class="empty">没有工单。要么还没迁移数据，要么你能看的业务组里确实没有。</div></td>
          </tr>
        </tbody>
      </table>
      <div v-if="tickets.length < total" style="padding:12px;text-align:center;border-top:1px solid var(--border)">
        <button class="btn ghost sm" :disabled="loading" @click="loadMore">
          {{ loading ? '加载中…' : `加载更多（还有 ${total - tickets.length} 条）` }}
        </button>
      </div>
    </div>

    <!-- 详情抽屉 -->
    <template v-if="detail">
      <div class="dr-bg" @click="close" />
      <aside class="drawer" @click.stop>
        <header>
          <div style="display:flex;align-items:center;gap:8px;margin-bottom:5px">
            <span class="pill" :class="statusOf(detail.status).cls">{{ statusOf(detail.status).label }}</span>
            <span class="pill" :class="SEVERITY_CLS[detail.severity] || 'idle'">{{ detail.severity }}</span>
            <span class="tiny mono">{{ detail.code }}</span>
          </div>
          <h2>{{ detail.title }}</h2>
          <p>{{ detail.busi_group_id }} · {{ detail.creator_name || detail.creator_email }} 创建于 {{ fmt(detail.created_at) }}</p>
        </header>
        <div class="dbody">
          <div class="dsec">
            <h3>描述</h3>
            <div style="font-size:12.5px;line-height:1.75;white-space:pre-wrap">{{ detail.description || '（空）' }}</div>
          </div>
          <div class="dsec">
            <h3>处理人</h3>
            <div style="font-size:12.5px">{{ detail.assignee_name || detail.assignee_email || '未指派' }}</div>
          </div>
          <div class="dsec">
            <h3>时间线</h3>
            <div class="hstats" style="flex-wrap:wrap;gap:14px">
              <div><b style="font-size:12px">{{ fmt(detail.created_at) }}</b>创建</div>
              <div><b style="font-size:12px">{{ fmt(detail.acknowledged_at) }}</b>认领</div>
              <div><b style="font-size:12px">{{ fmt(detail.resolved_at) }}</b>解决</div>
              <div><b style="font-size:12px">{{ fmt(detail.closed_at) }}</b>关闭</div>
            </div>
          </div>
          <div v-if="detail.root_cause" class="dsec">
            <h3>根因</h3>
            <div class="dnote ok">{{ detail.root_cause }}</div>
          </div>
          <div v-if="detail.resolution" class="dsec">
            <h3>处理过程</h3>
            <div style="font-size:12.5px;line-height:1.75;white-space:pre-wrap">{{ detail.resolution }}</div>
          </div>
          <div v-if="detail.review" class="dsec">
            <h3>复盘</h3>
            <div style="font-size:12.5px;line-height:1.75;white-space:pre-wrap">{{ detail.review }}</div>
          </div>
        </div>
        <footer>
          <button class="btn ghost sm" @click="close">关闭</button>
          <div class="right"><span class="tiny">只读 —— 编辑与流转在迁库完成后才开放</span></div>
        </footer>
      </aside>
    </template>
  </div>
</template>
