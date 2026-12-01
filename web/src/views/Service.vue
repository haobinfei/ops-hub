<script setup>
import { computed, onMounted, ref } from 'vue';
import PageHead from '../components/PageHead.vue';
import { api } from '../lib/api';
import { can, toast } from '../lib/store';

const apps = ref([]);
const teams = ref([]);
const teamFilter = ref('');
const loading = ref(false);

async function load() {
  loading.value = true;
  try {
    const d = await api.listAssets();
    apps.value = d.apps || [];
    teams.value = d.teams || [];
  } catch (e) {
    toast(e.message || '加载服务失败', 'bad');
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

    <div class="tabs" style="margin-bottom:10px" v-if="teams.length">
      <span class="tiny" style="padding:6px 0;color:var(--text-3)">团队</span>
      <span v-for="t in teams" :key="t" class="tab" :class="{ on: teamFilter === t }" @click="teamFilter = t">{{ t }}</span>
      <span class="tab" :class="{ on: teamFilter === '' }" @click="teamFilter = ''">全部</span>
    </div>

    <div class="card">
      <table>
        <thead>
          <tr>
            <th>应用</th>
            <th style="width:110px">归属团队</th>
            <th style="width:90px">负责人</th>
            <th style="width:60px">等级</th>
            <th>命名空间</th>
            <th style="width:90px">实例</th>
            <th style="width:74px">在响告警</th>
            <th style="width:74px">未关闭</th>
            <th style="width:84px">状态</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="a in shown" :key="a.app_id">
            <td><div class="cell-main mono">{{ a.app_id }}</div></td>
            <td class="dim">
              <span v-for="t in a.teams" :key="t" class="pill idle" style="margin-right:4px">{{ t }}</span>
              <span v-if="!a.teams.length" class="tiny">未归属</span>
            </td>
            <td class="dim">{{ a.owner || '—' }}</td>
            <td><span v-if="a.tier" class="pill" :class="a.tier === 'P1' ? 'bad' : a.tier === 'P2' ? 'warn' : 'idle'">{{ a.tier }}</span></td>
            <td class="dim mono" style="font-size:11.5px">{{ a.namespaces.join(', ') || '—' }}</td>
            <td class="mono" :class="{ 'is-off': a.desired > 0 && a.pods < a.desired }">
              {{ a.pods }}<template v-if="a.desired > 0">/{{ a.desired }}</template>
            </td>
            <td>
              <span v-if="a.firing_alerts" class="pill bad">{{ a.firing_alerts }}</span>
              <span v-else class="dim">—</span>
            </td>
            <td>
              <span v-if="a.open_tickets" class="pill warn">{{ a.open_tickets }}</span>
              <span v-else class="dim">—</span>
            </td>
            <td><span class="pill" :class="health(a).cls">{{ health(a).label }}</span></td>
          </tr>
          <tr v-if="!shown.length && !loading">
            <td colspan="9"><div class="empty">没有服务数据。检查 catalog 标签（platform.io/app-id）是否已打到 Deployment 上。</div></td>
          </tr>
        </tbody>
      </table>
    </div>
    <p class="tiny" style="margin-top:10px">
      应用清单来自集群里的 <span class="mono">platform.io/*</span> 标签（catalog）；
      团队归属来自 namespace 归属；告警/工单数是当前实时状态。
    </p>
  </div>
</template>
