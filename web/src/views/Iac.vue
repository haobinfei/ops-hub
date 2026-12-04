<script setup>
// 基础设施域：Terraform 工作区、运行记录、云账号。
//
// 三个页签对应三件事：有什么（工作区）、发生了什么（运行）、凭谁去做（账号）。
// 这个域没有示例数据：一条假的工作区会让人以为资源真的被纳管了。
import { computed, onMounted, onUnmounted, reactive, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import StatusPill from '../components/StatusPill.vue';
import { byKey } from '../domains';
import { ds } from '../lib/datasource';
import { can, toast } from '../lib/store';

const route = useRoute();
const router = useRouter();
const domain = byKey('iac');
const pages = domain.pages;
const page = computed(() => pages.find((p) => p.k === (route.params.page || 'workspaces')) || pages[0]);
const runId = computed(() => route.params.id);

const workspaces = ref([]);
const accounts = ref([]);
const runs = ref([]);
const detail = ref(null);
const logs = ref([]);
const teams = ref([]);
const global = ref(false);
const loading = ref(false);
const failed = ref('');

const runWs = ref('');
let ticker = null;
const TERMINAL = ['succeeded', 'failed', 'canceled', 'stale'];

const DRIFT = {
  clean: { cls: 'ok', label: '一致' },
  drifted: { cls: 'bad', label: '有漂移' },
  unknown: { cls: 'idle', label: '未检测' },
  pending_change: { cls: 'warn', label: '待部署' },
};
const KIND = { plan: '计划', apply: '应用', destroy: '销毁', drift: '漂移检测', import: '导入' };

const wsForm = reactive({
  name: '', account_id: '', repo_url: '', path: '', default_ref: 'main',
  env: 'dev', tf_version: '1.10', owner_team: '', allow_destroy: false,
});
const acForm = reactive({
  provider: 'aliyun', name: '', account_id: '', default_region: '',
  cred_mode: 'oidc', role_arn: '', secret_ref: '', max_parallel: 2,
});
const wsOpen = ref(false);
const acOpen = ref(false);
const busy = ref(false);

async function loadWorkspaces() {
  const d = await ds.iacWorkspaces();
  workspaces.value = d.workspaces;
  teams.value = d.teams;
  global.value = d.global;
  if (!wsForm.owner_team && teams.value.length) wsForm.owner_team = teams.value[0];
}

async function loadAccounts() {
  accounts.value = await ds.iacAccounts();
}

async function loadRuns() {
  runs.value = await ds.iacRuns(runWs.value);
}

async function loadDetail(id) {
  if (!id) {
    detail.value = null;
    logs.value = [];
    return;
  }
  detail.value = await ds.iacRun(id);
  logs.value = await ds.iacRunLogs(id).catch(() => []);
}

async function refresh() {
  loading.value = true;
  failed.value = '';
  try {
    if (page.value.k === 'runs') {
      await loadRuns();
      await loadDrift();
      await loadDetail(runId.value);
    } else if (page.value.k === 'accounts') {
      await loadAccounts();
      await loadCatalog();
    } else if (page.value.k === 'resources') {
      await loadAccounts();
      if (!topoAcct.value && accounts.value.length) topoAcct.value = accounts.value[0].id;
      await loadTopo();
    } else {
      await loadWorkspaces();
    }
  } catch (e) {
    failed.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}

onMounted(async () => {
  try {
    await Promise.all([loadWorkspaces(), loadAccounts()]);
  } catch (e) {
    failed.value = e.message || '加载失败';
  }
  await refresh();
  // 运行中才轮询。全部终态还每秒请求一次，是拿用户电量和后端 IO 换「看起来实时」。
  ticker = setInterval(() => {
    if (detail.value && !TERMINAL.includes(detail.value.state)) {
      loadDetail(detail.value.id).catch(() => {});
    }
  }, 2500);
});

onUnmounted(() => clearInterval(ticker));
watch(() => route.fullPath, refresh);

/* ---------- 动作 ---------- */

async function startRun(ws, kind, planRunId = '') {
  busy.value = true;
  try {
    const r = await ds.iacCreateRun({
      workspace_id: ws.id, kind, plan_run_id: planRunId, ref: ws.default_ref || '',
    });
    toast(kind === 'apply' ? '已提交应用' : kind === 'destroy' ? '已提交销毁' : '已提交计划');
    await loadRuns();
    router.push(`/iac/runs/${r.id}`);
  } catch (e) {
    toast(e.message || '提交失败', 'bad');
  } finally {
    busy.value = false;
  }
}

async function applyRun() {
  const r = detail.value;
  if (!r) return;
  await startRun({ id: r.workspace_id, default_ref: r.ref }, 'apply', r.id);
}

async function cancelRun(r) {
  if (!confirm('中止这次运行？terraform 会收到 SIGINT 并保存 state。')) return;
  try {
    await ds.iacCancelRun(r.id);
    toast('已请求中止');
    await loadDetail(r.id);
  } catch (e) {
    toast(e.message || '取消失败', 'bad');
  }
}

async function destroyWs(ws) {
  const typed = prompt(`销毁会把 ${ws.name} 的 state 里所有资源删除。\n输入工作区名确认：`);
  if (typed !== ws.name) {
    if (typed !== null) toast('名称不一致，已取消');
    return;
  }
  await startRun(ws, 'destroy');
}

async function toggleWs(ws, field) {
  try {
    await ds.iacPatchWorkspace(ws.id, { [field]: !ws[field] });
    await loadWorkspaces();
    toast(field === 'enabled' ? '已切换启用状态' : '已更新销毁开关');
  } catch (e) {
    toast(e.message || '更新失败', 'bad');
  }
}

async function submitWs() {
  busy.value = true;
  try {
    await ds.iacCreateWorkspace({ ...wsForm });
    toast('工作区已创建');
    wsOpen.value = false;
    wsForm.name = '';
    wsForm.path = '';
    wsForm.repo_url = '';
    await loadWorkspaces();
  } catch (e) {
    toast(e.message || '创建失败', 'bad');
  } finally {
    busy.value = false;
  }
}

async function submitAccount() {
  busy.value = true;
  try {
    await ds.iacCreateAccount({ ...acForm, max_parallel: Number(acForm.max_parallel) || 2 });
    toast('云账号已登记');
    acOpen.value = false;
    acForm.name = '';
    await loadAccounts();
  } catch (e) {
    toast(e.message || '创建失败', 'bad');
  } finally {
    busy.value = false;
  }
}

/* ---------- 展示 ---------- */

function when(ts) {
  if (!ts) return '—';
  const d = new Date(ts);
  return `${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')} ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
}

function dur(r) {
  if (!r.started_at) return '—';
  const end = r.finished_at ? new Date(r.finished_at) : new Date();
  const s = Math.max(0, Math.round((end - new Date(r.started_at)) / 1000));
  return s < 60 ? `${s}s` : `${Math.floor(s / 60)}m${s % 60}s`;
}

const summaryOf = (r) => {
  const s = r?.summary || {};
  return { add: s.add || 0, change: s.change || 0, destroy: s.destroy || 0, changes: s.changes || [], truncated: s.truncated };
};
const driftOf = (ws) => DRIFT[ws.drift_state] || DRIFT.unknown;
// 默认隐藏「已被取代」的计划：它们不可能再被应用，留着只会让人以为有一堆活。
const showSuperseded = ref(false);
// 漂移明细 + 一键修复。修复只在平台侧发起，但执行仍由 runner 按
// last_applied_sha + -target 完成，不会顺带部署新代码。
// 清单同步范围：每个账号勾选要扫哪些资源类型
const catalog = ref([]);
const typesOpen = ref(false);
const typesAcct = ref(null);
const typesSel = ref([]);
const syncing = ref('');
async function loadCatalog() {
  try { const d = await ds.iacInventoryCatalog(); catalog.value = d.types || []; } catch { catalog.value = []; }
}
function openTypes(a) {
  typesAcct.value = a;
  typesSel.value = [...(a.inventory_types || [])];
  typesOpen.value = true;
}
function toggleType(k) {
  const i = typesSel.value.indexOf(k);
  if (i >= 0) typesSel.value.splice(i, 1); else typesSel.value.push(k);
}
async function saveTypes() {
  try {
    await ds.iacPatchAccount(typesAcct.value.id, { inventory_types: typesSel.value });
    toast('同步范围已更新');
    typesOpen.value = false;
    await loadAccounts();
  } catch (e) { toast(e.message || '更新失败', 'bad'); }
}
async function syncInventory(a) {
  syncing.value = a.id;
  try {
    const r = await ds.iacInventorySync({ account_id: a.id });
    const parts = Object.entries(r.items || {}).map(([k, v]) => `${k} ${v}`).join(' · ');
    const denied = (r.errors || []).filter((e) => e.denied);
    toast(`已采集 ${r.total} 条：${parts || '无'}` + (denied.length ? `（${denied.length} 类权限不足）` : ''));
  } catch (e) { toast(e.message || '同步失败', 'bad'); }
  finally { syncing.value = ''; }
}

// 资源与拓扑：四象限（正常/漂移/丢失/未纳管）
const topo = ref({ nodes: [], edges: [], summary: {} });
const topoAcct = ref('');
async function loadTopo() {
  if (!topoAcct.value) { topo.value = { nodes: [], edges: [], summary: {} }; return; }
  try { topo.value = await ds.iacTopology(topoAcct.value); }
  catch (e) { failed.value = e.message || '加载拓扑失败'; topo.value = { nodes: [], edges: [], summary: {} }; }
}
const STATUS_META = {
  ok: { cls: 'ok', label: '正常' },
  drifted: { cls: 'warn', label: '漂移' },
  missing: { cls: 'bad', label: '已丢失' },
  unmanaged: { cls: 'idle', label: '未纳管' },
};
const statusOf = (n) => STATUS_META[n.status] || { cls: 'idle', label: n.status };
const typeLabel = (t) => ({ vpc: 'VPC', vswitch: '交换机', ecs: 'ECS', security_group: '安全组' }[t] || t);

// VPC → vSwitch → 其上的资源。没有 vSwitch 的挂在 VPC 的「直属」里，
// 未纳管且没有归属的单独一列，避免混进正常层级里看不见。
const topoTree = computed(() => {
  const ns = topo.value.nodes || [];
  const vpcs = ns.filter((n) => n.type === 'vpc');
  const inVpc = (n, id) => n.vpc_id === id;
  return vpcs.map((v) => ({
    vpc: v,
    vswitches: ns.filter((n) => n.type === 'vswitch' && inVpc(n, v.id)).map((sw) => ({
      sw,
      children: ns.filter((n) => n.vswitch_id === sw.id),
    })),
    loose: ns.filter((n) => n.type !== 'vswitch' && n.type !== 'vpc' && inVpc(n, v.id) && !n.vswitch_id),
  }));
});
const topoOrphans = computed(() =>
  (topo.value.nodes || []).filter((n) => n.type !== 'vpc' && !n.vpc_id)
);

const driftItems = ref([]);
const repairing = ref('');
async function loadDrift() {
  if (!runWs.value) return;
  try {
    const d = await ds.iacDrift(runWs.value);
    driftItems.value = (d.items || []).filter((i) => i.state === 'open');
  } catch { driftItems.value = []; }
}
async function repair(item) {
  if (!confirm(`把 ${item.address} 恢复到代码描述的状态？\n\n只会改这一个资源，不会部署其它改动。`)) return;
  repairing.value = item.address;
  try {
    await ds.iacRepair({ workspace_id: runWs.value, addresses: [item.address], reason: '修复漂移：' + item.address });
    await loadDrift();
    toast('已提交修复，执行结果见运行记录');
  } catch (e) {
    alert('修复失败：' + e.message);
  } finally { repairing.value = ''; }
}

const shownRuns = computed(() =>
  showSuperseded.value ? runs.value : runs.value.filter((r) => r.state !== 'superseded')
);
const supersededCount = computed(() => runs.value.filter((r) => r.state === 'superseded').length);
</script>

<template>
  <div class="page">
    <PageHead title="基础设施" sub="Terraform 工作区：代码在 Git，平台只负责执行、留痕与漂移">
      <button class="btn ghost" @click="refresh">刷新</button>
      <button v-if="page.k === 'workspaces'" class="btn" :class="{ 'is-off': !can('iac:admin') }" @click="can('iac:admin') ? (wsOpen = true) : toast('缺少能力 iac:admin')">新建工作区</button>
      <button v-if="page.k === 'accounts'" class="btn" :class="{ 'is-off': !can('iac:admin') }" @click="can('iac:admin') ? (acOpen = true) : toast('缺少能力 iac:admin')">登记云账号</button>
    </PageHead>

    <SubNav site="iac" :pages="pages" :current="page.k" />

    <div v-if="failed" class="card tpanel"><div style="font-size:13px;font-weight:500">{{ failed }}</div></div>

    <!-- 工作区 -->
    <template v-if="page.k === 'workspaces'">
      <div class="card">
        <table>
          <thead>
            <tr>
              <th>工作区</th>
              <th style="width:150px">云账号</th>
              <th style="width:66px">环境</th>
              <th style="width:92px">漂移</th>
              <th style="width:120px">最近应用</th>
              <th style="width:110px">归属团队</th>
              <th style="width:190px">操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="w in workspaces" :key="w.id">
              <td>
                <div class="cell-main mono">{{ w.name }}</div>
                <div class="tiny mono" style="color:var(--text-3)">
                  {{ w.repo_url.replace(/^https?:\/\//, '') }}<template v-if="w.path">/{{ w.path }}</template>
                </div>
              </td>
              <td class="dim">
                {{ w.account_name }}
                <div class="tiny" style="color:var(--text-3)">{{ w.provider }} · {{ w.env }}</div>
              </td>
              <td><span class="pill" :class="w.env === 'prod' ? 'bad' : w.env === 'staging' ? 'warn' : 'idle'">{{ w.env }}</span></td>
              <td>
                <span class="pill" :class="driftOf(w).cls">{{ driftOf(w).label }}</span>
                <span v-if="w.open_drift" class="tiny" style="margin-left:4px">{{ w.open_drift }} 项</span>
              </td>
              <td class="mono tiny" style="color:var(--text-3)">
                {{ w.last_applied_sha ? w.last_applied_sha.slice(0, 7) : '从未应用' }}
              </td>
              <td class="dim">{{ w.owner_team || '—' }}</td>
              <td>
                <div style="display:flex;gap:6px;flex-wrap:wrap">
                  <button class="btn ghost sm" :class="{ 'is-off': !can('iac:plan') }" @click="can('iac:plan') ? startRun(w, 'plan') : toast('缺少能力 iac:plan')">计划</button>
                  <button class="btn ghost sm" :class="{ 'is-off': !can('iac:apply') }" @click="router.push('/iac/runs')">记录</button>
                  <button v-if="w.allow_destroy" class="btn ghost sm" :class="{ 'is-off': !can('iac:apply') }" @click="can('iac:apply') ? destroyWs(w) : toast('缺少能力 iac:apply')">销毁</button>
                  <button class="btn ghost sm" :class="{ 'is-off': !can('iac:admin') }" @click="can('iac:admin') ? toggleWs(w, 'enabled') : toast('缺少能力 iac:admin')">
                    {{ w.enabled ? '停用' : '启用' }}
                  </button>
                </div>
              </td>
            </tr>
            <tr v-if="!workspaces.length && !loading">
              <td colspan="7">
                <div class="empty">
                  还没有工作区。先在「云账号」登记一个账号，再新建工作区指向 Git 里的 terraform 目录。
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <p class="tiny" style="margin-top:10px">
        state 路径由「云 / 环境 / 工作区名」推导，创建后不可改：改名等于换 state 文件，会把所有资源当新资源重建。
        漂移状态来自上次检测：<span class="mono">未检测</span> 表示还没跑过，不代表干净。
      </p>
    </template>

    <!-- 运行记录 -->
    <template v-else-if="page.k === 'runs'">
      <div v-if="driftItems.length" class="card" style="margin-bottom:12px">
        <div style="display:flex;align-items:center;gap:8px;margin-bottom:8px">
          <span class="pill bad">未处置漂移 {{ driftItems.length }} 项</span>
          <span class="tiny dim">修复只作用于选中的资源，基于上次成功部署的提交，不会带上未部署的改动</span>
        </div>
        <table>
          <thead><tr><th>资源</th><th style="width:90px">差异</th><th style="width:90px"></th></tr></thead>
          <tbody>
            <tr v-for="d in driftItems" :key="d.id">
              <td class="mono tiny">{{ d.address }}</td>
              <td class="dim tiny">{{ d.actions }}</td>
              <td>
                <button class="btn ghost sm" :disabled="repairing === d.address" @click="repair(d)">
                  {{ repairing === d.address ? '提交中…' : '修复' }}
                </button>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <template v-if="runId && detail">
        <span class="backlink" @click="router.push('/iac/runs')">← 返回运行记录</span>
        <div class="pagehead" style="margin-bottom:12px">
          <div class="t1">
            <h1 style="font-size:15px">
              {{ detail.workspace_name }} · {{ KIND[detail.kind] || detail.kind }}
            </h1>
            <p>
              {{ detail.requested_by || '—' }} · {{ when(detail.created_at) }} 发起 · 耗时 {{ dur(detail) }}
              <span class="mono"> · {{ detail.commit_sha ? detail.commit_sha.slice(0, 7) : '未记录' }}</span>
            </p>
          </div>
          <div class="acts">
            <StatusPill :state="detail.state" />
            <button
              v-if="detail.kind === 'plan' && detail.state === 'planned'"
              class="btn sm"
              :class="{ 'is-off': !can('iac:apply') }"
              :disabled="busy"
              @click="can('iac:apply') ? applyRun() : toast('缺少能力 iac:apply')"
            >应用这次计划</button>
            <button v-if="!TERMINAL.includes(detail.state)" class="btn ghost sm" @click="cancelRun(detail)">中止</button>
            <button class="btn ghost sm" @click="refresh">刷新</button>
          </div>
        </div>

        <div class="grid2">
          <div>
            <div class="card" style="overflow:hidden;margin-bottom:12px">
              <div class="sec">
                <h2>执行日志</h2>
                <span class="tiny">{{ logs.length }} 行</span>
              </div>
              <div class="logbox">
                <div v-if="!logs.length" class="ln">
                  <span class="msg" style="color:#9a978e">暂无日志（排队中或尚未开始）</span>
                </div>
                <div v-for="(l, i) in logs" :key="i" class="ln">
                  <span class="msg">{{ l }}</span>
                </div>
              </div>
            </div>

            <div class="card">
              <div class="sec">
                <h2>变更摘要</h2>
                <span class="tiny">
                  <span style="color:var(--ok)">+{{ summaryOf(detail).add }}</span>
                  <span style="margin:0 6px">~{{ summaryOf(detail).change }}</span>
                  <span style="color:var(--danger)">-{{ summaryOf(detail).destroy }}</span>
                </span>
              </div>
              <table>
                <thead><tr><th>资源</th><th style="width:88px">动作</th></tr></thead>
                <tbody>
                  <tr v-for="c in summaryOf(detail).changes" :key="c.address">
                    <td class="mono" style="font-size:11.5px">{{ c.address }}</td>
                    <td>
                      <span class="pill" :class="c.actions === 'delete' ? 'bad' : c.actions === 'create' ? 'ok' : 'warn'">
                        {{ c.actions }}
                      </span>
                    </td>
                  </tr>
                  <tr v-if="!summaryOf(detail).changes.length">
                    <td colspan="2" class="tiny dim">没有资源变更</td>
                  </tr>
                  <tr v-if="summaryOf(detail).truncated">
                    <td colspan="2" class="tiny dim">明细超过 50 条，已截断（计数仍准确）</td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>

          <div>
            <div class="card" style="margin-bottom:12px">
              <div class="sec"><h2>运行信息</h2></div>
              <dl class="dl" style="grid-template-columns:82px 1fr;padding:12px 16px;font-size:12.5px">
                <dt class="dim">类型</dt><dd>{{ KIND[detail.kind] || detail.kind }}</dd>
                <dt class="dim">触发</dt><dd>{{ detail.trigger }}</dd>
                <dt class="dim">引用</dt><dd class="mono">{{ detail.ref || '—' }}</dd>
                <dt class="dim">提交</dt><dd class="mono">{{ detail.commit_sha || '—' }}</dd>
                <dt class="dim">计划</dt>
                <dd class="mono">
                  <a v-if="detail.plan_run_id" style="color:var(--accent);cursor:pointer" @click="router.push(`/iac/runs/${detail.plan_run_id}`)">
                    {{ detail.plan_run_id.slice(0, 8) }}
                  </a>
                  <span v-else>—</span>
                </dd>
                <dt class="dim">state serial</dt><dd class="mono">{{ detail.state_serial ?? '—' }}</dd>
                <dt class="dim">说明</dt><dd>{{ detail.reason || '—' }}</dd>
                <dt class="dim">错误</dt><dd style="color:var(--danger)">{{ detail.error || '—' }}</dd>
              </dl>
            </div>
            <div class="card tpanel">
              <div style="font-size:12.5px;font-weight:500">为什么 apply 只能点这里</div>
              <p class="tiny" style="margin-top:6px;line-height:1.7">
                应用只接受这条计划生成的 plan 文件，不会重新 plan。state 在计划之后被改动过，
                就会被判为「计划过期」并要求重跑 —— 否则批的和跑的可能不是同一份。
              </p>
            </div>
          </div>
        </div>
      </template>

      <template v-else-if="runId">
        <span class="backlink" @click="router.push('/iac/runs')">← 返回运行记录</span>
        <div class="card tpanel">
          <div style="font-size:13px;font-weight:500">{{ failed || '没有这条运行记录' }}</div>
        </div>
      </template>

      <template v-else>
        <div class="filterbar">
          <span class="lbl">工作区</span>
          <select v-model="runWs" @change="loadRuns">
            <option value="">全部</option>
            <option v-for="w in workspaces" :key="w.id" :value="w.id">{{ w.name }}</option>
          </select>
          <span class="cnt">共 {{ shownRuns.length }} 条</span>
        </div>
        <div class="card">
          <table>
            <thead>
              <tr>
                <th style="width:130px">
                  时间
                  <span v-if="supersededCount" class="tiny dim" style="cursor:pointer;margin-left:6px"
                        @click.stop="showSuperseded = !showSuperseded">
                    {{ showSuperseded ? '隐藏' : '显示' }}{{ supersededCount }}条已取代
                  </span>
                </th>
                <th>工作区</th>
                <th style="width:80px">类型</th>
                <th style="width:90px">状态</th>
                <th style="width:110px">变更</th>
                <th style="width:78px">提交</th>
                <th style="width:74px">发起人</th>
                <th style="width:64px">耗时</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="r in shownRuns" :key="r.id" style="cursor:pointer" @click="router.push(`/iac/runs/${r.id}`)">
                <td class="mono tiny" style="color:var(--text-3)">{{ when(r.created_at) }}</td>
                <td class="mono">{{ r.workspace_name }}</td>
                <td class="dim">{{ KIND[r.kind] || r.kind }}</td>
                <td><StatusPill :state="r.state" /></td>
                <td class="mono tiny">
                  <span style="color:var(--ok)">+{{ r.add_count }}</span>
                  <span style="margin:0 4px">~{{ r.change_count }}</span>
                  <span style="color:var(--danger)">-{{ r.destroy_count }}</span>
                </td>
                <td class="mono tiny">{{ r.commit_sha ? r.commit_sha.slice(0, 7) : '—' }}</td>
                <td class="dim tiny">{{ r.requested_by || '—' }}</td>
                <td class="mono tiny dim">{{ dur(r) }}</td>
              </tr>
              <tr v-if="!shownRuns.length && !loading">
                <td colspan="8"><div class="empty">还没有运行记录。到「工作区」点一次「计划」。</div></td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>
    </template>

    <!-- 资源与拓扑 -->
    <template v-else-if="page.k === 'resources'">
      <div class="card">
        <div style="display:flex;gap:10px;align-items:center;margin-bottom:12px;flex-wrap:wrap">
          <select v-model="topoAcct" @change="loadTopo" style="width:180px">
            <option value="">选择云账号</option>
            <option v-for="a in accounts" :key="a.id" :value="a.id">{{ a.name }}</option>
          </select>
          <span class="pill ok">正常 {{ topo.summary.ok || 0 }}</span>
          <span class="pill warn">漂移 {{ topo.summary.drifted || 0 }}</span>
          <span class="pill bad">已丢失 {{ topo.summary.missing || 0 }}</span>
          <span class="pill idle">未纳管 {{ topo.summary.unmanaged || 0 }}</span>
          <button class="btn ghost sm" @click="loadTopo">刷新</button>
        </div>

        <div v-if="!topo.nodes.length" class="empty">
          还没有数据。先去「云账号」点一次「立即同步」采集清单。
        </div>

        <div v-for="g in topoTree" :key="g.vpc.id" style="margin-bottom:16px">
          <div style="display:flex;align-items:center;gap:8px">
            <span class="mono">{{ g.vpc.name || g.vpc.id }}</span>
            <span class="pill" :class="statusOf(g.vpc).cls">{{ statusOf(g.vpc).label }}</span>
            <span class="tiny dim mono">{{ g.vpc.id }}</span>
          </div>

          <div v-for="sw in g.vswitches" :key="sw.sw.id" style="margin-left:16px;margin-top:6px">
            <div style="display:flex;align-items:center;gap:8px">
              <span class="dim">↳</span>
              <span class="mono tiny">{{ sw.sw.name || sw.sw.id }}</span>
              <span class="pill" :class="statusOf(sw.sw).cls">{{ statusOf(sw.sw).label }}</span>
            </div>
            <div v-for="c in sw.children" :key="c.id" style="margin-left:22px;margin-top:3px;display:flex;gap:8px;align-items:center">
              <span class="tiny dim">·</span>
              <span class="tiny">{{ typeLabel(c.type) }}</span>
              <span class="mono tiny">{{ c.name || c.id }}</span>
              <span class="pill" :class="statusOf(c).cls">{{ statusOf(c).label }}</span>
              <span class="tiny dim">{{ c.workspace || '—' }}</span>
            </div>
          </div>

          <div v-for="c in g.loose" :key="c.id" style="margin-left:16px;margin-top:3px;display:flex;gap:8px;align-items:center">
            <span class="tiny dim">·</span>
            <span class="tiny">{{ typeLabel(c.type) }}</span>
            <span class="mono tiny">{{ c.name || c.id }}</span>
            <span class="pill" :class="statusOf(c).cls">{{ statusOf(c).label }}</span>
          </div>
        </div>

        <div v-if="topoOrphans.length" style="margin-top:10px">
          <div class="tiny dim" style="margin-bottom:4px">没有 VPC 归属</div>
          <div v-for="c in topoOrphans" :key="c.id" class="tiny" style="margin-left:8px">
            · {{ typeLabel(c.type) }} <span class="mono">{{ c.name || c.id }}</span>
            <span class="pill" :class="statusOf(c).cls">{{ statusOf(c).label }}</span>
          </div>
        </div>
      </div>
      <p class="tiny dim" style="margin-top:10px">
        未纳管 = 云端有、state 里没有，只能 import 或删除，不能用「修复」把改回去。
        已丢失 = state 里有、云端没有（被删或抢占式实例被回收）。
      </p>
    </template>

    <!-- 云账号 -->
    <template v-else-if="page.k === 'accounts'">
      <div class="card">
        <table>
          <thead>
            <tr>
              <th>账号</th>
              <th style="width:80px">云</th>
              <th style="width:150px">云侧账号</th>
              <th style="width:110px">区域</th>
              <th style="width:110px">凭据</th>
              <th style="width:150px">同步范围</th>
              <th style="width:150px">清单</th>
              <th style="width:80px">工作区</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="a in accounts" :key="a.id">
              <td><div class="cell-main mono">{{ a.name }}</div></td>
              <td class="dim">{{ a.provider }}</td>
              <td class="mono tiny dim">{{ a.account_id || '—' }}</td>
              <td class="mono tiny dim">{{ a.default_region || '—' }}</td>
              <td>
                <span class="pill" :class="a.cred_mode === 'oidc' ? 'ok' : 'warn'">
                  {{ a.cred_mode === 'oidc' ? 'OIDC 联邦' : '静态密钥' }}
                </span>
              </td>
              <td>
                <span class="tiny dim" style="cursor:pointer" @click="openTypes(a)">
                  {{ (a.inventory_types && a.inventory_types.length) ? a.inventory_types.join('、') : '默认（网络 + 计算）' }}
                </span>
              </td>
              <td>
                <button class="btn ghost sm" :disabled="syncing === a.id" @click="syncInventory(a)">
                  {{ syncing === a.id ? '采集中…' : '立即同步' }}
                </button>
              </td>
              <td class="mono dim">{{ a.workspaces }}</td>
            </tr>
            <tr v-if="!accounts.length && !loading">
              <td colspan="6"><div class="empty">还没有云账号。建议用 OIDC 联邦，平台上不落长期密钥。</div></td>
            </tr>
          </tbody>
        </table>
      </div>
      <p class="tiny" style="margin-top:10px">
        静态密钥是过渡态：它意味着有人把长期 AK 放进了 Secret。界面上必须标出来，让技术债可见。
      </p>
    </template>

    <!-- 同步范围 -->
    <div v-if="typesOpen" class="modal-bg" @click.self="typesOpen = false">
      <div class="modal" style="width:460px">
        <h3>同步哪些云资源</h3>
        <p class="tiny dim" style="margin-top:-6px">
          没勾的类型不参与「未纳管」判定 —— 否则拓扑上会全是噪音。
        </p>
        <div style="display:flex;flex-direction:column;gap:6px;margin:10px 0">
          <label v-for="t in catalog" :key="t.key" style="display:flex;gap:8px;align-items:center">
            <input type="checkbox" :checked="typesSel.includes(t.key)" @change="toggleType(t.key)" />
            <span>{{ t.label }}</span>
            <span class="tiny dim">{{ t.category }} · {{ t.api }}</span>
          </label>
        </div>
        <div style="display:flex;gap:8px;justify-content:flex-end">
          <button class="btn ghost sm" @click="typesOpen = false">取消</button>
          <button class="btn sm" @click="saveTypes">保存</button>
        </div>
      </div>
    </div>

    <!-- 新建工作区 -->
    <div v-if="wsOpen" class="modal-bg" @click.self="wsOpen = false">
      <div class="modal" style="width:560px">
        <h3>新建工作区</h3>
        <div class="mb" style="max-height:66vh;overflow:auto">
          <div style="display:flex;gap:10px">
            <div class="fld" style="flex:1">
              <label>名称<span style="color:var(--danger)"> *</span></label>
              <input v-model="wsForm.name" placeholder="aliyun-prod-network" />
              <div class="tiny" style="margin-top:3px">决定 state 路径，创建后不可改</div>
            </div>
            <div class="fld" style="flex:1">
              <label>云账号<span style="color:var(--danger)"> *</span></label>
              <select v-model="wsForm.account_id">
                <option value="">选择账号</option>
                <option v-for="a in accounts" :key="a.id" :value="a.id">{{ a.name }}（{{ a.provider }}）</option>
              </select>
            </div>
          </div>
          <div class="fld">
            <label>仓库地址<span style="color:var(--danger)"> *</span></label>
            <input v-model="wsForm.repo_url" placeholder="https://gitlab.example.com/infra/tf.git" />
          </div>
          <div style="display:flex;gap:10px">
            <div class="fld" style="flex:1">
              <label>目录</label>
              <input v-model="wsForm.path" placeholder="infra/aliyun/network" />
            </div>
            <div class="fld" style="width:110px">
              <label>分支</label>
              <input v-model="wsForm.default_ref" placeholder="main" />
            </div>
          </div>
          <div style="display:flex;gap:10px">
            <div class="fld" style="flex:1">
              <label>环境</label>
              <select v-model="wsForm.env">
                <option value="prod">prod</option>
                <option value="staging">staging</option>
                <option value="dev">dev</option>
              </select>
            </div>
            <div class="fld" style="width:120px">
              <label>Terraform</label>
              <select v-model="wsForm.tf_version">
                <option>1.9</option><option>1.10</option><option>1.11</option><option>1.12</option>
              </select>
            </div>
            <div class="fld" style="flex:1">
              <label>归属团队<span style="color:var(--danger)"> *</span></label>
              <select v-model="wsForm.owner_team">
                <option value="">选择团队</option>
                <option v-for="t in teams" :key="t" :value="t">{{ t }}</option>
              </select>
            </div>
          </div>
          <label style="display:flex;align-items:center;gap:8px;font-size:12.5px">
            <input v-model="wsForm.allow_destroy" type="checkbox" style="width:auto" />
            允许 destroy（默认关闭；能改资源不等于能删掉整个 VPC）
          </label>
        </div>
        <div class="mf">
          <button class="btn ghost" @click="wsOpen = false">取消</button>
          <button class="btn" :disabled="busy" @click="submitWs">创建</button>
        </div>
      </div>
    </div>

    <!-- 登记云账号 -->
    <div v-if="acOpen" class="modal-bg" @click.self="acOpen = false">
      <div class="modal" style="width:520px">
        <h3>登记云账号</h3>
        <div class="mb">
          <div style="display:flex;gap:10px">
            <div class="fld" style="flex:1">
              <label>云厂商</label>
              <select v-model="acForm.provider">
                <option value="aliyun">阿里云</option>
                <option value="tencent">腾讯云</option>
                <option value="aws">AWS</option>
              </select>
            </div>
            <div class="fld" style="flex:1">
              <label>账号名<span style="color:var(--danger)"> *</span></label>
              <input v-model="acForm.name" placeholder="aliyun-prod" />
            </div>
          </div>
          <div style="display:flex;gap:10px">
            <div class="fld" style="flex:1">
              <label>云侧账号 ID</label>
              <input v-model="acForm.account_id" placeholder="123456789" />
            </div>
            <div class="fld" style="flex:1">
              <label>默认区域</label>
              <input v-model="acForm.default_region" placeholder="cn-hangzhou" />
            </div>
          </div>
          <div class="fld">
            <label>凭据方式</label>
            <select v-model="acForm.cred_mode">
              <option value="oidc">OIDC 联邦（推荐）</option>
              <option value="static">静态密钥（过渡）</option>
            </select>
          </div>
          <div v-if="acForm.cred_mode === 'oidc'" class="fld">
            <label>角色 ARN<span style="color:var(--danger)"> *</span></label>
            <input v-model="acForm.role_arn" placeholder="acs:ram::123456789:role/opshub-tfrun" />
          </div>
          <div v-else class="fld">
            <label>Secret 名<span style="color:var(--danger)"> *</span></label>
            <input v-model="acForm.secret_ref" placeholder="opshub-tf-static-aliyun" />
          </div>
          <div class="fld" style="width:130px">
            <label>并发上限</label>
            <input v-model="acForm.max_parallel" type="number" min="1" max="8" />
          </div>
          <p class="tiny" style="line-height:1.7">
            平台上不存 AccessKey。OIDC 模式下只有角色 ARN，runner 用 SA token 换 1 小时临时凭证。
          </p>
        </div>
        <div class="mf">
          <button class="btn ghost" @click="acOpen = false">取消</button>
          <button class="btn" :disabled="busy" @click="submitAccount">登记</button>
        </div>
      </div>
    </div>
  </div>
</template>
