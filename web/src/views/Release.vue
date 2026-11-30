<script setup>
import { computed, onMounted, ref } from 'vue';
import PageHead from '../components/PageHead.vue';
import { api } from '../lib/api';
import { toast } from '../lib/store';

const delivery = ref(null);
const dErr = ref('');
const apps = ref([]);
const unmanaged = ref([]);
const clusterMem = ref(0);
const clusterCPU = ref(0);
const loading = ref(false);
const err = ref('');
const sortBy = ref('mem');   // mem | cpu | restarts

const TIER_CLS = { P0: 'bad', P1: 'warn', P2: 'idle' };

async function load() {
  loading.value = true;
  err.value = '';
  dErr.value = '';
  try {
    const d = await api.effiApps();
    apps.value = d.apps || [];
    unmanaged.value = d.unmanaged || [];
    clusterMem.value = d.cluster_mem || 0;
    clusterCPU.value = d.cluster_cpu || 0;
  } catch (e) {
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
  try {
    delivery.value = await api.effiDelivery(7);
  } catch (e) {
    dErr.value = e.message || '交付指标不可用';
  }
}

// 秒 → 「3m12s」
function dur(sec) {
  if (!sec) return '—';
  const m = Math.floor(sec / 60), s2 = sec % 60;
  return m ? `${m}m${String(s2).padStart(2, '0')}s` : `${s2}s`;
}
const maxBar = computed(() => Math.max(1, ...((delivery.value?.trend) || []).map((d) => d.success + d.failed)));

const rows = computed(() => {
  const list = [...apps.value];
  const key = { mem: 'mem_bytes', cpu: 'cpu_cores', restarts: 'restarts_5m' }[sortBy.value];
  return list.sort((a, b) => b[key] - a[key]);
});

const totalMem = computed(() => apps.value.reduce((s, a) => s + a.mem_bytes, 0));
const totalCPU = computed(() => apps.value.reduce((s, a) => s + a.cpu_cores, 0));
const totalPods = computed(() => apps.value.reduce((s, a) => s + a.pods, 0));

const gb = (b) => (b >= 1e9 ? (b / 1e9).toFixed(2) + ' GB' : (b / 1e6).toFixed(0) + ' MB');
const pct = (x) => (x * 100).toFixed(1) + '%';

// 利用率配色：<30% 红（申请浪费），30-60% 黄，>60% 绿
function utilColor(u) {
  if (!u) return 'var(--text-3, #999)';
  if (u < 0.3) return 'var(--bad, #B4443C)';
  if (u < 0.6) return '#B07A1E';
  return 'var(--ok, #3F8F5B)';
}

onMounted(load);
</script>

<template>
  <div class="page">
    <PageHead title="效能" sub="按应用看资源占用与稳定性；数据来自 catalog 维度的物化指标">
      <span class="tiny" v-if="apps.length">
        纳管 {{ apps.length }} 个应用 · {{ totalPods }} 个 Pod · {{ gb(totalMem) }} / 集群 {{ gb(clusterMem) }}
        （{{ (totalMem / (clusterMem || 1) * 100).toFixed(1) }}%）
      </span>
    </PageHead>

    <!-- 交付：来自 GitLab CI -->
    <div v-if="dErr" class="card" style="padding:14px;margin-bottom:12px">
      <div style="font-size:13px;font-weight:500">交付指标不可用</div>
      <p class="tiny" style="margin-top:4px">{{ dErr }}</p>
    </div>

    <template v-if="delivery">
      <div class="kpis" style="display:grid;grid-template-columns:repeat(4,1fr);gap:10px;margin-bottom:12px">
        <div class="card" style="padding:14px 16px">
          <div class="tiny">发版频率</div>
          <div style="font-size:22px;font-weight:600;margin-top:4px">{{ delivery.release_freq_per_week.toFixed(1) }}<span class="tiny" style="font-weight:400"> 次/周</span></div>
          <div class="tiny" style="margin-top:2px">近 {{ delivery.window_days }} 天成功 {{ delivery.releases }} 次</div>
        </div>
        <div class="card" style="padding:14px 16px">
          <div class="tiny">交付时长（中位）</div>
          <div style="font-size:22px;font-weight:600;margin-top:4px">{{ dur(delivery.lead_median_sec) }}</div>
          <div class="tiny" style="margin-top:2px">提交 → 流水线成功（不含 ArgoCD 同步）</div>
        </div>
        <div class="card" style="padding:14px 16px">
          <div class="tiny">构建时长（中位）</div>
          <div style="font-size:22px;font-weight:600;margin-top:4px">{{ dur(delivery.build_median_sec) }}</div>
          <div class="tiny" style="margin-top:2px">成功流水线的 duration</div>
        </div>
        <div class="card" style="padding:14px 16px">
          <div class="tiny">变更失败率</div>
          <div style="font-size:22px;font-weight:600;margin-top:4px"
               :style="{ color: delivery.change_failure_rate > 0.15 ? 'var(--bad, #B4443C)' : 'inherit' }">
            {{ (delivery.change_failure_rate * 100).toFixed(0) }}%
          </div>
          <div class="tiny" style="margin-top:2px">失败 {{ delivery.failed }} / 完成 {{ delivery.success + delivery.failed }}</div>
        </div>
      </div>

      <div class="card" style="margin-bottom:12px">
        <div class="sec"><h2>近 {{ delivery.window_days }} 天流水线</h2>
          <span class="tiny">{{ delivery.success }} 成功 · {{ delivery.failed }} 失败 · {{ delivery.other }} 跳过/取消</span></div>
        <div style="display:flex;align-items:flex-end;gap:10px;padding:12px 16px;height:110px">
          <div v-for="d in delivery.trend" :key="d.day" style="flex:1;display:flex;flex-direction:column;align-items:center;gap:4px">
            <div style="display:flex;flex-direction:column;justify-content:flex-end;height:70px;width:100%;gap:2px">
              <div :style="{ height: (d.failed / maxBar * 100) + '%', background: 'var(--bad, #B4443C)', borderRadius: '2px 2px 0 0' }" />
              <div :style="{ height: (d.success / maxBar * 100) + '%', background: 'var(--ok, #3F8F5B)', borderRadius: '2px 2px 0 0' }" />
            </div>
            <span class="tiny" style="font-size:10px">{{ d.day.slice(5) }}</span>
          </div>
          <div v-if="!delivery.trend.length" class="tiny" style="margin:auto">窗口内没有流水线</div>
        </div>
      </div>

      <div class="card" style="margin-bottom:16px">
        <div class="sec"><h2>最近流水线</h2><span class="tiny">{{ delivery.project }} · {{ delivery.generated_at }}</span></div>
        <table>
          <thead><tr><th style="width:80px">#</th><th style="width:150px">ref</th><th style="width:90px">状态</th><th style="width:90px">构建</th><th style="width:90px">交付</th><th>时间</th></tr></thead>
          <tbody>
            <tr v-for="p in delivery.recent" :key="p.id">
              <td class="mono dim" style="font-size:11.5px">{{ p.id }}</td>
              <td class="mono" style="font-size:11.5px">{{ p.ref }}</td>
              <td><span class="pill" :class="p.status === 'success' ? 'ok' : p.status === 'failed' ? 'bad' : 'idle'">{{ p.status }}</span></td>
              <td class="mono">{{ dur(p.duration_sec) }}</td>
              <td class="mono">{{ dur(p.lead_sec) }}</td>
              <td class="mono dim" style="font-size:11px">{{ (p.at || '').replace('T', ' ').slice(0, 19) }}</td>
            </tr>
            <tr v-if="!delivery.recent.length"><td colspan="6"><div class="empty">窗口内没有流水线</div></td></tr>
          </tbody>
        </table>
      </div>
    </template>

    <div class="sec" style="margin:18px 0 8px"><h2>运行时资源</h2><span class="tiny">按应用聚合，来自 catalog 维度的物化指标</span></div>

    <div v-if="err" class="card" style="padding:16px">
      <div style="font-size:13px;font-weight:500">指标后端不可用</div>
      <p class="tiny" style="margin-top:6px">{{ err }}</p>
      <p class="tiny" style="margin-top:4px">检查 core 的 VICTORIAMETRICS_URL，以及 recording rules 是否在产出。</p>
    </div>

    <div class="tabs" style="margin-bottom:12px" v-if="apps.length">
      <span v-for="s in [['mem','按内存'], ['cpu','按 CPU'], ['restarts','按重启']]"
            :key="s[0]" class="tab" :class="{ on: sortBy === s[0] }" @click="sortBy = s[0]">{{ s[1] }}</span>
    </div>

    <div class="card">
      <table>
        <thead>
          <tr>
            <th style="width:180px">应用</th>
            <th style="width:70px">级别</th>
            <th style="width:130px">负责人</th>
            <th style="width:70px">Pod</th>
            <th style="width:170px">内存</th>
            <th style="width:150px">CPU</th>
            <th style="width:150px">申请 / 实际</th>
            <th style="width:80px">重启</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="a in rows" :key="a.app_id">
            <td>
              <div class="cell-main mono">{{ a.app_id }}</div>
              <div class="cell-sub" v-if="a.namespaces && a.namespaces.length > 1">
                <span v-for="(n, i) in a.namespaces" :key="n.namespace">
                  <template v-if="i"> · </template>{{ n.namespace }} {{ n.pods }}
                </span>
              </div>
            </td>
            <td><span v-if="a.app_tier" class="pill" :class="TIER_CLS[a.app_tier] || 'idle'">{{ a.app_tier }}</span></td>
            <td class="dim">{{ a.app_owner || '—' }}</td>
            <td class="mono">{{ a.pods }}</td>
            <td>
              <div style="display:flex;align-items:center;gap:8px">
                <span class="mono" style="font-size:12px;min-width:62px">{{ gb(a.mem_bytes) }}</span>
                <div style="flex:1;height:5px;background:var(--border);border-radius:3px;overflow:hidden">
                  <div :style="{ width: Math.max(1, Math.min(100, a.mem_share * 100)) + '%', height: '100%', background: 'var(--accent)' }" />
                </div>
                <span class="tiny" style="min-width:38px;text-align:right">{{ pct(a.mem_share) }}</span>
              </div>
            </td>
            <td>
              <div style="display:flex;align-items:center;gap:8px">
                <span class="mono" style="font-size:12px;min-width:44px">{{ a.cpu_cores.toFixed(2) }}</span>
                <div style="flex:1;height:5px;background:var(--border);border-radius:3px;overflow:hidden">
                  <div :style="{ width: Math.max(1, Math.min(100, a.cpu_share * 100)) + '%', height: '100%', background: 'var(--ok, #3F8F5B)' }" />
                </div>
                <span class="tiny" style="min-width:34px;text-align:right">{{ pct(a.cpu_share) }}</span>
              </div>
              <div class="tiny" style="margin-top:2px" v-if="a.req_cpu">
                申请 {{ a.req_cpu.toFixed(2) }} · 利用
                <span :style="{ color: utilColor(a.cpu_util) }">{{ (a.cpu_util * 100).toFixed(0) }}%</span>
              </div>
            </td>
            <td>
              <div class="tiny" style="line-height:1.5">
                <span class="mono">{{ gb(a.req_mem_bytes) }}</span> / <span class="mono">{{ gb(a.mem_bytes) }}</span>
              </div>
              <div style="display:flex;align-items:center;gap:6px;margin-top:3px">
                <div style="flex:1;height:4px;background:var(--border);border-radius:2px;overflow:hidden">
                  <div :style="{ width: Math.min(100, (a.mem_util || 0) * 100) + '%', height: '100%',
                                 background: utilColor(a.mem_util) }" />
                </div>
                <span class="tiny" style="min-width:34px;text-align:right"
                      :style="{ color: utilColor(a.mem_util) }">{{ a.req_mem_bytes ? (a.mem_util * 100).toFixed(0) + '%' : '—' }}</span>
              </div>
              <div class="tiny" style="margin-top:2px">上限 {{ gb(a.lim_mem_bytes) }}</div>
            </td>
            <td>
              <span class="mono" :class="{ 'c-bad': a.restarts_5m > 0 }">{{ a.restarts_5m.toFixed(0) }}</span>
            </td>
          </tr>
          <tr v-if="!rows.length && !loading && !err">
            <td colspan="8">
              <div class="empty">
                没有数据。要么 recording rules 还没产出（等一两分钟），
                要么集群里的 Pod 没有打 <span class="mono">platform.io/app-id</span> 标签。
              </div>
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <div class="card" style="margin-top:12px" v-if="unmanaged.length">
      <div class="sec"><h2>未纳管的工作负载</h2>
        <span class="tiny">没有 platform.io/app-id 标签；标了 platform.io/monitored=false 的平台组件不在此列</span></div>
      <table>
        <thead><tr><th>命名空间</th><th style="width:80px">Pod</th><th style="width:90px">CPU</th><th style="width:110px">内存</th></tr></thead>
        <tbody>
          <tr v-for="u in unmanaged" :key="u.namespace">
            <td class="mono" style="font-size:12px">{{ u.namespace }}</td>
            <td class="mono">{{ u.pods.toFixed(0) }}</td>
            <td class="mono">{{ u.cpu_cores.toFixed(2) }}</td>
            <td class="mono">{{ gb(u.mem_bytes) }}</td>
          </tr>
        </tbody>
      </table>
    </div>

    <p class="tiny" style="margin-top:10px">
      内存与 CPU 是「该应用所有容器之和」；百分比是**占集群总量**（含未纳管），不是占纳管应用之和。
      重启数取近 5 分钟增量。「申请 / 实际」是内存口径：申请来自 Pod 声明的 requests，
      实际是 working set —— 低于 30% 标红，说明配额申请得虚高。
    </p>
  </div>
</template>
