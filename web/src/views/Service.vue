<script setup>
import { computed, onMounted, ref } from 'vue';
import PageHead from '../components/PageHead.vue';
import StateBlock from '../components/StateBlock.vue';
import { api } from '../lib/api';
import { can, toast } from '../lib/store';

const apps = ref([]);
const teams = ref([]);
const teamFilter = ref('');
const loading = ref(true);
const err = ref('');

async function load() {
  loading.value = true;
  err.value = '';
  try {
    const d = await api.listAssets();
    apps.value = d.apps || [];
    teams.value = d.teams || [];
  } catch (e) {
    err.value = e.message || '加载服务失败';
  } finally {
    loading.value = false;
  }
}

const shown = computed(() =>
  teamFilter.value ? apps.value.filter((a) => a.teams.includes(teamFilter.value)) : apps.value);

// 健康判定：副本不齐最严重（功能受损），其次是告警在响，再次是有未关闭工单
function health(a) {
  if (a.cataloged && a.pods === 0) return { cls: 'bad', label: '无实例' };
  if (a.desired > 0 && a.pods < a.desired) return { cls: 'bad', label: '实例不足' };
  if (a.firing_alerts > 0) return { cls: 'bad', label: '有告警' };
  if (a.open_tickets > 0) return { cls: 'warn', label: '有工单' };
  return { cls: 'ok', label: '正常' };
}

function exportCSV() {
  if (!can('asset:export')) {
    toast('缺少能力 asset:export');
    return;
  }
  const head = ['应用', '归属团队', '负责人', '等级', '命名空间', 'Pod数', '期望副本', '在响告警', '未关闭工单', '状态'];
  const rows = shown.value.map((a) => [
    a.app_id, a.teams.join('|'), a.owner, a.tier, a.namespaces.join('|'),
    a.pods, a.desired, a.firing_alerts, a.open_tickets, health(a).label,
  ]);
  const csv = '\ufeff' + [head, ...rows]
    .map((r) => r.map((c) => `"${String(c ?? '').replace(/"/g, '""')}"`).join(','))
    .join('\n');
  const url = URL.createObjectURL(new Blob([csv], { type: 'text/csv;charset=utf-8' }));
  const a = document.createElement('a');
  a.href = url;
  a.download = `services-${new Date().toISOString().slice(0, 10)}.csv`;
  a.click();
  URL.revokeObjectURL(url);
  toast('已导出 ' + rows.length + ' 行');
}

function guard(cap, label) {
  if (!can(cap)) {
    toast(`缺少能力 ${cap}；接口层同样会拒绝`);
    return;
  }
  toast(`${label}还没有接入`);
}

onMounted(load);
</script>

<template>
  <div class="page">
    <PageHead title="服务" sub="业务应用：谁拥有、几个实例、现在健康吗">
      <button class="btn ghost" :class="{ 'is-off': !can('asset:export') }" @click="exportCSV">导出</button>
      <button class="btn ghost" :class="{ 'is-off': !can('asset:write') }" @click="guard('asset:write', '归属变更')">变更归属</button>
    </PageHead>

    <div class="filterbar" v-if="teams.length">
      <span class="lbl">团队</span>
      <select v-model="teamFilter" aria-label="按团队过滤">
        <option value="">全部</option>
        <option v-for="t in teams" :key="t" :value="t">{{ t }}</option>
      </select>
      <span class="cnt">共 {{ shown.length }} 个应用</span>
    </div>

    <div v-if="err" class="card">
      <StateBlock kind="error" title="服务列表加载失败" :desc="err">
        <button class="btn ghost sm" @click="load">重试</button>
      </StateBlock>
    </div>
    <div v-else-if="loading" class="card"><StateBlock kind="loading" variant="table" :rows="5" /></div>
    <div v-else-if="!shown.length" class="card">
      <StateBlock
        kind="empty"
        title="没有服务数据"
        desc="检查 catalog 标签（platform.io/app-id）是否已打到 Deployment 上。"
      />
    </div>
    <div v-else class="card">
      <div class="tablewrap">
        <table>
          <thead>
            <tr>
              <th>应用</th>
              <th style="width:110px">归属团队</th>
              <th style="width:90px">负责人</th>
              <th style="width:60px">等级</th>
              <th>命名空间</th>
              <th style="width:90px" class="num">实例</th>
              <th style="width:84px" class="num">在响告警</th>
              <th style="width:74px" class="num">未关闭</th>
              <th style="width:84px">状态</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="a in shown" :key="a.app_id">
              <td><div class="cell-main mono">{{ a.app_id }}</div></td>
              <td class="dim nowrap">
                <span v-for="t in a.teams" :key="t" class="pill idle mr-1">{{ t }}</span>
                <span v-if="!a.teams.length" class="tiny">未归属</span>
              </td>
              <td class="dim">{{ a.owner || '—' }}</td>
              <td><span v-if="a.tier" class="pill" :class="a.tier === 'P1' ? 'bad' : a.tier === 'P2' ? 'warn' : 'idle'">{{ a.tier }}</span></td>
              <td class="dim mono">{{ a.namespaces.join(', ') || '—' }}</td>
              <td class="mono num" :class="{ 'c-bad': a.desired > 0 && a.pods < a.desired }">
                {{ a.pods }}<template v-if="a.desired > 0">/{{ a.desired }}</template>
              </td>
              <td class="num">
                <span v-if="a.firing_alerts" class="pill bad">{{ a.firing_alerts }}</span>
                <span v-else class="dim">—</span>
              </td>
              <td class="num">
                <span v-if="a.open_tickets" class="pill warn">{{ a.open_tickets }}</span>
                <span v-else class="dim">—</span>
              </td>
              <td><span class="pill" :class="health(a).cls">{{ health(a).label }}</span></td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>

    <p class="tiny mt-3">
      应用清单来自集群里的 <span class="mono">platform.io/*</span> 标签（catalog）；
      团队归属来自 namespace 归属；告警/工单数是当前实时状态。
    </p>
  </div>
</template>
