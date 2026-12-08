<script setup>
import { computed, onMounted, ref } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import StateBlock from '../components/StateBlock.vue';
import { api } from '../lib/api';
import { byKey, pageOf } from '../domains';
import { PAGES } from '../data/mock';

const route = useRoute();
const domain = byKey('release');
// 子页走路由：/release/list 发布单（已做），其余三页标「待建」
const page = computed(() => pageOf(domain, route.params.page));

const delivery = ref(null);
const dErr = ref('');
const apps = ref([]);
const unmanaged = ref([]);
const clusterMem = ref(0);
const clusterCPU = ref(0);
const loading = ref(true);
const err = ref('');
const sortBy = ref('mem');   // mem | cpu | restarts

const SORTS = [['mem', '按内存'], ['cpu', '按 CPU'], ['restarts', '按重启']];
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
    const d = await api.effiDelivery(7);
    // 后端曾经在「窗口内没有流水线」时把 recent 编成 null（nil slice），
    // 前端读 .length 就崩了整页。这里统一把数组兜成 []：页面该显示空态，不该白屏。
    delivery.value = d
      ? { ...d, trend: d.trend || [], recent: d.recent || [] }
      : null;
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
const utilCls = (u) => (!u ? '' : u < 0.3 ? 'bad' : u < 0.6 ? 'warn' : 'ok');

onMounted(load);
</script>

<template>
  <div class="page">
    <SubNav site="release" :pages="PAGES.release" :current="page.k" />

    <!-- ============ 发布单（已实现） ============ -->
    <template v-if="page.k === 'list'">
      <PageHead title="效能" sub="按应用看资源占用与稳定性；数据来自 catalog 维度的物化指标">
        <span class="tiny" v-if="apps.length">
          纳管 {{ apps.length }} 个应用 · {{ totalPods }} 个 Pod · {{ gb(totalMem) }} / 集群 {{ gb(clusterMem) }}
          （{{ (totalMem / (clusterMem || 1) * 100).toFixed(1) }}%）
        </span>
      </PageHead>

      <!-- 交付：来自 GitLab CI -->
      <div v-if="dErr" class="card mb-4">
        <StateBlock kind="error" title="交付指标不可用" :desc="dErr" />
      </div>

      <template v-if="delivery">
        <div class="stats">
          <div class="card stat">
            <div class="k">发版频率</div>
            <div class="v">{{ delivery.release_freq_per_week.toFixed(1) }}<span class="tiny"> 次/周</span></div>
            <div class="d">近 {{ delivery.window_days }} 天成功 {{ delivery.releases }} 次</div>
          </div>
          <div class="card stat">
            <div class="k">交付时长（中位）</div>
            <div class="v">{{ dur(delivery.lead_median_sec) }}</div>
            <div class="d">提交 → 流水线成功（不含 ArgoCD 同步）</div>
          </div>
          <div class="card stat">
            <div class="k">构建时长（中位）</div>
            <div class="v">{{ dur(delivery.build_median_sec) }}</div>
            <div class="d">成功流水线的 duration</div>
          </div>
          <div class="card stat">
            <div class="k">变更失败率</div>
            <div class="v" :class="{ 'c-bad': delivery.change_failure_rate > 0.15 }">{{ (delivery.change_failure_rate * 100).toFixed(0) }}%</div>
            <div class="d">失败 {{ delivery.failed }} / 完成 {{ delivery.success + delivery.failed }}</div>
          </div>
        </div>

        <div class="card mb-4">
          <div class="sec">
            <h2>近 {{ delivery.window_days }} 天流水线</h2>
            <span class="tiny">{{ delivery.success }} 成功 · {{ delivery.failed }} 失败 · {{ delivery.other }} 跳过/取消</span>
          </div>
          <StateBlock v-if="!delivery.trend.length" kind="empty" title="窗口内没有流水线" />
          <div v-else class="trend">
            <div v-for="d in delivery.trend" :key="d.day" class="col">
              <div class="stack">
                <div class="seg" :style="{ height: (d.failed / maxBar * 100) + '%', background: 'var(--danger)' }" />
                <div class="seg" :style="{ height: (d.success / maxBar * 100) + '%', background: 'var(--ok)' }" />
              </div>
              <span class="day">{{ d.day.slice(5) }}</span>
            </div>
          </div>
        </div>

        <div class="card mb-4">
          <div class="sec"><h2>最近流水线</h2><span class="tiny">{{ delivery.project }} · {{ delivery.generated_at }}</span></div>
          <div v-if="delivery.recent.length" class="tablewrap">
            <table>
              <thead><tr><th style="width:80px">#</th><th style="width:150px">ref</th><th style="width:90px">状态</th><th style="width:90px">构建</th><th style="width:90px">交付</th><th>时间</th></tr></thead>
              <tbody>
                <tr v-for="p in delivery.recent" :key="p.id">
                  <td class="mono dim nowrap">{{ p.id }}</td>
                  <td class="mono nowrap">{{ p.ref }}</td>
                  <td><span class="pill" :class="p.status === 'success' ? 'ok' : p.status === 'failed' ? 'bad' : 'idle'">{{ p.status }}</span></td>
                  <td class="mono nowrap">{{ dur(p.duration_sec) }}</td>
                  <td class="mono nowrap">{{ dur(p.lead_sec) }}</td>
                  <td class="mono dim nowrap">{{ (p.at || '').replace('T', ' ').slice(0, 19) }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <StateBlock v-if="!delivery.recent.length" kind="empty" title="窗口内没有流水线" />
        </div>
      </template>

      <div class="sec mb-2 mt-3"><h2>运行时资源</h2><span class="tiny">按应用聚合，来自 catalog 维度的物化指标</span></div>

      <div class="filterbar">
        <span class="lbl">排序</span>
        <select v-model="sortBy" aria-label="排序方式">
          <option v-for="s in SORTS" :key="s[0]" :value="s[0]">{{ s[1] }}</option>
        </select>
        <span class="cnt">共 {{ rows.length }} 个应用</span>
      </div>

      <div v-if="err" class="card">
        <StateBlock
          kind="error"
          title="指标后端不可用"
          :desc="`${err} · 检查 core 的 VICTORIAMETRICS_URL，以及 recording rules 是否在产出。`"
        >
          <button class="btn ghost sm" @click="load">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="loading" class="card"><StateBlock kind="loading" variant="table" :rows="5" /></div>
      <div v-else-if="!rows.length" class="card">
        <StateBlock
          kind="empty"
          title="没有数据"
          desc="要么 recording rules 还没产出（等一两分钟），要么集群里的 Pod 没有打 platform.io/app-id 标签。"
        />
      </div>
      <div v-else class="card">
        <div class="tablewrap">
          <table>
            <thead>
              <tr>
                <th style="width:180px">应用</th><th style="width:70px">级别</th><th style="width:130px">负责人</th>
                <th style="width:70px" class="num">Pod</th><th style="width:170px">内存</th><th style="width:150px">CPU</th>
                <th style="width:150px">申请 / 实际</th><th style="width:80px" class="num">重启</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="a in rows" :key="a.app_id">
                <td>
                  <div class="cell-main mono">{{ a.app_id }}</div>
                  <div v-if="a.namespaces && a.namespaces.length > 1" class="cell-sub">
                    <span v-for="(n, i) in a.namespaces" :key="n.namespace">
                      <template v-if="i"> · </template>{{ n.namespace }} {{ n.pods }}
                    </span>
                  </div>
                </td>
                <td><span v-if="a.app_tier" class="pill" :class="TIER_CLS[a.app_tier] || 'idle'">{{ a.app_tier }}</span></td>
                <td class="dim">{{ a.app_owner || '—' }}</td>
                <td class="mono num">{{ a.pods }}</td>
                <td>
                  <div class="utilcell">
                    <span class="mono minw62">{{ gb(a.mem_bytes) }}</span>
                    <div class="utilbar"><i :style="{ width: Math.max(1, Math.min(100, a.mem_share * 100)) + '%' }" /></div>
                    <span class="tiny minw38">{{ pct(a.mem_share) }}</span>
                  </div>
                </td>
                <td>
                  <div class="utilcell">
                    <span class="mono minw44">{{ a.cpu_cores.toFixed(2) }}</span>
                    <div class="utilbar ok"><i :style="{ width: Math.max(1, Math.min(100, a.cpu_share * 100)) + '%' }" /></div>
                    <span class="tiny minw34">{{ pct(a.cpu_share) }}</span>
                  </div>
                  <div v-if="a.req_cpu" class="tiny mt-2">
                    申请 {{ a.req_cpu.toFixed(2) }} · 利用
                    <span :class="`c-${utilCls(a.cpu_util) || 'warn'}`">{{ (a.cpu_util * 100).toFixed(0) }}%</span>
                  </div>
                </td>
                <td>
                  <div class="tiny">
                    <span class="mono">{{ gb(a.req_mem_bytes) }}</span> / <span class="mono">{{ gb(a.mem_bytes) }}</span>
                  </div>
                  <div class="utilcell mt-2">
                    <div class="utilbar thin"><i :class="utilCls(a.mem_util)" :style="{ width: Math.min(100, (a.mem_util || 0) * 100) + '%' }" /></div>
                    <span class="tiny minw34" :class="`c-${utilCls(a.mem_util) || 'warn'}`">{{ a.req_mem_bytes ? (a.mem_util * 100).toFixed(0) + '%' : '—' }}</span>
                  </div>
                  <div class="tiny mt-2">上限 {{ gb(a.lim_mem_bytes) }}</div>
                </td>
                <td class="num">
                  <span class="mono" :class="{ 'c-bad': a.restarts_5m > 0 }">{{ a.restarts_5m.toFixed(0) }}</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <div v-if="unmanaged.length" class="card mt-3">
        <div class="sec">
          <h2>未纳管的工作负载</h2>
          <span class="tiny">没有 platform.io/app-id 标签；标了 platform.io/monitored=false 的平台组件不在此列</span>
        </div>
        <div class="tablewrap">
          <table>
            <thead><tr><th>命名空间</th><th style="width:80px" class="num">Pod</th><th style="width:90px" class="num">CPU</th><th style="width:110px" class="num">内存</th></tr></thead>
            <tbody>
              <tr v-for="u in unmanaged" :key="u.namespace">
                <td class="mono">{{ u.namespace }}</td>
                <td class="mono num">{{ u.pods.toFixed(0) }}</td>
                <td class="mono num">{{ u.cpu_cores.toFixed(2) }}</td>
                <td class="mono num">{{ gb(u.mem_bytes) }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <p class="tiny mt-3">
        内存与 CPU 是「该应用所有容器之和」；百分比是**占集群总量**（含未纳管），不是占纳管应用之和。
        重启数取近 5 分钟增量。「申请 / 实际」是内存口径：申请来自 Pod 声明的 requests，
        实际是 working set —— 低于 30% 标红，说明配额申请得虚高。
      </p>
    </template>

    <!-- ============ 待建子页 ============ -->
    <template v-else>
      <PageHead :title="page.n" sub="这一页还没做，下面是已经定下来的内容范围" />
      <div class="card">
        <div class="tpanel">
          <h2>计划内容</h2>
          <ul class="tlist">
            <li v-for="(d, i) in page.d" :key="i">{{ d }}</li>
          </ul>
          <div class="thint">等后端把灰度观察窗 / 版本时间线 / 应用矩阵的数据接口做出来再实现；在此之前不展示假数据。</div>
        </div>
      </div>
    </template>
  </div>
</template>
