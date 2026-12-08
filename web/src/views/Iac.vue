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
import { useEsc } from '../lib/useEsc';

const route = useRoute();
const router = useRouter();
const domain = byKey('iac');
const pages = domain.pages;
// 页面底部会显示它：排查"我看到的到底是哪一版"时，这比截图可靠。
const BUILD_ID = typeof __BUILD_ID__ !== 'undefined' ? __BUILD_ID__ : 'dev';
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
// 运行记录是「事件流」，不是操作台：这里只描述发生过什么
const KIND = { plan: '计划', apply: '应用', destroy: '销毁', drift: '漂移检测', repair: '修复漂移', import: '导入' };
const TRIGGER = { manual: '手动', schedule: '定时', repair: '修复后复核', mr: 'MR', retry: '重试' };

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
  // 发版期间打开的页面会拿着旧主包，却加载到新 chunk：会报 xxx is not a function。
  // 这里做一次硬兜底——重新加载能拿到与新 chunk 配套的主包。
  if (typeof ds.iacTopology !== 'function') { window.location.reload(); return; }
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

const repairing = ref('');
// 点卡片 → 右侧详情；修复从详情里发起（避免误点即改生产）
const selected = ref(null);
const ATTR_LABEL = {
  private_ip: '私网 IP', public_ip: '公网 IP', instance_type: '规格',
  zone: '可用区', availability_zone: '可用区', status: '云侧状态',
  cidr: '网段', description: '描述', charge_type: '计费方式', spot_strategy: '抢占策略',
  engine: '引擎', engine_version: '引擎版本',
};
function selectNode(n) { selected.value = n; }
// 安全组「关联了几台机器」：从节点关系里数，不额外查云
const sgMembers = computed(() => {
  const n = selected.value;
  if (!n || n.type !== 'security_group') return 0;
  return (topo.value.nodes || []).filter((x) => (x.security_group_ids || []).includes(n.id)).length;
});
const fmtAttr = (v) => {
  if (v === null || v === undefined || v === '') return '—';
  if (typeof v === 'object') {
    // tags 这类字典按 k=v 展示，比 JSON 好读
    return Object.entries(v).map(([k, x]) => `${k}=${x}`).join('  ');
  }
  return String(v);
};
// 手动检测：不受「距上次检测」窗口限制，点完 1~2 分钟就能看到结果
// 扫描仓库：把新出现的 Terraform 根模块登记成工作区（名字由规则推导）
async function discoverNow() {
  if (!topoAcct.value) { toast('先选云账号', 'bad'); return; }
  try {
    const r = await ds.iacDiscover({ account_id: topoAcct.value });
    if (r.created && r.created.length) {
      toast(`发现 ${r.created.length} 个新目录：` + r.created.map((c) => c.path).join('、'));
    } else {
      toast(`已扫描 ${r.repos} 个仓库，没有新目录`);
    }
    if (r.problems && r.problems.length) toast(r.problems[0], 'bad');
    await loadTopo();
  } catch (e) { toast(e.message || '扫描失败', 'bad'); }
}
async function checkNow() {
  if (!topoAcct.value) return;
  try {
    const r = await ds.iacDriftCheck({ account_id: topoAcct.value });
    toast(r.enqueued ? `已提交 ${r.enqueued} 个目录的检测，约 1 分钟后刷新查看` : '没有可检测的目录（需已成功部署过）');
  } catch (e) { toast(e.message || '提交失败', 'bad'); }
}
async function repairSelected() {
  const n = selected.value;
  if (!n) return;
  await repairNode(n);
  selected.value = null;
}
// 在拓扑上按节点修复：地址来自 state 地址，工作区来自节点自身。
// 两者都必须是服务端校验过的（地址要在 open 漂移项里），前端只负责传。

// ---- 拓扑布局 ----
// 简单的分层布局：VPC 框 → 每个交换机的列 → 列内资源卡片。
// 不引第三方图库：结构只有三层，自己算坐标反而更可控（也不用多几百 KB）。
const G = { pad: 18, titleH: 24, swW: 240, swGap: 16, nodeH: 56, nodeGap: 8,
  sgH: 26, sgW: 150, sgGap: 10, head: 20 };
// 状态色不再写死 hex：类名映射到 token（.st-* / .sk-*），暗色下自动跟随
const statusCls = (n) => `st-${n?.status || 'unmanaged'}`;
const strokeCls = (n) => `sk-${n?.status || 'unmanaged'}`;
const shortName = (n) => {
  let s = n.name || n.id || '';
  // 没有云侧名字时（例如资源已被删），TF 地址退化成 "module.ecs.alicloud_instance.this"，
  // 去掉 module 前缀和模块名，只留 "alicloud_instance.this" —— 短一些但还能认出是什么
  if (s.startsWith('module.')) {
    const parts = s.split('.');
    s = parts.slice(-2).join('.');
  }
  return s.length > 24 ? s.slice(0, 23) + '…' : s;
};

const topoSvg = computed(() => {
  const ns = topo.value.nodes || [];
  const groups = [];

  const build = (key, title, vpc, members) => {
    const real = members.filter((n) => n.type !== 'vpc'); // VPC 的 vpc_id 指向自己，必须排除
    const switches = real.filter((n) => n.type === 'vswitch')
      .map((sw) => ({ sw, nodes: real.filter((n) => n.vswitch_id === sw.id && n.type !== 'vswitch') }));
    const sgs = real.filter((n) => n.type === 'security_group');
    const loose = real.filter((n) => n.type !== 'vswitch' && n.type !== 'security_group' && !n.vswitch_id);
    return { key, title, vpc, status: vpc ? vpc.status : 'unmanaged', switches, sgs, loose,
      sgBoxes: {}, nodes: [] };
  };

  for (const vpc of ns.filter((n) => n.type === 'vpc')) {
    groups.push(build(vpc.id, vpc.name || vpc.id, vpc, ns.filter((n) => n.vpc_id === vpc.id)));
  }
  const orphans = ns.filter((n) => n.type !== 'vpc' && !n.vpc_id);
  if (orphans.length) groups.push(build('__orphan__', '无 VPC 归属', null, orphans));

  let y = 0;
  let width = 0;
  const edges = [];

  for (const g of groups) {
    const swH = g.switches.map((sw) => G.head + Math.max(sw.nodes.length, 1) * (G.nodeH + G.nodeGap));
    const looseH = g.loose.length ? G.head + g.loose.length * (G.nodeH + G.nodeGap) : 0;
    const sgRowH = g.sgs.length ? G.sgH + 10 : 0;
    const bodyH = Math.max(swH.length ? Math.max(...swH) : 0, looseH, 10);
    const contentW = g.switches.length
      ? g.switches.length * G.swW + (g.switches.length - 1) * G.swGap
      : G.swW;
    const sgW = g.sgs.length ? g.sgs.length * G.sgW + (g.sgs.length - 1) * G.sgGap : 0;
    g.x = 0; g.y = y;
    g.w = Math.max(contentW, sgW, 240) + G.pad * 2;
    g.h = G.pad * 2 + G.titleH + sgRowH + bodyH;
    width = Math.max(width, g.w);

    // 安全组：VPC 顶部一行
    g.sgs.forEach((sg, i) => {
      g.sgBoxes[sg.id] = {
        x: G.pad + i * (G.sgW + G.sgGap), y: g.y + G.pad + G.titleH, w: G.sgW, h: G.sgH, node: sg,
      };
    });

    const top = g.y + G.pad + G.titleH + sgRowH;
    g.switches.forEach((sw, i) => {
      const x = G.pad + i * (G.swW + G.swGap);
      const h = swH[i];
      sw.box = { x, y: top, w: G.swW, h };
      sw.nodes.forEach((n, j) => {
        const nb = { x: x + 6, y: top + G.head + j * (G.nodeH + G.nodeGap), w: G.swW - 12, h: G.nodeH, node: n };
        g.nodes.push(nb);
        (n.security_group_ids || []).forEach((sgID) => {
          const sb = g.sgBoxes[sgID];
          if (sb) edges.push({ x1: nb.x + nb.w / 2, y1: nb.y, x2: sb.x + sb.w / 2, y2: sb.y + sb.h });
        });
      });
    });

    // 没有交换机归属的资源（例如被删掉的实例、或未建交换机的资源）
    if (g.loose.length) {
      g.loose.forEach((n, j) => {
        const nb = { x: G.pad, y: top + G.head + j * (G.nodeH + G.nodeGap), w: G.swW, h: G.nodeH, node: n };
        g.nodes.push(nb);
      });
    }
    y = g.y + g.h + 14;
  }

  return { width: width || 400, height: y || 200, groups, edges };
});

async function repairNode(n) {
  if (!n.workspace_id || !n.address) {
    toast('该资源没有对应的 IaC 地址，无法修复', 'bad');
    return;
  }
  if (!confirm(`把 ${n.address} 恢复到代码描述的状态？\n\n只会改这一个资源，不会部署其它改动。`)) return;
  repairing.value = n.id;
  try {
    await ds.iacRepair({ workspace_id: n.workspace_id, addresses: [n.address], reason: '修复漂移：' + n.address });
    toast('已提交修复，结果见运行记录');
    await loadTopo();
  } catch (e) {
    toast(e.message || '修复失败', 'bad');
  } finally { repairing.value = ''; }
}

const shownRuns = computed(() =>
  showSuperseded.value ? runs.value : runs.value.filter((r) => r.state !== 'superseded')
);
const supersededCount = computed(() => runs.value.filter((r) => r.state === 'superseded').length);

// 三个弹窗统一 Esc 关闭
useEsc(() => !!selected.value, () => { selected.value = null; });
useEsc(() => !!typesOpen.value, () => { typesOpen.value = false; });
useEsc(() => !!acOpen.value, () => { acOpen.value = false; });
</script>

<template>
  <div class="page">
    <PageHead title="基础设施" :sub="'资源现状与变更记录 · 构建 ' + BUILD_ID">
      <button class="btn ghost" @click="refresh">刷新</button>
      <button v-if="page.k === 'accounts'" class="btn" :class="{ 'is-off': !can('iac:admin') }" @click="can('iac:admin') ? (acOpen = true) : toast('缺少能力 iac:admin')">登记云账号</button>
    </PageHead>

    <SubNav site="iac" :pages="pages" :current="page.k" />

    <div v-if="failed" class="card tpanel"><div style="font-size:13px;font-weight:500">{{ failed }}</div></div>

    <!-- 运行记录 -->
    <template v-else-if="page.k === 'runs'">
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
            <button class="btn ghost sm" @click="refresh">刷新</button>
          </div>
        </div>

        <div class="grid2">
          <div>
            <div class="card mb-3">
              <div class="sec">
                <h2>执行日志</h2>
                <span class="tiny">{{ logs.length }} 行</span>
              </div>
              <div class="logbox">
                <div v-if="!logs.length" class="ln">
                  <span class="msg dim">暂无日志（排队中或尚未开始）</span>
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
                  <span class="c-ok">+{{ summaryOf(detail).add }}</span>
                  <span class="mx-1">~{{ summaryOf(detail).change }}</span>
                  <span class="c-bad">-{{ summaryOf(detail).destroy }}</span>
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
                <th>目录</th>
                <th style="width:80px">事件</th>
                <th style="width:80px">触发</th>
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
                <td class="dim tiny">{{ TRIGGER[r.trigger] || r.trigger || '—' }}</td>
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
                <td colspan="9"><div class="empty">还没有记录。定时漂移检测或平台修复完成后，事件会出现在这里。</div></td>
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
          <button class="btn ghost sm" @click="discoverNow">扫描目录</button>
          <button class="btn sm" @click="checkNow">立即检测</button>
          <button class="btn ghost sm" @click="loadTopo">刷新</button>
          <span class="tiny dim">虚线 = 安全组归属；点卡片看详情，修复在详情里</span>
        </div>

        <div v-if="!topo.nodes.length" class="empty">
          还没有数据。先去「云账号」点一次「立即同步」采集清单。
        </div>

        <div v-else class="ovauto">
          <svg :viewBox="`0 0 ${topoSvg.width} ${topoSvg.height}`" :width="topoSvg.width"
               :height="topoSvg.height" class="topo">
            <g v-for="g in topoSvg.groups" :key="g.key">
              <rect :x="g.x" :y="g.y" :width="g.w" :height="g.h" rx="10" class="grp"
                    :class="{ dash: !g.vpc }" />
              <text :x="g.x + 14" :y="g.y + 17" font-size="12.5" font-weight="600" class="ttl"
                    :style="{ cursor: g.vpc ? 'pointer' : 'default' }"
                    @click="g.vpc ? selectNode(g.vpc) : null">
                {{ g.title }}
              </text>
              <text :x="g.x + g.w - 14" :y="g.y + 17" text-anchor="end" font-size="11"
                    :class="'st-' + (g.status || 'unmanaged')">
                {{ (STATUS_META[g.status] || {}).label || '' }}
              </text>

              <!-- 安全组：VPC 顶部一行 -->
              <g v-for="sg in g.sgs" :key="sg.id" style="cursor:pointer" @click="selectNode(sg)">
                <rect :x="g.sgBoxes[sg.id].x" :y="g.sgBoxes[sg.id].y"
                      :width="g.sgBoxes[sg.id].w" :height="G.sgH" rx="6" class="box"
                      :class="strokeCls(sg)" />
                <text :x="g.sgBoxes[sg.id].x + 9" :y="g.sgBoxes[sg.id].y + 17" font-size="11" class="cap">
                  安全组 · {{ shortName(sg) }}
                  <title>{{ sg.name }}（{{ sg.id }}）</title>
                </text>
              </g>

              <!-- 交换机框 -->
              <g v-for="sw in g.switches" :key="sw.sw.id" style="cursor:pointer" @click="selectNode(sw.sw)">
                <rect :x="sw.box.x" :y="sw.box.y" :width="sw.box.w" :height="sw.box.h" rx="8"
                      class="box" :class="strokeCls(sw.sw)" stroke-opacity="0.45" />
                <text :x="sw.box.x + 10" :y="sw.box.y + 14" font-size="11" class="cap">
                  交换机 · {{ shortName(sw.sw) }}
                  <title>{{ sw.sw.name }}（{{ sw.sw.id }}）</title>
                </text>
                <text v-if="!sw.nodes.length" :x="sw.box.x + 10" :y="sw.box.y + 36" font-size="10.5" class="cap2">
                  暂无纳管资源
                </text>
              </g>

              <!-- 资源卡片 -->
              <g v-for="b in g.nodes" :key="b.node.id" style="cursor:pointer" @click="selectNode(b.node)">
                <rect :x="b.x" :y="b.y" :width="b.w" :height="b.h" rx="7" class="box"
                      :class="strokeCls(b.node)" stroke-width="1.2" />
                <circle :cx="b.x + 12" :cy="b.y + 15" r="3.5" :class="statusCls(b.node)" />
                <text :x="b.x + 21" :y="b.y + 19" font-size="11.5" class="ttl">
                  {{ shortName(b.node) }}
                  <title>{{ b.node.name || b.node.id }}{{ b.node.address ? ' · ' + b.node.address : '' }}</title>
                </text>
                <text :x="b.x + 12" :y="b.y + 36" font-size="10.5" class="cap2">
                  {{ typeLabel(b.node.type) }} · {{ (STATUS_META[b.node.status] || {}).label }}
                  <template v-if="b.node.security_group_ids && b.node.security_group_ids.length">
                    · 安全组 {{ b.node.security_group_ids.length }}
                  </template>
                  <template v-else-if="b.node.workspace">
                    · {{ b.node.workspace }}
                  </template>
                </text>
                <text v-if="repairing === b.node.id" :x="b.x + b.w - 10" :y="b.y + 19" text-anchor="end"
                      font-size="10" class="st-warn">提交中…</text>
              </g>
            </g>

            <line v-for="(e, i) in topoSvg.edges" :key="'e' + i" :x1="e.x1" :y1="e.y1" :x2="e.x2" :y2="e.y2"
                  class="edge" stroke-width="1" stroke-dasharray="3 3" />
          </svg>
        </div>
      </div>
      <div v-if="selected" class="modal-bg" @click.self="selected = null">
        <div class="modal mid" role="dialog" aria-modal="true">
          <div style="display:flex;align-items:center;gap:8px">
            <span class="pill" :class="statusOf(selected).cls">{{ statusOf(selected).label }}</span>
            <span class="tiny dim">{{ typeLabel(selected.type) }}</span>
          </div>
          <h3 class="mono" style="margin:8px 0 4px">{{ selected.name || selected.id }}</h3>
          <div class="tiny mono dim">{{ selected.id }}</div>

          <table style="margin-top:12px">
            <tbody>
              <tr v-if="selected.vpc_id && selected.type !== 'vpc'"><td class="dim" style="width:110px">VPC</td><td class="mono tiny">{{ selected.vpc_id }}</td></tr>
              <tr v-if="selected.vswitch_id && selected.type !== 'vswitch'"><td class="dim">交换机</td><td class="mono tiny">{{ selected.vswitch_id }}</td></tr>
              <tr v-if="selected.type === 'ecs'">
                <td class="dim">安全组</td>
                <td class="mono tiny">
                  {{ selected.security_group_ids && selected.security_group_ids.length ? selected.security_group_ids.join('、') : '—' }}
                </td>
              </tr>
              <tr v-if="selected.type === 'security_group'">
                <td class="dim">关联实例</td><td class="mono tiny">{{ sgMembers }} 台</td>
              </tr>
              <tr v-if="selected.workspace"><td class="dim">所属目录</td><td class="mono tiny">{{ selected.workspace }}</td></tr>
              <tr v-if="selected.address"><td class="dim">IaC 地址</td><td class="mono tiny">{{ selected.address }}</td></tr>
              <tr v-for="(v, k) in (selected.attrs || {})" v-show="k !== 'rules'" :key="k">
                <td class="dim">{{ ATTR_LABEL[k] || k }}</td>
                <td class="mono tiny">{{ fmtAttr(v) }}</td>
              </tr>
            </tbody>
          </table>

          <div v-if="selected.attrs && selected.attrs.rules && selected.attrs.rules.length" style="margin-top:14px">
            <div class="tiny dim" style="margin-bottom:4px">
              安全组规则（{{ selected.attrs.rules.length }} 条，来自云侧实时读取）
            </div>
            <table>
              <thead>
                <tr>
                  <th style="width:56px">方向</th>
                  <th style="width:60px">协议</th>
                  <th style="width:92px">端口</th>
                  <th>来源 / 目标</th>
                  <th style="width:66px">策略</th>
                  <th style="width:56px">优先级</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="(r, i) in selected.attrs.rules" :key="i">
                  <td class="tiny">{{ String(r.direction).toLowerCase() === 'ingress' ? '入站' : '出站' }}</td>
                  <td class="mono tiny">{{ r.ip_protocol }}</td>
                  <td class="mono tiny">{{ r.port_range }}</td>
                  <td class="mono tiny">{{ String(r.direction).toLowerCase() === 'ingress' ? (r.source || '—') : (r.dest || '—') }}</td>
                  <td>
                    <span class="pill" :class="String(r.policy).toLowerCase() === 'accept' ? 'ok' : 'bad'">
                      {{ String(r.policy).toLowerCase() === 'accept' ? '允许' : '拒绝' }}
                    </span>
                  </td>
                  <td class="mono tiny">{{ r.priority }}</td>
                </tr>
              </tbody>
            </table>
          </div>
          <p v-else-if="selected.type === 'security_group'" class="tiny dim" style="margin-top:10px">
            还没有规则明细：点「云账号 → 立即同步」重新采集一次清单即可拉到。
          </p>

          <p v-if="selected.status === 'missing'" class="tiny" style="color:var(--danger);margin-top:10px">
            云端已经没有这个资源。state 里还留着它，修复会用上次成功部署的代码把它重建回来。
          </p>
          <p v-else-if="selected.status === 'drifted'" class="tiny" style="color:var(--warn);margin-top:10px">
            云端与代码不一致。修复只作用于这一个资源，不会带上未部署的改动。
          </p>
          <p v-else-if="selected.status === 'unmanaged'" class="tiny dim" style="margin-top:10px">
            这个资源不在任何 state 里，说明它是绕过 IaC 建的。只能 import 或删除，平台不能"修复"它。
          </p>

          <div style="display:flex;gap:8px;justify-content:flex-end;margin-top:14px">
            <button class="btn ghost sm" @click="selected = null">关闭</button>
            <button
              v-if="(selected.status === 'drifted' || selected.status === 'missing') && selected.workspace_id && selected.address"
              class="btn sm" :disabled="repairing === selected.id" @click="repairSelected"
            >{{ repairing === selected.id ? '提交中…' : '修复这个资源' }}</button>
          </div>
        </div>
      </div>

      <p class="tiny dim" style="margin-top:10px">
        结构：VPC → 交换机 → 资源；虚线是安全组归属。
        未纳管 = 云端有、state 里没有，只能 import 或删除；已丢失 = state 里有、云端没有（被删或被抢占式回收）。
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
              <th style="width:130px">最近同步</th>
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
              <td class="mono tiny dim">{{ a.inventory_synced_at ? when(a.inventory_synced_at) : '从未同步' }}</td>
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
