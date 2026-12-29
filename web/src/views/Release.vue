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
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import StateBlock from '../components/StateBlock.vue';
import ReleaseAppWizard from '../components/ReleaseAppWizard.vue';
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
const orderBusy = ref(false);

async function loadOrders() {
  if (!curApp.value) { orders.value = []; return; }
  orderErr.value = '';
  try {
    const d = await api.releaseOrders(curApp.value, stateFilter.value);
    orders.value = d.orders || [];
  } catch (e) {
    orderErr.value = e.message || '加载失败';
  }
}
async function openOrder(id) {
  try {
    detail.value = await api.releaseOrder(id);
  } catch (e) {
    toast(e.message || '读取发布单失败');
  }
}
function closeDetail() { detail.value = null; }

const OK_MSG = {
  submit: '已提交审批', approve: '已批准', reject: '已驳回', cancel: '已取消',
  start: '已提交一次 commit（两侧 key）并 sync 小流量侧', release: '已放行并 sync 主侧',
  rollback: '已提交回滚并 sync 已同步侧', retry: '已重试', judge: '已记录判据',
};
async function act(action, payload = {}) {
  if (!detail.value) return;
  if (action === 'rollback' && !window.confirm('确认回滚本次发布？（一次回滚 commit 恢复本单写过的 key，并只 sync 已同步过的侧）')) return;
  orderBusy.value = true;
  try {
    await api.releaseAct(detail.value.order.id, action, payload);
    toast(OK_MSG[action] || '操作成功');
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
  // 预填最新版本（默认最新，可在输入框里改历史版本）
  api.deliveryVersions(curApp.value).then((d) => {
    versions.value = d.versions || [];
    for (const c of newComps.value) {
      const best = versions.value.find((v) => v.component === c.component);
      if (best && !c.version) c.version = best.version;
    }
  }).catch(() => {});
}
async function createOrder() {
  if (!newComps.value.length) { toast('应用还没有组件'); return; }
  if (newComps.value.some((c) => !c.version)) { toast('每个组件都要填版本'); return; }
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
      <button v-if="page.k === 'list' && canCreate" class="btn sm" :disabled="!curApp" @click="openNewOrder">＋ 新建发布单</button>
      <button v-if="page.k === 'apps' && canAdmin" class="btn sm" @click="openWizard(null)">＋ 新建发布应用</button>
    </PageHead>

    <div v-if="err" class="card mb-4"><StateBlock kind="error" title="发布应用加载失败" :desc="err" /></div>
    <div v-else-if="loading" class="card mb-4"><StateBlock kind="loading" variant="table" :rows="4" /></div>

    <!-- ============ 发布单 ============ -->
    <template v-if="page.k === 'list'">
      <div v-if="!loading && !err && !apps.length" class="card">
        <StateBlock kind="empty" title="还没有可见的发布应用" desc="先到「管理应用」新建发布应用；或找管理员确认归属团队。">
          <button v-if="canAdmin" class="btn sm" @click="router.push({ path: '/release/apps' })">去管理应用</button>
        </StateBlock>
      </div>

      <template v-else>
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
                  <th>组件</th><th style="width: 120px">commit</th><th style="width: 110px">判据</th>
                  <th style="width: 130px">建单人</th><th style="width: 150px">创建时间</th><th style="width: 70px"></th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="o in orders" :key="o.id">
                  <td class="mono">{{ o.id }}</td>
                  <td class="mono">{{ o.versionLabel }}</td>
                  <td><span class="pill" :class="STATE_CLS[o.state] || 'idle'">{{ STATE_TXT[o.state] || o.state }}</span></td>
                  <td>
                    <span v-for="c in o.components" :key="c.component" class="tag">{{ c.component }} {{ c.version }}</span>
                  </td>
                  <td class="mono dim">{{ o.commitSha ? o.commitSha.slice(0, 7) : '—' }}</td>
                  <td class="tiny">{{ o.verdict || '—' }}</td>
                  <td class="tiny">{{ o.createdBy }}</td>
                  <td class="mono dim tiny">{{ o.createdAt }}</td>
                  <td><button class="btn ghost sm" @click="openOrder(o.id)">详情</button></td>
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
                <input :id="`rel-new-comp-${i}`" v-model="c.version" list="rel-version-list" placeholder="0.8.0" />
              </div>
            </div>
            <datalist id="rel-version-list">
              <option v-for="v in versions" :key="v.component + '|' + v.version" :value="v.version">{{ v.component }}</option>
            </datalist>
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

        <!-- 发布单详情 -->
        <div v-if="detail" class="card mb-4">
          <div class="sec">
            <h2>发布单 {{ detail.order.id }}</h2>
            <span class="tiny">
              <span class="pill" :class="STATE_CLS[detail.order.state] || 'idle'">{{ STATE_TXT[detail.order.state] || detail.order.state }}</span>
              · {{ detail.order.versionLabel }} · {{ detail.app?.id }}
              <template v-if="detail.order.commitSha"> · commit <code class="mono">{{ detail.order.commitSha.slice(0, 7) }}</code></template>
            </span>
            <button class="btn ghost sm" @click="closeDetail">收起</button>
          </div>
          <div style="padding: 12px 16px">
            <div class="tiny" style="margin-bottom: 8px">
              判据：<b>{{ detail.order.verdict || '未判' }}</b>
              · 建单 {{ detail.order.createdBy }} @ {{ detail.order.createdAt }}
              <template v-if="detail.order.approvedBy"> · 批准 {{ detail.order.approvedBy }}</template>
              <template v-if="detail.order.observingUntil"> · 观察窗到 {{ detail.order.observingUntil }}</template>
              <template v-if="detail.order.rollbackCommit"> · 回滚 commit <code class="mono">{{ detail.order.rollbackCommit.slice(0, 7) }}</code></template>
            </div>

            <div class="tablewrap" style="margin-bottom: 10px">
              <table>
                <thead><tr><th>组件</th><th>目标版本</th><th>digest</th><th>状态</th></tr></thead>
                <tbody>
                  <tr v-for="c in detail.order.components" :key="c.component">
                    <td class="mono">{{ c.component }}</td>
                    <td class="mono">{{ c.version }}</td>
                    <td class="mono tiny dim">{{ c.digest || '—' }}</td>
                    <td><span class="pill" :class="STATE_CLS[c.state] || 'idle'">{{ STATE_TXT[c.state] || c.state || '—' }}</span></td>
                  </tr>
                </tbody>
              </table>
            </div>

            <div style="display: flex; gap: 8px; flex-wrap: wrap; margin-bottom: 12px">
              <template v-if="detail.order.state === 'draft'">
                <button v-if="canCreate" class="btn sm" :disabled="orderBusy" @click="act('submit')">提交审批</button>
                <button v-if="canCreate" class="btn ghost sm" :disabled="orderBusy" @click="act('cancel')">取消</button>
              </template>
              <template v-else-if="detail.order.state === 'pending_approval'">
                <button v-if="canApprove" class="btn sm" :disabled="orderBusy" @click="act('approve')">批准</button>
                <button v-if="canApprove" class="btn ghost sm" :disabled="orderBusy" @click="act('reject')">驳回</button>
                <button v-if="canCreate" class="btn ghost sm" :disabled="orderBusy" @click="act('cancel')">取消</button>
              </template>
              <template v-else-if="detail.order.state === 'approved'">
                <button v-if="canCreate" class="btn sm" :disabled="orderBusy" @click="act('start')">开始（一次 commit 写两侧 key + sync 小流量侧）</button>
                <button v-if="canCreate" class="btn ghost sm" :disabled="orderBusy" @click="act('cancel')">取消</button>
              </template>
              <template v-else-if="detail.order.state === 'observing'">
                <button v-if="canApprove" class="btn sm" :disabled="orderBusy || detail.order.verdict !== 'PASS'" @click="act('release')">放行升主侧（只 sync 主侧）</button>
                <button v-if="canApprove" class="btn ghost sm" :disabled="orderBusy" @click="act('judge', { verdict: 'PASS' })">判据 PASS</button>
                <button v-if="canApprove" class="btn ghost sm" :disabled="orderBusy" @click="act('judge', { verdict: 'INCONCLUSIVE' })">判据 INCONCLUSIVE</button>
                <button v-if="canApprove" class="btn ghost sm" :disabled="orderBusy" @click="act('judge', { verdict: 'FAIL' })">判据 FAIL</button>
                <button v-if="canRollback" class="btn danger sm" :disabled="orderBusy" @click="act('rollback')">回滚小流量侧</button>
              </template>
              <template v-else-if="detail.order.state === 'failed'">
                <button v-if="canCreate" class="btn sm" :disabled="orderBusy" @click="act('retry')">重试（不重写 git，重新 sync）</button>
                <button v-if="canRollback" class="btn danger sm" :disabled="orderBusy" @click="act('rollback')">回滚</button>
              </template>
              <template v-else-if="detail.order.state === 'promoting_main' || detail.order.state === 'succeeded'">
                <button v-if="canRollback" class="btn danger sm" :disabled="orderBusy" @click="act('rollback')">回滚本次发布（两侧都退）</button>
              </template>
            </div>

            <div v-if="detail.executions && detail.executions.length" class="tablewrap" style="margin-bottom: 10px">
              <table>
                <thead><tr><th>action</th><th>状态</th><th>commit</th><th>Argo CD 应用</th><th>revision</th><th>health</th><th>message</th></tr></thead>
                <tbody>
                  <tr v-for="x in detail.executions" :key="x.id">
                    <td class="mono">{{ x.action }}</td>
                    <td><span class="pill" :class="x.status === 'succeeded' ? 'ok' : x.status === 'failed' ? 'bad' : 'run'">{{ x.status }}</span></td>
                    <td class="mono dim">{{ x.commitSha ? x.commitSha.slice(0, 7) : '—' }}</td>
                    <td class="mono tiny">{{ x.argoApp }}</td>
                    <td class="mono tiny">{{ x.argoRevision || '—' }}</td>
                    <td class="tiny">{{ x.argoHealth || '—' }}</td>
                    <td class="tiny">{{ x.message || '—' }}</td>
                  </tr>
                </tbody>
              </table>
            </div>

            <div class="sec" style="padding: 6px 0"><h2 style="font-size: 13px">事件流</h2></div>
            <div v-if="detail.events && detail.events.length" class="tiny">
              <div v-for="e in detail.events" :key="e.id" style="padding: 3px 0">
                <b class="mono">{{ e.action }}</b> · {{ e.actor }} <span class="dim">@ {{ e.at }}</span>
                <template v-if="e.comment"> · {{ e.comment }}</template>
              </div>
            </div>
            <div v-else class="tiny dim">暂无事件</div>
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
                    <span class="mono">{{ c.next.target || '—' }}</span>
                    <span class="dim"> / </span>
                    <span class="mono">{{ c.next.synced || '—' }}</span>
                    <div class="tiny dim">{{ c.next.key }} · {{ c.next.argoApp || '—' }}</div>
                  </td>
                  <td>
                    <span class="mono">{{ c.main.target || '—' }}</span>
                    <span class="dim"> / </span>
                    <span class="mono">{{ c.main.synced || '—' }}</span>
                    <div class="tiny dim">{{ c.main.key }} · {{ c.main.argoApp || '—' }}</div>
                  </td>
                  <td class="tiny">
                    next: {{ c.next.syncStatus || '—' }} / {{ c.next.healthStatus || '—' }}<br />
                    main: {{ c.main.syncStatus || '—' }} / {{ c.main.healthStatus || '—' }}<br />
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
