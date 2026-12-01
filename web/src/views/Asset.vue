<script setup>
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import TodoPanel from '../components/TodoPanel.vue';
import { PAGES } from '../data/mock';
import { api } from '../lib/api';
import { can, toast } from '../lib/store';

const route = useRoute();
const pages = PAGES.asset;
const page = computed(() => pages.find((p) => p.k === (route.params.page || 'list')) || pages[0]);

const apps = ref([]);
const teams = ref([]);
const teamFilter = ref('');
const loading = ref(false);

const middleware = ref([]);
const nodes = ref([]);

// 按子页懒加载：切到哪页查哪页，服务台账的团队筛选不影响另两页
async function load() {
  loading.value = true;
  try {
    if (page.value.k === 'list') {
      const d = await api.listAssets();
      apps.value = d.apps || [];
      teams.value = d.teams || [];
    } else if (page.value.k === 'middleware') {
      const d = await api.listMiddleware();
      middleware.value = d.middleware || [];
    } else if (page.value.k === 'nodes') {
      const d = await api.listNodes();
      nodes.value = d.nodes || [];
    }
  } catch (e) {
    toast(e.message || '加载失败', 'bad');
  } finally {
    loading.value = false;
  }
}

watch(() => page.value.k, load);

// 字节数统一成 GB
const gb = (b) => (b ? (b / 1024 / 1024 / 1024).toFixed(1) + ' GB' : '—');
// 内存占用百分比
function memPct(n) {
  if (!n.mem_bytes || !n.mem_used) return 0;
  return Math.round((n.mem_used / n.mem_bytes) * 100);
}

const shown = computed(() =>
  teamFilter.value ? apps.value.filter((a) => a.teams.includes(teamFilter.value)) : apps.value);

// 健康判定：副本不齐最严重（功能受损），其次是告警在响，再次是有未关闭工单
function health(a) {
  // Pod 数为 0 = 这个应用现在根本没跑起来，最严重
  if (a.cataloged && a.pods === 0) return { cls: 'bad', label: '无实例' };
  if (a.desired > 0 && a.pods < a.desired) return { cls: 'bad', label: '实例不足' };
  if (a.firing_alerts > 0) return { cls: 'bad', label: '有告警' };
  if (a.open_tickets > 0) return { cls: 'warn', label: '有工单' };
  return { cls: 'ok', label: '正常' };
}

// 导出当前列表为 CSV。asset:export 权限早就定义了，资产数据也已经是真的，
// 导出在浏览器里做就够了，不用后端参与。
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
  // 加 BOM，Excel 打开中文不乱码
  const csv = '\ufeff' + [head, ...rows]
    .map((r) => r.map((c) => `"${String(c ?? '').replace(/"/g, '""')}"`).join(','))
    .join('\n');
  const url = URL.createObjectURL(new Blob([csv], { type: 'text/csv;charset=utf-8' }));
  const a = document.createElement('a');
  a.href = url;
  a.download = `assets-${new Date().toISOString().slice(0, 10)}.csv`;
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
    <PageHead title="资产" sub="谁拥有、依赖什么、最近什么时候动过">
      <template v-if="page.k === 'list'">
        <button class="btn ghost" :class="{ 'is-off': !can('asset:export') }" @click="exportCSV">导出</button>
        <button class="btn ghost" :class="{ 'is-off': !can('asset:write') }" @click="guard('asset:write', '归属变更')">变更归属</button>
      </template>
    </PageHead>

    <SubNav site="asset" :pages="pages" :current="page.k" />

    <template v-if="page.done">
    <!-- 服务台账 -->
    <template v-if="page.k === 'list'">
      <!-- 团队筛选 -->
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
              <td>
                <div class="cell-main mono">{{ a.app_id }}</div>
              </td>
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
              <td colspan="9"><div class="empty">没有资产数据。检查 catalog 标签（platform.io/app-id）是否已打到 Deployment 上。</div></td>
            </tr>
          </tbody>
        </table>
      </div>
      <p class="tiny" style="margin-top:10px">
        应用清单来自集群里的 <span class="mono">platform.io/*</span> 标签（catalog）；
        团队归属来自 namespace 归属；告警/工单数是当前实时状态。
      </p>
    </template>

    <!-- 中间件 -->
    <template v-else-if="page.k === 'middleware'">
      <div class="card">
        <table>
          <thead>
            <tr>
              <th>实例</th>
              <th style="width:100px">种类</th>
              <th style="width:110px">归属团队</th>
              <th style="width:90px">命名空间</th>
              <th style="width:90px">状态</th>
              <th>关键指标</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="m in middleware" :key="m.namespace + '/' + m.name">
              <td><div class="cell-main mono">{{ m.name }}</div></td>
              <td class="dim">{{ m.kind === 'postgresql' ? 'PostgreSQL' : 'Redis' }}</td>
              <td class="dim">
                <span v-if="m.team" class="pill idle">{{ m.team }}</span>
                <span v-else class="tiny">未归属</span>
              </td>
              <td class="dim mono" style="font-size:11.5px">{{ m.namespace }}</td>
              <td><span class="pill" :class="m.up ? 'ok' : 'bad'">{{ m.up ? '在线' : '不可用' }}</span></td>
              <td class="dim" style="font-size:12px">
                <template v-if="m.kind === 'postgresql'">
                  数据量 {{ gb(m.size_bytes) }}
                  <template v-if="m.max_conns"> · 连接 {{ m.conns }}/{{ m.max_conns }}</template>
                  <template v-else-if="m.conns"> · 连接 {{ m.conns }}</template>
                </template>
                <template v-else>
                  内存 {{ gb(m.mem_bytes) }}
                  <template v-if="m.keys"> · {{ m.keys }} 键</template>
                </template>
              </td>
            </tr>
            <tr v-if="!middleware.length && !loading">
              <td colspan="6"><div class="empty">没有发现中间件实例。识别依据是命名空间（postgres / redis）。</div></td>
            </tr>
          </tbody>
        </table>
      </div>
      <p class="tiny" style="margin-top:10px">
        中间件按命名空间识别（<span class="mono">postgres</span> / <span class="mono">redis</span>），
        状态与指标来自各自的 exporter（pg_up / redis_up）。
      </p>
    </template>

    <!-- 节点 -->
    <template v-else-if="page.k === 'nodes'">
      <div class="card">
        <table>
          <thead>
            <tr>
              <th>节点</th>
              <th style="width:90px">状态</th>
              <th style="width:80px">CPU</th>
              <th style="width:110px">内存</th>
              <th style="width:80px">Pod 数</th>
              <th>压力条件</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="n in nodes" :key="n.name">
              <td><div class="cell-main mono">{{ n.name }}</div></td>
              <td><span class="pill" :class="n.ready ? 'ok' : 'bad'">{{ n.ready ? 'Ready' : 'NotReady' }}</span></td>
              <td class="mono">{{ n.cpu_cores ? n.cpu_cores + ' 核' : '—' }}</td>
              <td class="mono">
                <template v-if="n.mem_bytes">
                  {{ gb(n.mem_used) }} / {{ gb(n.mem_bytes) }}
                  <span class="tiny" :class="{ 'is-off': memPct(n) >= 85 }">（{{ memPct(n) }}%）</span>
                </template>
                <template v-else>—</template>
              </td>
              <td class="mono">{{ n.pods || '—' }}</td>
              <td>
                <span v-for="c in n.conditions" :key="c" class="pill warn" style="margin-right:4px">{{ c }}</span>
                <span v-if="!n.conditions.length" class="dim">—</span>
              </td>
            </tr>
            <tr v-if="!nodes.length && !loading">
              <td colspan="6"><div class="empty">没有节点数据。</div></td>
            </tr>
          </tbody>
        </table>
      </div>
      <p class="tiny" style="margin-top:10px">
        节点状态来自 <span class="mono">kube_node_status_condition</span>；
        内存用量来自 node_exporter 的 MemTotal - MemAvailable。
      </p>
    </template>
    </template>
    <TodoPanel v-else :page="page" />
  </div>
</template>
