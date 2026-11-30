<script setup>
import { computed, onMounted, ref } from 'vue';
import PageHead from '../components/PageHead.vue';
import { api } from '../lib/api';
import { toast } from '../lib/store';

const apps = ref([]);
const loading = ref(false);
const err = ref('');
const sortBy = ref('mem');   // mem | cpu | restarts

const TIER_CLS = { P0: 'bad', P1: 'warn', P2: 'idle' };

async function load() {
  loading.value = true;
  err.value = '';
  try {
    const d = await api.effiApps();
    apps.value = d.apps || [];
  } catch (e) {
    err.value = e.message || '加载失败';
    toast(err.value, 'bad');
  } finally {
    loading.value = false;
  }
}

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

onMounted(load);
</script>

<template>
  <div class="page">
    <PageHead title="效能" sub="按应用看资源占用与稳定性；数据来自 catalog 维度的物化指标">
      <span class="tiny" v-if="apps.length">
        {{ apps.length }} 个应用 · {{ totalPods }} 个 Pod · {{ gb(totalMem) }} 内存 · {{ totalCPU.toFixed(2) }} 核
      </span>
    </PageHead>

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
            <th style="width:190px">内存</th>
            <th style="width:170px">CPU</th>
            <th style="width:100px">重启(5m)</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="a in rows" :key="a.app_id">
            <td><div class="cell-main mono">{{ a.app_id }}</div></td>
            <td><span v-if="a.app_tier" class="pill" :class="TIER_CLS[a.app_tier] || 'idle'">{{ a.app_tier }}</span></td>
            <td class="dim">{{ a.app_owner || '—' }}</td>
            <td class="mono">{{ a.pods }}</td>
            <td>
              <div style="display:flex;align-items:center;gap:8px">
                <span class="mono" style="font-size:12px;min-width:62px">{{ gb(a.mem_bytes) }}</span>
                <div style="flex:1;height:5px;background:var(--border);border-radius:3px;overflow:hidden">
                  <div :style="{ width: Math.min(100, a.mem_share * 100 * 3) + '%', height: '100%', background: 'var(--accent)' }" />
                </div>
                <span class="tiny" style="min-width:38px;text-align:right">{{ pct(a.mem_share) }}</span>
              </div>
            </td>
            <td>
              <div style="display:flex;align-items:center;gap:8px">
                <span class="mono" style="font-size:12px;min-width:48px">{{ a.cpu_cores.toFixed(2) }}</span>
                <div style="flex:1;height:5px;background:var(--border);border-radius:3px;overflow:hidden">
                  <div :style="{ width: Math.min(100, a.cpu_share * 100 * 3) + '%', height: '100%', background: 'var(--ok, #3F8F5B)' }" />
                </div>
                <span class="tiny" style="min-width:38px;text-align:right">{{ pct(a.cpu_share) }}</span>
              </div>
            </td>
            <td>
              <span class="mono" :class="{ 'c-bad': a.restarts_5m > 0 }">{{ a.restarts_5m.toFixed(0) }}</span>
            </td>
          </tr>
          <tr v-if="!rows.length && !loading && !err">
            <td colspan="7">
              <div class="empty">
                没有数据。要么 recording rules 还没产出（等一两分钟），
                要么集群里的 Pod 没有打 <span class="mono">platform.io/app-id</span> 标签。
              </div>
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <p class="tiny" style="margin-top:10px">
      内存与 CPU 是「该应用所有容器之和」；占比条按相对最大值缩放（不是占集群容量的比例）。
      重启数取近 5 分钟增量。
    </p>
  </div>
</template>
