<script setup>
/**
 * 发布域页面（PRD docs/prd/07-Kargo发布集成-PRD.md v0.13）。
 *
 * 子页：发布单 / 版本 / 版本对照 / 管理应用。
 *   - 发布单：列表（按状态过滤）+ 详情（执行记录、事件流、操作按钮）
 *   - 版本：版本发现器结果 + 立即刷新
 *   - 版本对照：目标版本（git key）vs 已同步版本（Argo CD sync.revision）
 *   - 管理应用：发布应用列表 + 归档 + 新建/编辑（4 步向导 ReleaseAppWizard）
 *
 * 约定：
 *   - ?app= 不传 / 未知 → 当前用户第一个可见应用；切换应用会写回 URL；
 *   - 操作按钮按能力与状态显示（release:create / release:approve / release:rollback / release:admin）；
 *   - 所有表单控件带 id 或 name（Chrome 不对 form field 报 warning）。
 */
import { computed, onBeforeUnmount, onMounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import StateBlock from '../components/StateBlock.vue';
import ReleaseAppWizard from '../components/ReleaseAppWizard.vue';
import ReleaseOrderDetail from '../components/ReleaseOrderDetail.vue';
import { api } from '../lib/api';
import { can, toast } from '../lib/store';
import { byKey, pageOf } from '../domains';
import { PAGES } from '../data/mock';

const route = useRoute();
const router = useRouter();
const domain = byKey('release');
const page = computed(() => pageOf(domain, route.params.page));

const STATES = [
  ['', '全部'], ['draft', '草稿'], ['pending_approval', '待审批'], ['approved', '已批准'],
  ['promoting_next', '升小流量侧'], ['observing', '观察中'], ['promoting_main', '放行升主侧'],
  ['succeeded', '已成功'], ['failed', '已失败'], ['rolling_back', '回滚中'],
  ['rolled_back', '已回滚'], ['cancelled', '已取消'],
];
const STATE_TXT = Object.fromEntries(STATES.filter((x) => x[0]));
const STATE_CLS = {
  draft: 'idle', pending_approval: 'warn', approved: 'warn', promoting_next: 'run',
  observing: 'warn', promoting_main: 'run', succeeded: 'ok', failed: 'bad',
  rolling_back: 'warn', rolled_back: 'idle', cancelled: 'idle',
};

const canCreate = computed(() => can('release:create'));
const canApprove = computed(() => can('release:approve'));
const canRollback = computed(() => can('release:rollback'));
const canAdmin = computed(() => can('release:admin'));

// ---- 应用列表 + 当前应用 ----
const apps = ref([]);
const curApp = ref('');
const cur = computed(() => apps.value.find((a) => a.id === curApp.value) || null);
const loading = ref(true);
const err = ref('');

async function loadApps() {
  err.value = '';
  try {
    const d = await api.releaseApps();
    apps.value = d.apps || [];
    const want = route.query.app;
    if (want && apps.value.some((a) => a.id === want)) curApp.value = want;
    else if (!apps.value.some((a) => a.id === curApp.value)) {
      curApp.value = apps.value.length ? apps.value[0].id : '';
    }
  } catch (e) {
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}
function pickApp(id) {
  curApp.value = id;
  router.replace({ path: route.path, query: { ...route.query, app: id } });
}

// ---- 发布单 ----
const orders = ref([]);
const stateFilter = ref('');
const orderErr = ref('');
const detail = ref(null);
const detailSides = ref(null);
const listSides = ref(null);
const orderBusy = ref(false);
const RUNNING_STATES = new Set(['promoting_next', 'observing', 'promoting_main', 'rolling_back']);

async function loadOrders() {
  if (!curApp.value) { orders.value = []; listSides.value = null; return; }
  orderErr.value = '';
  const appId = curApp.value;
  try {
    const d = await api.releaseOrders(appId, stateFilter.value);
    if (appId !== curApp.value) return;
    orders.value = d.orders || [];
  } catch (e) {
    orderErr.value = e.message || '加载失败';
  }
  // KPI 的主侧/小流量侧当前版本：读 Argo CD 已同步版本
  api.deliverySides(appId).then((d) => { if (appId === curApp.value) listSides.value = d; }).catch(() => {});
}
const kpiRunning = computed(() => orders.value.filter((o) => RUNNING_STATES.has(o.state)).length);
const kpiPending = computed(() => orders.value.filter((o) => o.state === 'pending_approval').length);
function sideVersion(which) {
  const cs = listSides.value?.components || [];
  if (!cs.length) return '—';
  const vs = [...new Set(cs.map((c) => c[which].synced || c[which].target || '—'))];
  return cs.length > 1 ? `${vs.length} 套 · ${vs.join(' / ')}` : vs[0];
}
const kpiMainVer = computed(() => sideVersion('main'));
// 单侧应用（无 next 侧，ADR 0008）：sides.next 两字段空，没有小流量侧
const curSingleSide = computed(() => {
  const a = cur.value;
  if (!a || a.versionMode === 'independent') return false;
  return !(a.sides?.next?.key || a.sides?.next?.argoApp);
});
function isSingleSideApp(a) {
  return a && a.versionMode !== 'independent' && !(a.sides?.next?.key || a.sides?.next?.argoApp);
}
const kpiNextVer = computed(() => {
  if (curSingleSide.value) return '—（单侧）';
  return sideVersion('next');
});
// 「当前卡在」：一步看懂这张单停在哪
function stuckAt(o) {
  switch (o.state) {
    case 'draft': return '草稿（待提交审批）';
    case 'pending_approval': return '待审批';
    case 'approved': return curSingleSide.value
      ? '待开始（可 start → 一次 commit 只写 main key + sync 主侧）'
      : '待开始（可 start → 一次 commit + sync 小流量侧）';
    case 'promoting_next': return 'sync 小流量侧 / 等 Argo CD 收敛';
    case 'observing': return `观察窗（判据 ${o.verdict || '未判'}）`;
    case 'promoting_main': return curSingleSide.value ? 'sync 主侧 / 等 Argo CD 收敛' : '放行后等主侧 sync 收敛';
    case 'succeeded': return '—';
    case 'failed': return `失败（${o.currentLeg === 'main' || curSingleSide.value ? '主侧' : '小流量侧'}）· 可重试或回滚`;
    case 'rolling_back': return '回滚中 / 等收敛';
    case 'rolled_back': return '—';
    case 'cancelled': return '—';
    default: return '—';
  }
}
// 执行动作是异步的：写 git / 迁移状态同步完成，sync 等收敛在后台（接口 202 立即返回）。
// 详情页在当前单处于「执行态」时每 3s 拉一次，直到离开执行态（→ observing / succeeded / failed）。
const IN_FLIGHT_STATES = new Set(['promoting_next', 'promoting_main', 'rolling_back']);
let detailPoll = null;
function stopDetailPoll() {
  if (detailPoll) { clearTimeout(detailPoll); detailPoll = null; }
}
function scheduleDetailPoll(id) {
  stopDetailPoll();
  const o = detail.value?.order;
  if (!o || o.id !== id || !IN_FLIGHT_STATES.has(o.state)) return;
  detailPoll = setTimeout(async () => {
    if (!detail.value || detail.value.order.id !== id) return;
    await openOrder(id);
    await loadOrders();
  }, 3000);
}
async function openOrder(id) {
  try {
    detail.value = await api.releaseOrder(id);
    // 两侧当前（主侧/小流量侧 的已同步版本）：详情页右栏用
    const appId = detail.value?.app?.id || detail.value?.order?.appId || curApp.value;
    // 轮询刷新时保留旧数据（同一应用）避免闪烁；切换应用/订单才清空
    if (!detailSides.value || detailSides.value.app !== appId) detailSides.value = null;
    api.deliverySides(appId).then((d) => {
      if (detail.value && detail.value.order.id === id) detailSides.value = d;
    }).catch(() => {});
  } catch (e) {
    toast(e.message || '读取发布单失败');
  }
  scheduleDetailPoll(id);
}
function closeDetail() { stopDetailPoll(); detail.value = null; detailSides.value = null; }

const OK_MSG = {
  submit: '已提交审批', approve: '已批准', reject: '已驳回', cancel: '已取消',
  start: '已写入两侧 key，正在等小流量侧收敛…', release: '已放行，正在等主侧收敛…',
  rollback: '已提交回滚，正在等收敛…', retry: '已重试，正在等收敛…', judge: '已记录判据',
};
function actOkMsg(action) {
  if (action === 'start' && curSingleSide.value) return '已写入主侧 key，正在等主侧收敛…';
  return OK_MSG[action] || '操作成功';
}
async function act(action, payload = {}) {
  if (!detail.value) return;
  if (action === 'rollback' && !window.confirm('确认回滚本次发布？（一次回滚 commit 恢复本单写过的 key，并只 sync 已同步过的侧）')) return;
  orderBusy.value = true;
  try {
    await api.releaseAct(detail.value.order.id, action, payload);
    toast(actOkMsg(action));
    await loadOrders();
    await openOrder(detail.value.order.id);
  } catch (e) {
    toast(e.message || '操作失败');
    await openOrder(detail.value.order.id);
  } finally {
    orderBusy.value = false;
  }
}

// ---- 新建发布单（草稿） ----
const newOpen = ref(false);
const newComps = ref([]);
const newComment = ref('');
const versions = ref([]);

function openNewOrder() {
  const app = cur.value;
  newComps.value = (app?.components || []).map((c) => ({ component: c.id, version: '' }));
  newComment.value = '';
  newOpen.value = true;
  // 预填最新版本（默认最新，可在下拉里改历史版本；只能选已发现的版本）
  api.deliveryVersions(curApp.value).then((d) => {
    versions.value = d.versions || [];
    for (const c of newComps.value) {
      const best = versionsFor(c.component)[0];
      if (best && !c.version) c.version = best.version;
    }
  }).catch(() => {});
}
function versionsFor(component) {
  return versions.value.filter((v) => v.component === component);
}
async function createOrder() {
  if (!newComps.value.length) { toast('应用还没有组件'); return; }
  if (newComps.value.some((c) => !c.version)) { toast('每个组件都要选版本'); return; }
  try {
    const o = await api.createReleaseOrder({ app: curApp.value, components: newComps.value, comment: newComment.value });
    toast(`已建单 ${o.id}`);
    newOpen.value = false;
    await loadOrders();
    await openOrder(o.id);
  } catch (e) {
    toast(e.message || '建单失败');
  }
}

// ---- 版本 ----
const versionsErr = ref('');
async function loadVersions() {
  if (!curApp.value) { versions.value = []; return; }
  versionsErr.value = '';
  try {
    const d = await api.deliveryVersions(curApp.value);
    versions.value = d.versions || [];
  } catch (e) {
    versionsErr.value = e.message || '加载失败';
  }
}
async function refreshVersions() {
  try {
    const d = await api.refreshDeliveryVersions(curApp.value);
    toast(`版本发现器：新增 ${d.added} 个版本${(d.skipped || []).length ? `，跳过 ${d.skipped.length} 个源` : ''}`);
    await loadVersions();
  } catch (e) {
    toast(e.message || '刷新失败');
  }
}

// ---- 版本对照 ----
const sides = ref(null);
const sidesErr = ref('');
async function loadSides() {
  if (!curApp.value) { sides.value = null; return; }
  sidesErr.value = '';
  try {
    sides.value = await api.deliverySides(curApp.value);
  } catch (e) {
    sidesErr.value = e.message || '加载失败';
    sides.value = null;
  }
}

// ---- 管理应用 ----
const wizardOpen = ref(false);
const wizardApp = ref(null);
function openWizard(app) {
  wizardApp.value = app || null;
  wizardOpen.value = true;
}
async function onWizardSaved() {
  await loadApps();
}
async function archive(app) {
  if (!window.confirm(`确认归档发布应用 ${app.id}？`)) return;
  try {
    await api.archiveReleaseApp(app.id);
    toast('已归档');
    await loadApps();
  } catch (e) {
    toast(e.message || '归档失败');
  }
}

async function loadPage() {
  if (page.value.k === 'apps') return;
  if (!curApp.value) { orders.value = []; versions.value = []; sides.value = null; return; }
  if (page.value.k === 'list') await loadOrders();
  else if (page.value.k === 'versions') await loadVersions();
  else if (page.value.k === 'sides') await loadSides();
}

watch([() => page.value.k, curApp], () => { closeDetail(); loadPage(); });
watch(stateFilter, () => { if (page.value.k === 'list') loadOrders(); });
onMounted(async () => { await loadApps(); await loadPage(); });
onBeforeUnmount(stopDetailPoll);
</script>

<template>
  <div class="page">
    <SubNav site="release" :pages="PAGES.release" :current="page.k" />

    <PageHead title="发布" sub="一次提交（两侧 key 同写）· 两次 sync（先小流量侧、放行后主侧）· Argo CD 只读判收敛">
      <template v-if="page.k !== 'apps' && apps.length">
        <label class="tiny" for="rel-app-picker">应用</label>
        <select id="rel-app-picker" class="sel" style="min-width: 220px" :value="curApp" @change="pickApp($event.target.value)">
          <option v-for="a in apps" :key="a.id" :value="a.id">{{ a.id }} · {{ a.name }}</option>
        </select>
      </template>
      <span v-if="page.k === 'list' && listSides && !detail" class="pill idle">权重 90/10</span>
      <button v-if="page.k === 'list' && canCreate" class="btn sm" :disabled="!curApp" @click="openNewOrder">＋ 新建发布单</button>
      <button v-if="page.k === 'apps' && canAdmin" class="btn sm" @click="openWizard(null)">＋ 新建发布应用</button>
    </PageHead>

    <div v-if="err" class="card mb-4"><StateBlock kind="error" title="发布应用加载失败" :desc="err" /></div>
    <div v-else-if="loading" class="card mb-4"><StateBlock kind="loading" variant="table" :rows="4" /></div>

    <!-- ============ 发布单 ============ -->
    <template v-if="page.k === 'list'">
      <!-- 详情页（对齐原型：进度链 / 判据 / 事件 / 右栏操作） -->
      <ReleaseOrderDetail
        v-if="detail"
        :detail="detail"
        :sides="detailSides"
        :caps="{ create: canCreate, approve: canApprove, rollback: canRollback }"
        :busy="orderBusy"
        @back="closeDetail"
        @act="act"
      />
      <div v-else-if="!loading && !err && !apps.length" class="card">
        <StateBlock kind="empty" title="还没有可见的发布应用" desc="先到「管理应用」新建发布应用；或找管理员确认归属团队。">
          <button v-if="canAdmin" class="btn sm" @click="router.push({ path: '/release/apps' })">去管理应用</button>
        </StateBlock>
      </div>

      <template v-else>
        <!-- KPI：进行中 / 待审批 / 两侧当前版本（对齐原型） -->
        <div class="stats">
          <div class="card stat">
            <div class="k">进行中的发布单</div>
            <div class="v">{{ kpiRunning }}</div>
            <div class="d">promoting_next / observing / promoting_main / rolling_back</div>
          </div>
          <div class="card stat">
            <div class="k">待审批</div>
            <div class="v">{{ kpiPending }}</div>
            <div class="d">pending_approval（当前应用）</div>
          </div>
          <div class="card stat">
            <div class="k">主侧当前版本</div>
            <div class="v">{{ kpiMainVer }}</div>
            <div class="d">Argo CD 已同步版本（sync.revision）</div>
          </div>
          <div class="card stat">
            <div class="k">小流量侧当前版本</div>
            <div class="v">{{ kpiNextVer }}</div>
            <div class="d">{{ curSingleSide ? '单侧应用（无 next 侧）' : 'Argo CD 已同步版本（sync.revision）' }}</div>
          </div>
        </div>

        <div class="filterbar">
          <label class="tiny" for="rel-state">状态</label>
          <select id="rel-state" v-model="stateFilter">
            <option v-for="s in STATES" :key="s[0]" :value="s[0]">{{ s[1] }}</option>
          </select>
          <span class="cnt">共 {{ orders.length }} 张单</span>
        </div>

        <div v-if="orderErr" class="card mb-4"><StateBlock kind="error" title="发布单加载失败" :desc="orderErr" /></div>

        <div v-else-if="!orders.length" class="card mb-4">
          <StateBlock kind="empty" title="没有发布单" desc="点右上角「新建发布单」选版本建草稿。" />
        </div>

        <div v-else class="card mb-4">
          <div class="tablewrap">
            <table>
              <thead>
                <tr>
                  <th style="width: 90px">单号</th><th style="width: 120px">版本</th><th style="width: 110px">状态</th>
                  <th>当前卡在</th><th style="width: 100px">commit</th>
                  <th style="width: 130px">建单人</th><th style="width: 150px">更新时间</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="o in orders" :key="o.id" class="clickable" title="点击查看发布单详情" @click="openOrder(o.id)">
                  <td class="mono">{{ o.id }}</td>
                  <td class="mono">
                    {{ o.versionLabel }}
                    <div v-if="o.components && o.components.length > 1" class="tiny dim">
                      <span v-for="c in o.components" :key="c.component" class="tag" style="margin-right: 2px">{{ c.component }} {{ c.version }}</span>
                    </div>
                  </td>
                  <td><span class="pill" :class="STATE_CLS[o.state] || 'idle'">{{ STATE_TXT[o.state] || o.state }}</span></td>
                  <td class="tiny">{{ stuckAt(o) }}</td>
                  <td class="mono dim">{{ o.commitSha ? o.commitSha.slice(0, 7) : '—' }}</td>
                  <td class="tiny">{{ o.createdBy }}</td>
                  <td class="mono dim tiny">{{ o.updatedAt || o.createdAt }}</td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- 新建发布单表单 -->
        <div v-if="newOpen" class="card mb-4">
          <div class="sec">
            <h2>新建发布单（草稿）</h2>
            <span class="tiny">{{ curApp }} · {{ cur?.versionMode }} · 默认最新版本，可选历史版本</span>
          </div>
          <div style="padding: 12px 16px">
            <div v-for="(c, i) in newComps" :key="c.component" class="row2" style="margin-bottom: 6px">
              <div class="fld">
                <label :for="`rel-new-comp-${i}`">组件 {{ c.component }} 版本</label>
                <!-- 只能从版本发现器已发现的版本里选（不允许手输：不存在的版本会让 start 后 sync 永不收敛） -->
                <select :id="`rel-new-comp-${i}`" v-model="c.version">
                  <option v-if="!versionsFor(c.component).length" value="" disabled>暂无已发现版本，先到「可用版本」页点「立即检查」</option>
                  <option v-for="v in versionsFor(c.component)" :key="v.version" :value="v.version">{{ v.version }}</option>
                </select>
              </div>
            </div>
            <div class="fld">
              <label for="rel-new-comment">备注</label>
              <input id="rel-new-comment" v-model="newComment" placeholder="如：修复订单超时" />
            </div>
            <div style="display: flex; gap: 8px">
              <button class="btn sm" @click="createOrder">建单</button>
              <button class="btn ghost sm" @click="newOpen = false">取消</button>
            </div>
          </div>
        </div>

      </template>
    </template>

    <!-- ============ 版本 ============ -->
    <template v-else-if="page.k === 'versions'">
      <div class="filterbar">
        <span class="tiny">{{ curApp || '—' }} 的可用版本（版本发现器扫出来的）</span>
        <button v-if="canCreate" class="btn sm" :disabled="!curApp" @click="refreshVersions">立即检查新版本</button>
      </div>
      <div v-if="versionsErr" class="card"><StateBlock kind="error" title="版本加载失败" :desc="versionsErr" /></div>
      <div v-else-if="!versions.length" class="card"><StateBlock kind="empty" title="还没有版本" desc="点「立即检查新版本」或等发现器周期扫描。" /></div>
      <div v-else class="card">
        <div class="tablewrap">
          <table>
            <thead><tr><th>组件</th><th>版本</th><th>digest</th><th>来源</th><th>source_ref</th><th>发现时间</th></tr></thead>
            <tbody>
              <tr v-for="v in versions" :key="v.component + '|' + v.version">
                <td class="mono">{{ v.component }}</td>
                <td class="mono">{{ v.version }}</td>
                <td class="mono tiny dim">{{ v.digest || '—' }}</td>
                <td class="tiny">{{ v.source || '—' }}</td>
                <td class="mono tiny">{{ v.sourceRef || '—' }}</td>
                <td class="mono tiny dim">{{ v.discoveredAt || v.firstSeenAt || '—' }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </template>

    <!-- ============ 版本对照 ============ -->
    <template v-else-if="page.k === 'sides'">
      <div v-if="sidesErr" class="card"><StateBlock kind="error" title="版本对照加载失败" :desc="sidesErr" /></div>
      <div v-else-if="!sides || !sides.components || !sides.components.length" class="card">
        <StateBlock kind="empty" title="还不能对照" desc="应用需要有组件与可读的生效文件（凭据 / 仓库连通）。" />
      </div>
      <template v-else>
        <div class="card mb-4">
          <div class="sec">
            <h2>两侧版本对照 · {{ sides.app }}</h2>
            <span class="tiny">权重 {{ sides.weights }} 是 git 常量，发布动作不改它</span>
          </div>
          <div class="tablewrap">
            <table>
              <thead>
                <tr>
                  <th style="width: 100px">组件</th>
                  <th>小流量侧 next（目标 / 已同步）</th>
                  <th>主侧 main（目标 / 已同步）</th>
                  <th style="width: 170px">同步状态</th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="c in sides.components" :key="c.component">
                  <td class="mono">{{ c.component }}</td>
                  <td>
                    <template v-if="!c.next.key && !c.next.argoApp">—（单侧）</template>
                    <template v-else>
                      <span class="mono">{{ c.next.target || '—' }}</span>
                      <span class="dim"> / </span>
                      <span class="mono">{{ c.next.synced || '—' }}</span>
                      <div class="tiny dim">{{ c.next.key }} · {{ c.next.argoApp || '—' }}</div>
                    </template>
                  </td>
                  <td>
                    <span class="mono">{{ c.main.target || '—' }}</span>
                    <span class="dim"> / </span>
                    <span class="mono">{{ c.main.synced || '—' }}</span>
                    <div class="tiny dim">{{ c.main.key }} · {{ c.main.argoApp || '—' }}</div>
                  </td>
                  <td class="tiny">
                    <template v-if="!c.next.key && !c.next.argoApp">
                      main: {{ c.main.syncStatus || '—' }} / {{ c.main.healthStatus || '—' }}<br />
                    </template>
                    <template v-else>
                      next: {{ c.next.syncStatus || '—' }} / {{ c.next.healthStatus || '—' }}<br />
                      main: {{ c.main.syncStatus || '—' }} / {{ c.main.healthStatus || '—' }}<br />
                    </template>
                    <span v-if="c.main.target && c.main.synced && c.main.target !== c.main.synced" class="pill warn">主侧待放行 sync</span>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
          <div class="tiny" style="margin: 10px 16px">
            目标版本读 git key；已同步版本读 Argo CD <code class="mono">status.sync.revision</code>。观察期主侧「目标 0.8.0 / 已同步 0.7.0」是正常的（目标已写进 git，但还没放行 sync）。
          </div>
        </div>
      </template>
    </template>

    <!-- ============ 管理应用 ============ -->
    <template v-else-if="page.k === 'apps'">
      <ReleaseAppWizard v-if="wizardOpen" :app="wizardApp" @close="wizardOpen = false" @saved="onWizardSaved" />

      <div v-if="!apps.length" class="card">
        <StateBlock kind="empty" title="还没有发布应用" desc="点右上角「新建发布应用」走 4 步向导登记。">
          <button v-if="canAdmin" class="btn sm" @click="openWizard(null)">新建发布应用</button>
        </StateBlock>
      </div>
      <div v-else class="card">
        <div class="tablewrap">
          <table>
            <thead>
              <tr>
                <th style="width: 140px">应用</th><th style="width: 90px">版本模式</th><th>组件</th>
                <th>gitops 仓库 / 生效文件</th><th style="width: 120px">凭据</th>
                <th>两侧 Argo CD 应用</th><th style="width: 170px"></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="a in apps" :key="a.id">
                <td><b>{{ a.id }}</b><div class="tiny dim">{{ a.name }} · {{ a.owner || '未设 owner' }}</div></td>
                <td><span class="tag">{{ a.versionMode }}</span></td>
                <td>
                  <span v-for="c in a.components" :key="c.id" class="tag">{{ c.id }}</span>
                </td>
                <td>
                  <div class="mono tiny">{{ a.repo?.url }}@{{ a.repo?.branch }} · {{ a.repo?.file || '未选生效文件' }}</div>
                  <div class="tiny dim">认证 {{ a.repo?.auth?.mode }}{{ a.repo?.auth?.envRef ? ` · env ${a.repo.auth.envRef}` : '' }}</div>
                </td>
                <td>
                  <span class="pill" :class="(a.hasCredential || a.repo?.auth?.source === 'platform') ? 'ok' : 'idle'">{{ a.hasCredential ? '已加密保存' : (a.repo?.auth?.source === 'platform' ? '平台固定 key' : '未保存') }}</span>
                </td>
                <td class="tiny">
                  <template v-if="a.versionMode === 'independent' && a.componentSides && a.componentSides.length">
                    <div v-for="cs in a.componentSides" :key="cs.component">
                      <code class="mono">{{ cs.next.argoApp }}</code> / <code class="mono">{{ cs.main.argoApp }}</code>
                    </div>
                  </template>
                  <template v-else-if="isSingleSideApp(a)">
                    <code class="mono">{{ a.sides?.main?.argoApp || '—' }}</code>
                    <span class="dim"> · 单侧（无 next 侧）</span>
                  </template>
                  <template v-else>
                    <code class="mono">{{ a.sides?.next?.argoApp || '—' }}</code> / <code class="mono">{{ a.sides?.main?.argoApp || '—' }}</code>
                  </template>
                </td>
                <td>
                  <button v-if="canAdmin" class="btn ghost sm" @click="openWizard(a)">编辑</button>
                  <button v-if="canAdmin" class="btn ghost sm" @click="archive(a)">归档</button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
      <div v-if="!canAdmin" class="tiny" style="margin: 10px 0">
        只有具备 <code class="mono">release:admin</code> 的身份可以新建 / 编辑 / 归档发布应用。
      </div>
    </template>
  </div>
</template>
