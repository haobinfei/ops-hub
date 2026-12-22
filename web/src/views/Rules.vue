<script setup>
import { computed, nextTick, onMounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import StateBlock from '../components/StateBlock.vue';
import { api } from '../lib/api';
import { toast } from '../lib/store';
import { useEsc } from '../lib/useEsc';
import { byKey, pageOf } from '../domains';

// 规则中心（ADR 0003）：规则 / 因果全图 / 覆盖缺口 / 版本历史。
// 单一真相源 = alert_rule_state.active_version → alert_rule_releases.payload。

const route = useRoute();
const router = useRouter();
const domain = byKey('rules');
const page = computed(() => pageOf(domain, route.params.page));
const tab = computed(() => page.value.k);

// ---------- 规则列表 ----------
const loading = ref(false);
const err = ref('');
const version = ref(0);
const items = ref([]);
const allEdges = ref([]);
const teams = ref([]);
const filters = ref({ team: '', notify: '', datasource: '', has_downstream: '' });

const byId = computed(() => Object.fromEntries(items.value.map((r) => [r.id, r])));
const grouped = computed(() => {
  const out = {};
  for (const r of items.value) {
    if (filters.value.team && r.team !== filters.value.team) continue;
    if (filters.value.notify && r.notify !== filters.value.notify) continue;
    if (filters.value.datasource && r.datasource !== filters.value.datasource) continue;
    if (filters.value.has_downstream) {
      const has = allEdges.value.some((e) => e.kind === 'causes' && e.from_rule === r.id);
      if ((filters.value.has_downstream === 'yes') !== has) continue;
    }
    (out[r.team] ||= []).push(r);
  }
  return out;
});
const groupNames = computed(() => Object.keys(grouped.value).sort());
const draftCount = computed(() => items.value.filter((r) => r.draft).length);

async function loadList() {
  loading.value = true;
  err.value = '';
  try {
    const d = await api.rules();
    version.value = d.version || 0;
    items.value = d.rules || [];
    allEdges.value = d.edges || [];
    teams.value = d.teams || [];
  } catch (e) {
    err.value = e.message || '加载规则失败';
  } finally {
    loading.value = false;
  }
}

// ---------- 详情 / 编辑 ----------
const selectedId = ref(null);
const detail = ref(null);
const form = ref(null);
const edges = ref([]);
const labelsText = ref('{}');
const baseRev = ref(0);
const busy = ref(false);
const tryResult = ref(null);
const tryLoading = ref(false);
const activeRule = ref(null);
const savedBanner = ref('');
const publishWarnings = ref([]);

const editable = computed(() => {
  const d = detail.value;
  if (!d || !d.can_edit) return false;
  return !d.lock || d.lock.mine;
});
const lockByOther = computed(() => {
  const l = detail.value?.lock;
  return l && !l.mine ? l : null;
});
const draftInfo = computed(() => detail.value?.draft || null);

function normRule(r) {
  return {
    id: r.id || '',
    name: r.name || '',
    expr: r.expr || '',
    for_seconds: Number(r.for_seconds || 0),
    recover_seconds: Number(r.recover_seconds || 300),
    severity: r.severity || 'S3',
    team: r.team || '',
    cluster: r.cluster || '',
    datasource: r.datasource || 'vm',
    enabled: r.enabled !== false,
    notify: r.notify || 'ticket',
    scope: r.scope || '',
    signal: r.signal || '',
  };
}

function normEdge(e) {
  return {
    from_rule: e.from_rule || selectedId.value || '',
    to_rule: e.to_rule || '',
    kind: e.kind || 'causes',
    scope: e.scope || 'same_cluster',
    equal: e.equal || '',
    note: e.note || '',
  };
}

function fillForm(d) {
  const src = d.draft ? d.draft.rule : d.rule;
  form.value = normRule(src);
  const es = d.draft ? d.draft.edges : d.out_edges;
  edges.value = (es || []).map(normEdge);
  labelsText.value = JSON.stringify(src.labels || {}, null, 2);
  baseRev.value = d.draft ? d.draft.rev : 0;
  activeRule.value = d.rule;
  tryResult.value = null;
}

async function openRule(id, { checkout = true } = {}) {
  if (busy.value) return;
  busy.value = true;
  selectedId.value = id;
  savedBanner.value = '';
  try {
    if (checkout) {
      try {
        await api.ruleCheckout(id);
      } catch (e) {
        // 403（无写权限）或 409（被他人检出）都允许只读打开
        if (e.status !== 403 && e.status !== 409) throw e;
      }
    }
    const d = await api.ruleDetail(id);
    detail.value = d;
    fillForm(d);
    if (d.lock && d.lock.takeover) {
      const t = d.lock.takeover;
      toast(`已接管：${t.holder_name || t.holder_email} 的未保存修改未写入（草稿保留）`);
    }
  } catch (e) {
    toast(e.message || '打开规则失败', 'bad');
  } finally {
    busy.value = false;
  }
}

async function checkoutAgain() {
  busy.value = true;
  try {
    await api.ruleCheckout(selectedId.value);
    const d = await api.ruleDetail(selectedId.value);
    detail.value = d;
    fillForm(d);
  } catch (e) {
    toast(e.message || '检出失败', 'bad');
    await openRule(selectedId.value, { checkout: false });
  } finally {
    busy.value = false;
  }
}

function closeEditor() {
  selectedId.value = null;
  detail.value = null;
  form.value = null;
  edges.value = [];
  tryResult.value = null;
}

function addEdge() {
  edges.value.push(normEdge({ from_rule: selectedId.value, kind: 'causes', scope: 'same_cluster' }));
}
function removeEdge(i) {
  edges.value.splice(i, 1);
}

function sortedStr(v) {
  if (Array.isArray(v)) return '[' + v.map(sortedStr).join(',') + ']';
  if (v && typeof v === 'object') {
    return '{' + Object.keys(v).sort().map((k) => JSON.stringify(k) + ':' + sortedStr(v[k])).join(',') + '}';
  }
  return JSON.stringify(v);
}

async function saveDraft() {
  if (!form.value) return;
  let labels;
  try {
    labels = JSON.parse(labelsText.value || '{}');
    if (!labels || typeof labels !== 'object' || Array.isArray(labels)) throw new Error('必须是对象');
  } catch (e) {
    return toast('labels 必须是合法 JSON 对象：' + e.message, 'bad');
  }
  const oldLabels = activeRule.value?.labels || {};
  if (sortedStr(labels) !== sortedStr(oldLabels)) {
    if (!confirm('labels 修改会改变告警指纹（身份将变，会产生新工单）。确认保存？')) return;
  }
  for (const e of edges.value) {
    if (!e.to_rule) return toast('出边必须选择下游规则', 'bad');
    if (e.to_rule === selectedId.value) return toast('边不能指向自己', 'bad');
    if (e.kind === 'suppresses' && !String(e.equal || '').trim()) {
      return toast('抑制边必须填等值维度（空 equal 不抑制）', 'bad');
    }
  }
  busy.value = true;
  try {
    const payload = {
      base_rev: baseRev.value,
      rule: {
        ...form.value,
        id: selectedId.value,
        for_seconds: Number(form.value.for_seconds) || 0,
        recover_seconds: Number(form.value.recover_seconds) || 0,
        labels,
        annotations: activeRule.value?.annotations || {},
        cluster: form.value.cluster || '',
      },
      edges: edges.value
        .filter((e) => e.to_rule)
        .map((e) => ({
          from_rule: selectedId.value,
          to_rule: e.to_rule,
          kind: e.kind,
          scope: e.scope,
          equal: e.equal || '',
          note: e.note || '',
        })),
      deleted: false,
    };
    const res = await api.saveRuleDraft(selectedId.value, payload);
    savedBanner.value = `草稿已保存 rev=${res.draft.rev}，检出锁已释放`;
    toast(savedBanner.value);
    await loadList();
    const d = await api.ruleDetail(selectedId.value);
    detail.value = d;
    fillForm(d);
  } catch (e) {
    toast(e.message || '保存草稿失败', 'bad');
    if (e.status === 409) await openRule(selectedId.value, { checkout: false });
  } finally {
    busy.value = false;
  }
}

async function releaseCheckout() {
  if (!selectedId.value) return;
  try {
    await api.ruleRelease(selectedId.value);
    toast('已放弃检出（草稿保留）');
    await openRule(selectedId.value, { checkout: false });
  } catch (e) {
    toast(e.message || '放弃检出失败', 'bad');
  }
}

async function discardDraft() {
  if (!selectedId.value) return;
  if (!confirm('丢弃草稿会清掉已保存的草稿内容（写审计）。确认丢弃？')) return;
  try {
    await api.discardRuleDraft(selectedId.value);
    toast('草稿已丢弃');
    await loadList();
    await openRule(selectedId.value, { checkout: false });
  } catch (e) {
    toast(e.message || '丢弃草稿失败', 'bad');
  }
}

async function tryRun() {
  if (!form.value?.expr?.trim()) return toast('先填检测表达式（expr）', 'bad');
  tryLoading.value = true;
  tryResult.value = null;
  try {
    tryResult.value = await api.tryRule({ expr: form.value.expr, datasource: form.value.datasource });
  } catch (e) {
    tryResult.value = { message: e.message || '试跑失败', series: [] };
  } finally {
    tryLoading.value = false;
  }
}

async function publishAll() {
  const locked = items.value.filter((r) => r.draft && r.lock && !r.lock.mine);
  if (locked.length) {
    const who = locked.map((r) => `${r.id}: ${r.lock.holder_name || r.lock.holder_email}`).join('；');
    if (!confirm(`以下规则正被他人编辑：${who}。发布后对方检出将看到新生效版。确认继续发布？`)) return;
  }
  const note = prompt(`发布 ${draftCount.value} 条规则草稿？填写发布说明（可选）`, '');
  if (note === null) return;
  try {
    const res = await api.publishRules(note);
    publishWarnings.value = res.warnings || [];
    if (!publishWarnings.value.length) toast(`已发布 v${res.version}`);
    await loadList();
    if (selectedId.value) await openRule(selectedId.value, { checkout: false });
  } catch (e) {
    toast(e.message || '发布失败', 'bad');
  }
}

// ---------- 因果全图 ----------
const graph = ref(null);
const graphLoading = ref(false);
const graphErr = ref('');

async function loadGraph() {
  graphLoading.value = true;
  graphErr.value = '';
  try {
    graph.value = await api.ruleGraph();
  } catch (e) {
    graphErr.value = e.message || '加载因果图失败';
  } finally {
    graphLoading.value = false;
  }
}

const graphLayout = computed(() => {
  const g = graph.value;
  if (!g) return { nodes: [], edges: [], height: 300 };
  const all = g.nodes || [];
  const usable = all.filter((n) => !n.isolated);
  const upstream = usable.filter((n) => n.depth === 0).sort((a, b) => a.id.localeCompare(b.id));
  const middle = usable.filter((n) => n.depth === 1).sort((a, b) => a.id.localeCompare(b.id));
  const downstream = usable.filter((n) => n.depth >= 2).sort((a, b) => a.id.localeCompare(b.id));
  const isolated = all.filter((n) => n.isolated).sort((a, b) => a.id.localeCompare(b.id));
  const cols = [[upstream, 40], [middle, 400], [downstream, 760]];
  const pos = {};
  let maxY = 240;
  for (const [list, x] of cols) {
    list.forEach((n, i) => {
      const y = 30 + i * 74;
      pos[n.id] = { x, y };
      maxY = Math.max(maxY, y + 90);
    });
  }
  const nodes = usable.filter((n) => pos[n.id]).map((n) => ({ ...n, ...pos[n.id] }));
  const edges = (g.edges || [])
    .filter((e) => e.kind !== 'implies' || true)
    .filter((e) => pos[e.from_rule] && pos[e.to_rule])
    .map((e) => {
      const a = pos[e.from_rule];
      const b = pos[e.to_rule];
      const x1 = a.x + 190, y1 = a.y + 24;
      const x2 = b.x, y2 = b.y + 24;
      const mx = (x1 + x2) / 2;
      return {
        ...e,
        d: `M ${x1} ${y1} C ${mx} ${y1}, ${mx} ${y2}, ${x2} ${y2}`,
        dash: e.kind === 'implies' ? '3 4' : e.kind === 'suppresses' ? '8 5' : '',
      };
    });
  return { nodes, edges, isolated, height: maxY, columns: [upstream, middle, downstream] };
});

function openFromGraph(id) {
  router.push('/rules/list');
  nextTick(() => openRule(id));
}

async function openFromGap(id) {
  await router.push('/rules/list');
  await nextTick();
  await loadList();
  await openRule(id);
}

// ---------- 覆盖缺口 ----------
const gaps = ref(null);
const gapsLoading = ref(false);
const gapsErr = ref('');
async function loadGaps() {
  gapsLoading.value = true;
  gapsErr.value = '';
  try {
    gaps.value = await api.ruleGaps();
  } catch (e) {
    gapsErr.value = e.message || '加载覆盖缺口失败';
  } finally {
    gapsLoading.value = false;
  }
}

function scrollGap(key) {
  const el = document.getElementById('gap-' + key);
  if (el) el.scrollIntoView({ behavior: 'smooth', block: 'start' });
}

// ---------- 版本历史 ----------
const history = ref({ active_version: 0, releases: [] });
const histLoading = ref(false);
const histErr = ref('');
const snapshot = ref(null);
async function loadHistory() {
  histLoading.value = true;
  histErr.value = '';
  try {
    history.value = await api.ruleVersions();
  } catch (e) {
    histErr.value = e.message || '加载版本历史失败';
  } finally {
    histLoading.value = false;
  }
}
async function viewVersion(v) {
  try {
    const d = await api.ruleVersion(v);
    snapshot.value = { version: v, snapshot: d.snapshot };
  } catch (e) {
    toast(e.message || '读取版本失败', 'bad');
  }
}
function exportVersion(v) {
  window.open(`/api/v1/rules/versions/${v}/export`, '_blank');
}
async function rollbackTo(v) {
  const note = prompt(`回滚到 v${v}？将前向生成新版本（不拨指针）。备注（可选）`, '');
  if (note === null) return;
  try {
    const res = await api.rollbackRules(v, note);
    publishWarnings.value = res.warnings || [];
    if (!publishWarnings.value.length) toast(`已生成回滚版本 v${res.version}`);
    await loadHistory();
  } catch (e) {
    toast(e.message || '回滚失败', 'bad');
  }
}

// ---------- 路由切换加载 ----------
async function loadTab() {
  if (tab.value === 'list') await loadList();
  else if (tab.value === 'graph') await loadGraph();
  else if (tab.value === 'gaps') await loadGaps();
  else if (tab.value === 'history') await loadHistory();
}

onMounted(loadTab);
watch(tab, () => { closeEditor(); loadTab(); });
useEsc(() => closeEditor(), () => !!selectedId.value);

const kindMeta = {
  causes: { n: '导致 (causes)', cls: 'k-causes' },
  suppresses: { n: '抑制 (suppresses)', cls: 'k-suppresses' },
  implies: { n: '同源等价 (implies)', cls: 'k-implies' },
};
const scopeOptions = [
  ['global', 'global（无附加条件）'],
  ['same_cluster', 'same_cluster（同集群）'],
  ['same_node', 'same_node（同节点 · 条件数据不可用）'],
  ['same_service', 'same_service（同服务）'],
  ['depends_on', 'depends_on（依赖关系）'],
];
const edgeTargets = computed(() => items.value.filter((r) => r.id !== selectedId.value));
const inEdges = computed(() => detail.value?.in_edges || []);
</script>

<template>
  <div class="page rc">
    <PageHead title="规则与收敛配置" :sub="`DB 为唯一真相源 · 生效版本 v${version || 0}${draftCount ? ` · ${draftCount} 条草稿待发布` : ''}`">
      <template #default>
        <span v-if="draftCount" class="draft-hint">{{ draftCount }} 条草稿待发布</span>
        <button class="btn sm primary" :disabled="!draftCount" @click="publishAll">发布草稿</button>
      </template>
    </PageHead>

    <SubNav site="rules" :pages="domain.pages" :current="tab" />

    <div v-if="publishWarnings.length" class="banner warn" data-testid="rename-warnings">
      <div style="display:flex;justify-content:space-between;gap:12px;align-items:flex-start">
        <div>
          <b>发布成功，但规则改名可能让排查手册失配（不阻断发布）：</b>
          <div v-for="(w, i) in publishWarnings" :key="i">{{ w }}</div>
        </div>
        <button class="btn ghost sm" @click="publishWarnings = []">关闭</button>
      </div>
    </div>

    <!-- ============ 规则列表 ============ -->
    <template v-if="tab === 'list'">
      <div class="card mb-3">
        <div class="filter-row">
          <select v-model="filters.team" class="sel">
            <option value="">全部团队</option>
            <option v-for="t in teams" :key="t" :value="t">{{ t }}</option>
          </select>
          <select v-model="filters.notify" class="sel">
            <option value="">全部档位</option>
            <option value="ticket">ticket（建单）</option>
            <option value="evidence">evidence（线索）</option>
          </select>
          <select v-model="filters.datasource" class="sel">
            <option value="">全部数据源</option>
            <option value="vm">vm</option>
            <option value="loki">loki</option>
          </select>
          <select v-model="filters.has_downstream" class="sel">
            <option value="">下游不限</option>
            <option value="yes">有 causes 下游</option>
            <option value="no">无 causes 出边</option>
          </select>
          <span class="tiny">共 {{ items.length }} 条 · 生效 v{{ version }}</span>
        </div>
      </div>

      <div v-if="err" class="card mb-3">
        <StateBlock kind="error" title="规则加载失败" :desc="err">
          <button class="btn ghost sm" @click="loadList">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="loading" class="card"><StateBlock kind="loading" :rows="6" /></div>
      <div v-else-if="!items.length" class="card">
        <StateBlock kind="empty" title="还没有生效规则" desc="先执行 cmd/ruleimport 从现有 YAML 导入 version 1。" />
      </div>
      <template v-else>
        <div v-if="!groupNames.length" class="card"><StateBlock kind="empty" title="没有符合筛选条件的规则" /></div>
        <div v-for="g in groupNames" :key="g" class="card mb-3">
          <div class="sec">
            <h2>{{ g }}</h2>
            <span class="tiny">{{ grouped[g].length }} 条</span>
          </div>
          <table>
            <thead>
              <tr>
                <th style="width:230px">规则</th>
                <th style="width:70px">级别</th>
                <th style="width:110px">收敛语义</th>
                <th style="width:100px">声明</th>
                <th>表达式</th>
                <th style="width:170px">状态</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="r in grouped[g]" :key="r.id" class="clickable" @click="openRule(r.id)">
                <td>
                  <div class="cell-main">{{ r.name }}</div>
                  <div class="cell-sub mono">{{ r.id }}</div>
                </td>
                <td><span class="sev" :class="r.severity.toLowerCase()">{{ r.severity }}</span></td>
                <td>
                  <span class="pill" :class="r.notify === 'evidence' ? 'warn' : 'ok'">{{ r.notify === 'evidence' ? '线索' : '建单' }}</span>
                </td>
                <td class="tiny">
                  <span :class="['chip', r.scope ? '' : 'miss']">{{ r.scope || 'scope 未声明' }}</span>
                  <span :class="['chip', r.signal ? '' : 'miss']">{{ r.signal || 'signal 未声明' }}</span>
                </td>
                <td class="mono expr-cell">{{ r.expr }}</td>
                <td>
                  <span v-if="r.enabled === false" class="pill off">停用</span>
                  <span v-if="r.draft" class="pill draft">草稿 rev={{ r.draft.rev }} · {{ r.draft.updated_by }}</span>
                  <span v-if="r.lock" class="pill locked">{{ r.lock.holder_name || r.lock.holder_email }} 编辑中 · {{ r.lock.remaining_seconds }}s</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>
    </template>

    <!-- ============ 因果全图（只读） ============ -->
    <template v-else-if="tab === 'graph'">
      <div v-if="graphErr" class="card mb-3">
        <StateBlock kind="error" title="因果图加载失败" :desc="graphErr">
          <button class="btn ghost sm" @click="loadGraph">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="graphLoading" class="card"><StateBlock kind="loading" :rows="5" /></div>
      <div v-else-if="graph" class="card">
        <div class="sec">
          <h2>规则级因果图（只读）</h2>
          <span class="sec-note">按 causes 深度分列（上游 → 中间 → 下游）· 只读；边在规则详情页「上游 / 下游」区编辑</span>
        </div>
        <div class="legend tiny">
          <span><i class="ln solid"></i> causes</span>
          <span><i class="ln dot"></i> implies（同源等价）</span>
          <span><i class="ln dash"></i> suppresses（抑制）</span>
        </div>
        <div class="graph-scroll">
          <div class="graph-canvas" :style="{ height: graphLayout.height + 'px' }">
            <svg :height="graphLayout.height" width="980" class="graph-svg">
              <defs>
                <marker id="rc-arrow" viewBox="0 0 10 10" refX="8" refY="5" markerWidth="7" markerHeight="7" orient="auto-start-reverse">
                  <path d="M 0 0 L 10 5 L 0 10 z" fill="var(--text-3)" />
                </marker>
              </defs>
              <path v-for="(e, i) in graphLayout.edges" :key="i" :d="e.d" fill="none"
                    stroke="var(--text-3)" stroke-width="1.6" :stroke-dasharray="e.dash" marker-end="url(#rc-arrow)" />
            </svg>
            <div class="col-head" style="left:40px">上游</div>
            <div class="col-head" style="left:400px">中间</div>
            <div class="col-head" style="left:760px">下游</div>
            <div v-for="n in graphLayout.nodes" :key="n.id" class="gnode"
                 :style="{ left: n.x + 'px', top: n.y + 'px' }" @click="openFromGraph(n.id)">
              <div class="gn-name">{{ n.name || n.id }}</div>
              <div class="gn-sub mono">{{ n.id }} · d{{ n.depth }}</div>
              <span v-if="n.notify === 'evidence'" class="gn-flag">线索</span>
            </div>
          </div>
        </div>
        <div v-if="graphLayout.isolated?.length" class="isolated">
          <div class="tiny">孤立节点（无 causes 出边/入边）</div>
          <div class="iso-list">
            <button v-for="n in graphLayout.isolated" :key="n.id" class="iso-chip" @click="openFromGraph(n.id)">
              {{ n.name || n.id }}
            </button>
          </div>
        </div>
      </div>
    </template>

    <!-- ============ 覆盖缺口 ============ -->
    <template v-else-if="tab === 'gaps'">
      <div v-if="gapsErr" class="card mb-3">
        <StateBlock kind="error" title="加载失败" :desc="gapsErr">
          <button class="btn ghost sm" @click="loadGaps">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="gapsLoading" class="card"><StateBlock kind="loading" :rows="4" /></div>
      <template v-else-if="gaps">
        <div class="gap-cards">
          <button class="gap-card" :class="{ 'is-zero': !gaps.counts.missing_scope }" @click="scrollGap('missing_scope')">
            <span class="gc-num">{{ gaps.counts.missing_scope || 0 }}</span>
            <span class="gc-text"><b>未声明 scope</b><em>作用对象</em></span>
            <span class="gc-state">{{ gaps.counts.missing_scope ? '待补' : '完整' }}</span>
          </button>
          <button class="gap-card" :class="{ 'is-zero': !gaps.counts.missing_signal }" @click="scrollGap('missing_signal')">
            <span class="gc-num">{{ gaps.counts.missing_signal || 0 }}</span>
            <span class="gc-text"><b>未声明 signal</b><em>信号形态</em></span>
            <span class="gc-state">{{ gaps.counts.missing_signal ? '待补' : '完整' }}</span>
          </button>
          <button class="gap-card" :class="{ 'is-zero': !gaps.counts.lead_no_next_stop }" @click="scrollGap('lead_no_next_stop')">
            <span class="gc-num">{{ gaps.counts.lead_no_next_stop || 0 }}</span>
            <span class="gc-text"><b>线索规则无下一站</b><em>causes 下游无 ticket</em></span>
            <span class="gc-state">{{ gaps.counts.lead_no_next_stop ? '待补' : '完整' }}</span>
          </button>
        </div>
        <p class="page-note">空值 = 未声明，不默认它「不会变坏」；发布不拦截，但会统计并列在下面。</p>
        <div v-for="sec in [
          { key: 'missing_scope', title: '未声明 scope（作用对象）', list: gaps.missing_scope },
          { key: 'missing_signal', title: '未声明 signal（信号形态）', list: gaps.missing_signal },
          { key: 'lead_no_next_stop', title: '线索规则没有可用的下一站（causes 下游无 ticket 候选）', list: gaps.lead_no_next_stop },
        ]" :key="sec.key" :id="'gap-' + sec.key" class="card mb-3 gap-sec" :class="{ 'is-empty': !sec.list.length }">
          <div class="gap-sec-head">
            <h2>{{ sec.title }}</h2>
            <span v-if="sec.list.length" class="pill warn">{{ sec.list.length }} 条</span>
            <span v-else class="pill ok">全部已声明</span>
          </div>
          <div v-if="sec.list.length" class="gap-list">
            <button v-for="r in sec.list" :key="r.id" class="gap-item" @click="openFromGap(r.id)">
              <span class="gi-name">
                <span>{{ r.name || r.id }}</span>
                <span class="mono gi-id">{{ r.id }}</span>
              </span>
              <span class="gi-meta">{{ r.team }}</span>
              <span class="gi-notify" :class="{ 'is-lead': r.notify === 'evidence' }">
                {{ r.notify === 'evidence' ? '线索' : '建单' }}
              </span>
              <span class="gi-arrow">→</span>
            </button>
          </div>
        </div>
      </template>
    </template>

    <!-- ============ 版本历史 ============ -->
    <template v-else-if="tab === 'history'">
      <div v-if="histErr" class="card mb-3">
        <StateBlock kind="error" title="版本历史加载失败" :desc="histErr">
          <button class="btn ghost sm" @click="loadHistory">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="histLoading" class="card"><StateBlock kind="loading" :rows="4" /></div>
      <div v-else class="card">
        <div class="sec">
          <h2>版本历史</h2>
          <span class="sec-note">当前生效 v{{ history.active_version }} · 回滚是前向的（生成新版本，active_version 只增不回拨）</span>
        </div>
        <table>
          <thead>
            <tr><th style="width:90px">版本</th><th style="width:170px">发布时间</th><th style="width:130px">发布人</th><th>说明</th><th style="width:100px">规则/边</th><th style="width:220px"></th></tr>
          </thead>
          <tbody>
            <tr v-for="r in history.releases" :key="r.version">
              <td class="mono">v{{ r.version }} <span v-if="r.version === history.active_version" class="pill ok">生效</span></td>
              <td class="tiny">{{ new Date(r.published_at).toLocaleString() }}</td>
              <td class="tiny">{{ r.published_by }}</td>
              <td class="tiny">{{ r.note || '—' }}</td>
              <td class="tiny">{{ r.rule_count }} / {{ r.edge_count }}</td>
              <td class="ta-r">
                <button class="btn ghost sm" @click="viewVersion(r.version)">查看快照</button>
                <button class="btn ghost sm" @click="exportVersion(r.version)">导出 YAML</button>
                <button class="btn ghost sm" @click="rollbackTo(r.version)">回滚</button>
              </td>
            </tr>
            <tr v-if="!history.releases.length"><td colspan="6" class="tiny">还没有发布记录</td></tr>
          </tbody>
        </table>
      </div>
    </template>

    <!-- ============ 规则详情/编辑抽屉 ============ -->
    <div v-if="detail && form" class="drawer-mask" @click.self="closeEditor">
      <aside class="drawer">
        <header class="dr-head">
          <div>
            <div class="mono dr-id">{{ detail.rule.id }} · 生效 v{{ detail.version }}</div>
            <h2>{{ detail.rule.name }}</h2>
          </div>
          <button class="btn ghost sm" @click="closeEditor">关闭</button>
        </header>

        <div v-if="savedBanner" class="banner ok">{{ savedBanner }}</div>
        <div v-if="lockByOther" class="banner warn">
          <b>{{ lockByOther.holder_name || lockByOther.holder_email }}</b> 正在编辑
          （{{ new Date(lockByOther.acquired_at).toLocaleTimeString() }} 起，还剩 {{ Math.ceil(lockByOther.remaining_seconds / 60) }} 分钟）
          · 当前只读，但能看到已保存的草稿
        </div>
        <div v-else-if="!detail.can_edit" class="banner warn">当前账号没有该规则所属团队（{{ detail.rule.team }}）的 alert:write，只读</div>
        <div v-else-if="detail.lock && detail.lock.mine" class="banner ok">已检出（每次保存草稿会立即释放锁）</div>
        <div v-else-if="draftInfo" class="banner draft">
          有共享草稿 rev={{ draftInfo.rev }} · 最后由 {{ draftInfo.updated_by }} 保存于 {{ new Date(draftInfo.updated_at).toLocaleString() }}
          <button v-if="detail.can_edit" class="btn sm" @click="checkoutAgain">检出继续编辑</button>
        </div>

        <div v-if="!editable && draftInfo" class="tiny hint">正在查看共享草稿（rev={{ draftInfo.rev }}）；以下内容不是生效版。</div>

        <!-- 检测语义 -->
        <section class="dr-sec">
          <h3>检测语义</h3>
          <div class="grid2">
            <div class="fld"><label>规则名称 name</label><input v-model="form.name" :disabled="!editable" /></div>
            <div class="fld"><label>级别 severity</label>
              <select v-model="form.severity" :disabled="!editable"><option>S1</option><option>S2</option><option>S3</option></select>
            </div>
            <div class="fld"><label>团队 team</label><input v-model="form.team" :disabled="!editable" /></div>
            <div class="fld"><label>数据源 datasource</label>
              <select v-model="form.datasource" :disabled="!editable"><option value="vm">vm</option><option value="loki">loki</option></select>
            </div>
            <div class="fld"><label>for（秒）</label><input type="number" min="0" v-model.number="form.for_seconds" :disabled="!editable" /></div>
            <div class="fld"><label>recover（秒，不可为 0）</label><input type="number" min="1" v-model.number="form.recover_seconds" :disabled="!editable" /></div>
            <div class="fld"><label>集群 cluster</label><input v-model="form.cluster" :disabled="!editable" /></div>
            <div class="fld"><label>启用 enabled</label><label class="chk"><input type="checkbox" v-model="form.enabled" :disabled="!editable" /> 启用评估</label></div>
          </div>
          <div class="fld"><label>表达式 expr</label>
            <textarea v-model="form.expr" rows="4" class="mono" :disabled="!editable"></textarea>
            <div class="try-row">
              <button class="btn sm" :disabled="tryLoading" @click="tryRun">{{ tryLoading ? '试跑中…' : '试跑' }}</button>
              <span class="tiny">用 expr 打真实数据源，返回命中的 series 与当前值</span>
            </div>
            <div v-if="tryResult" class="try-result">
              <div :class="['tiny', tryResult.count ? 'ok-txt' : 'warn-txt']">{{ tryResult.message }}</div>
              <table v-if="tryResult.series?.length" class="mini-table">
                <thead><tr><th>labels</th><th style="width:100px">value</th></tr></thead>
                <tbody>
                  <tr v-for="(s, i) in tryResult.series.slice(0, 20)" :key="i">
                    <td class="mono tiny">{{ Object.entries(s.labels || {}).map(([k,v]) => k+'='+v).join(' ') }}</td>
                    <td class="mono">{{ s.value }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>
          <div class="fld"><label>labels（JSON，修改会改变告警指纹）</label>
            <textarea v-model="labelsText" rows="3" class="mono" :disabled="!editable"></textarea>
          </div>
        </section>

        <!-- 收敛语义 -->
        <section class="dr-sec">
          <h3>收敛语义</h3>
          <div class="grid3">
            <div class="fld"><label>响应档位 notify（必填）</label>
              <select v-model="form.notify" :disabled="!editable">
                <option value="ticket">ticket（建单）</option>
                <option value="evidence">evidence（线索）</option>
              </select>
            </div>
            <div class="fld"><label>作用对象 scope（空=未声明）</label>
              <select v-model="form.scope" :disabled="!editable">
                <option value="">未声明</option><option value="entity">entity（实体级）</option><option value="object">object（对象级）</option>
              </select>
            </div>
            <div class="fld"><label>信号形态 signal（空=未声明）</label>
              <select v-model="form.signal" :disabled="!editable">
                <option value="">未声明</option><option value="threshold">threshold</option><option value="point">point</option><option value="availability">availability</option>
              </select>
            </div>
          </div>
        </section>

        <!-- 上游 / 下游 -->
        <section class="dr-sec">
          <h3>上游 / 下游（规则级因果边）</h3>
          <div class="tiny hint">出边可增删改；入边只读、可跳转。causes 有环、自环、抑制边缺等值维度都会在发布时被拒。</div>
          <div class="edge-title">出边（本规则 → 下游）</div>
          <div v-if="!edges.length" class="tiny muted">没有出边（这条规则不会主动归并下游）</div>
          <div v-for="(e, i) in edges" :key="i" class="edge-row">
            <select v-model="e.to_rule" :disabled="!editable" class="sel">
              <option value="">选择下游规则</option>
              <option v-for="t in edgeTargets" :key="t.id" :value="t.id">{{ t.name || t.id }}（{{ t.id }}）</option>
            </select>
            <select v-model="e.kind" :disabled="!editable" class="sel">
              <option value="causes">causes</option>
              <option value="suppresses">suppresses</option>
              <option value="implies">implies</option>
            </select>
            <select v-model="e.scope" :disabled="!editable" class="sel">
              <option v-for="[v, n] in scopeOptions" :key="v" :value="v">{{ n }}</option>
            </select>
            <input v-if="e.kind === 'suppresses'" v-model="e.equal" :disabled="!editable" class="eq" placeholder="等值维度（必填，如 node）" />
            <input v-model="e.note" :disabled="!editable" placeholder="依据 / 备注" />
            <button v-if="editable" class="btn ghost sm" @click="removeEdge(i)">删</button>
          </div>
          <button v-if="editable" class="btn ghost sm" @click="addEdge">＋ 添加出边</button>

          <div class="edge-title" style="margin-top:14px">入边（上游 → 本规则，只读）</div>
          <div v-if="!inEdges.length" class="tiny muted">没有入边</div>
          <div v-for="(e, i) in inEdges" :key="'in'+i" class="in-edge">
            <button class="linkbtn" @click="openRule(e.from_rule)">{{ byId[e.from_rule]?.name || e.from_rule }}</button>
            <span class="tiny mono">→ {{ kindMeta[e.kind]?.n || e.kind }} · {{ e.scope }}</span>
            <span v-if="e.equal" class="tiny">equal={{ e.equal }}</span>
          </div>
        </section>

        <footer class="dr-foot">
          <button v-if="editable" class="btn primary" :disabled="busy" @click="saveDraft">保存草稿（即释放检出锁）</button>
          <button v-if="detail.lock && detail.lock.mine" class="btn ghost" @click="releaseCheckout">放弃检出（保留草稿）</button>
          <button v-if="draftInfo && detail.can_edit" class="btn ghost danger" @click="discardDraft">丢弃草稿</button>
          <span class="tiny">保存/发布/回滚/试跑都会写审计。</span>
        </footer>
      </aside>
    </div>

    <!-- 版本快照弹窗 -->
    <div v-if="snapshot" class="drawer-mask" @click.self="snapshot = null">
      <div class="modal-card">
        <header class="dr-head">
          <h2>v{{ snapshot.version }} 全量快照</h2>
          <button class="btn ghost sm" @click="snapshot = null">关闭</button>
        </header>
        <div class="snap-body">
          <div class="tiny">规则 {{ snapshot.snapshot.rules.length }} 条 · 边 {{ snapshot.snapshot.edges.length }} 条</div>
          <table class="mini-table">
            <thead><tr><th>id</th><th>name</th><th>notify</th><th>scope/signal</th><th>团队</th></tr></thead>
            <tbody>
              <tr v-for="r in snapshot.snapshot.rules" :key="r.id">
                <td class="mono">{{ r.id }}</td><td>{{ r.name }}</td><td>{{ r.notify }}</td>
                <td class="tiny">{{ r.scope || '—' }} / {{ r.signal || '—' }}</td><td class="tiny">{{ r.team }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.mb-3 { margin-bottom: 12px; }
.tiny { font-size: 12px; color: var(--text-3); }
.muted { color: var(--text-3); }
.mono { font-family: var(--mono); }
.sec { display: flex; align-items: center; justify-content: space-between; gap: 12px; margin-bottom: 8px; flex-wrap: wrap; }
.sec h2 { font-size: 14px; margin: 0; }
.sec-note { font-size: 11.5px; color: var(--text-3); line-height: 1.55; max-width: 72%; text-align: right; }
@media (max-width: 760px) { .sec-note { max-width: 100%; text-align: left; } }
.cell-main { font-weight: 500; }
.cell-sub { font-size: 11px; color: var(--text-3); }
.clickable { cursor: pointer; }
.clickable:hover { background: var(--surface-2); }
.expr-cell { font-size: 11.5px; color: var(--text-2); max-width: 360px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.filter-row { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; }
.sel { border: 1px solid var(--border-2); border-radius: var(--r-md); padding: 5px 8px; background: var(--surface); color: var(--text); font-size: 12.5px; }
.pill { display: inline-block; padding: 1px 7px; border-radius: 10px; font-size: 11px; margin: 1px 2px; }
.pill.ok { background: var(--ok-soft, var(--surface-2)); color: var(--ok); }
.pill.warn { background: var(--warn-soft, var(--surface-2)); color: var(--warn); }
.pill.off { background: var(--surface-2); color: var(--text-3); }
.pill.draft { background: var(--brand-soft); color: var(--brand); }
.pill.locked { background: var(--danger-soft, var(--surface-2)); color: var(--danger); }
.sev { display: inline-block; padding: 0 6px; border-radius: 6px; font-size: 11px; font-weight: 600; }
.sev.s1 { background: var(--danger-soft); color: var(--danger); }
.sev.s2 { background: var(--warn-soft); color: var(--warn); }
.sev.s3 { background: var(--brand-soft); color: var(--brand); }
.chip { display: inline-block; font-size: 10.5px; padding: 1px 5px; margin: 1px 2px; border-radius: 5px; background: var(--surface-2); color: var(--text-2); }
.chip.miss { background: var(--warn-soft); color: var(--warn); }
.draft-hint { font-size: 12px; color: var(--brand); margin-right: 8px; }
.rc :deep(.btn.primary) { background: var(--brand); color: #fff; border-color: var(--brand); }
.ta-r { text-align: right; }
.hint { margin: 0 0 10px; font-size: 11.5px; line-height: 1.65; color: var(--text-3); }

/* graph */
.legend { display: flex; gap: 16px; margin-bottom: 8px; align-items: center; }
.legend span { display: inline-flex; align-items: center; gap: 5px; }
.ln { display: inline-block; width: 26px; height: 0; border-top: 2px solid var(--text-3); }
.ln.dot { border-top-style: dotted; }
.ln.dash { border-top-style: dashed; }
.graph-scroll { overflow: auto; border: 1px solid var(--border); border-radius: var(--r-md); background: var(--surface-2); }
.graph-canvas { position: relative; min-width: 980px; }
.graph-svg { position: absolute; inset: 0; pointer-events: none; }
.col-head { position: absolute; top: 6px; font-size: 11px; color: var(--text-3); letter-spacing: .08em; }
.gnode {
  position: absolute; width: 190px; padding: 7px 10px; border: 1px solid var(--border-2);
  border-radius: var(--r-md); background: var(--surface); cursor: pointer; box-shadow: 0 1px 2px rgba(0,0,0,.04);
}
.gnode:hover { border-color: var(--brand); }
.gn-name { font-size: 12.5px; font-weight: 500; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.gn-sub { font-size: 10.5px; color: var(--text-3); }
.gn-flag { position: absolute; right: 6px; top: 6px; font-size: 10px; color: var(--warn); background: var(--warn-soft); padding: 0 4px; border-radius: 4px; }
.isolated { margin-top: 12px; }
.iso-list { display: flex; flex-wrap: wrap; gap: 6px; margin-top: 6px; }
.iso-chip { border: 1px solid var(--border-2); background: var(--surface); border-radius: 14px; padding: 3px 10px; font-size: 12px; cursor: pointer; }
.iso-chip:hover { border-color: var(--brand); color: var(--brand); }

/* gaps */
.gap-cards { display: grid; grid-template-columns: repeat(3, minmax(0, 1fr)); gap: 10px; margin-bottom: 10px; }
.gap-card {
  display: flex; align-items: center; gap: 12px; min-width: 0; padding: 10px 14px;
  background: var(--surface); border: 1px solid var(--border); border-radius: var(--r-md);
  color: var(--text); text-align: left; cursor: pointer;
  transition: border-color var(--t-fast, .15s) ease, background var(--t-fast, .15s) ease;
}
.gap-card:hover { border-color: var(--brand); background: var(--brand-soft); }
.gc-num { flex: 0 0 auto; min-width: 26px; text-align: center; font-size: 22px; font-weight: 600; line-height: 1; color: var(--brand); font-variant-numeric: tabular-nums; }
.gap-card.is-zero .gc-num { color: var(--ok); }
.gc-text { display: flex; flex-direction: column; gap: 1px; min-width: 0; }
.gc-text b { font-size: 12.5px; font-weight: 500; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.gc-text em { font-style: normal; font-size: 11px; color: var(--text-3); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.gc-state { margin-left: auto; flex: 0 0 auto; font-size: 11px; color: var(--text-3); white-space: nowrap; }
.gap-card:not(.is-zero) .gc-state { color: var(--warn); }
.page-note {
  margin: 0 0 12px; padding: 8px 12px; border: 1px solid var(--border); border-radius: var(--r-md);
  background: var(--surface-2); color: var(--text-2); font-size: 12px; line-height: 1.65;
}
.gap-sec { overflow: hidden; }
.gap-sec-head { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; padding: 11px 16px; border-bottom: 1px solid var(--border); }
.gap-sec.is-empty .gap-sec-head { border-bottom: none; }
.gap-sec-head h2 { margin: 0; flex: 1; min-width: 0; font-size: 13px; font-weight: 600; line-height: 1.5; }
.gap-list { display: flex; flex-direction: column; gap: 6px; padding: 10px 12px 12px; }
.gap-item {
  display: grid; grid-template-columns: minmax(0, 1fr) auto 64px 14px; align-items: center; gap: 10px;
  width: 100%; padding: 8px 10px; border: 1px solid var(--border); border-radius: var(--r-sm);
  background: var(--surface); color: var(--text); text-align: left; cursor: pointer;
  transition: border-color var(--t-fast, .15s) ease, background var(--t-fast, .15s) ease;
}
.gap-item:hover { border-color: var(--brand); background: var(--brand-soft); }
.gi-name { display: flex; flex-direction: column; gap: 1px; min-width: 0; }
.gi-name > span:first-child { font-size: 12.5px; line-height: 1.45; white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.gi-id { font-size: 10.5px; color: var(--text-3); line-height: 1.3; }
.gi-meta { max-width: 150px; font-size: 11.5px; color: var(--text-3); white-space: nowrap; overflow: hidden; text-overflow: ellipsis; }
.gi-notify { text-align: center; padding: 1px 7px; border-radius: var(--r-pill); font-size: 11px; line-height: 18px; background: var(--surface-2); color: var(--text-2); }
.gi-notify.is-lead { background: var(--warn-soft); color: var(--warn); }
.gi-arrow { color: var(--text-3); font-size: 12px; text-align: right; }
@media (max-width: 760px) {
  .gap-cards { grid-template-columns: 1fr; }
  .gap-item { grid-template-columns: minmax(0, 1fr) auto; }
  .gi-meta, .gi-arrow { display: none; }
}

/* drawer */
.drawer-mask { position: fixed; inset: 0; background: rgba(17,24,39,.35); z-index: 80; display: flex; justify-content: flex-end; }
.drawer { width: min(760px, 96vw); height: 100%; background: var(--surface); box-shadow: -8px 0 24px rgba(0,0,0,.12); overflow-y: auto; padding: 16px 18px 24px; }
.dr-head { display: flex; justify-content: space-between; align-items: flex-start; gap: 12px; margin-bottom: 10px; }
.dr-head h2 { margin: 2px 0 0; font-size: 16px; }
.dr-id { font-size: 11px; color: var(--text-3); }
.banner { padding: 8px 10px; border-radius: var(--r-md); font-size: 12.5px; margin-bottom: 10px; border: 1px solid var(--border); background: var(--surface-2); }
.banner.ok { background: var(--ok-soft); border-color: var(--ok-border); color: var(--ok); }
.banner.warn { background: var(--warn-soft); border-color: var(--warn-border); color: var(--warn); }
.banner.draft { background: var(--brand-soft); border-color: var(--brand-border); color: var(--brand); display: flex; align-items: center; gap: 10px; flex-wrap: wrap; }
.dr-sec { border-top: 1px solid var(--border); padding: 12px 0; }
.dr-sec h3 { font-size: 13px; margin: 0 0 10px; }
.grid2 { display: grid; grid-template-columns: 1fr 1fr; gap: 10px; }
.grid3 { display: grid; grid-template-columns: 1fr 1fr 1fr; gap: 10px; }
.fld { margin-bottom: 10px; }
.fld label { display: block; font-size: 11.5px; color: var(--text-3); margin-bottom: 3px; }
.fld input, .fld textarea, .fld select { width: 100%; box-sizing: border-box; border: 1px solid var(--border-2); border-radius: var(--r-md); padding: 6px 8px; background: var(--surface); color: var(--text); font-size: 12.5px; }
.fld input:disabled, .fld textarea:disabled, .fld select:disabled { background: var(--surface-2); color: var(--text-2); }
.chk { display: flex; align-items: center; gap: 6px; font-size: 12.5px; color: var(--text); }
.chk input { width: auto; }
.try-row { display: flex; align-items: center; gap: 8px; margin-top: 6px; }
.try-result { margin-top: 8px; border: 1px dashed var(--border-2); border-radius: var(--r-md); padding: 8px; }
.ok-txt { color: var(--ok); }
.warn-txt { color: var(--warn); }
.mini-table { width: 100%; border-collapse: collapse; margin-top: 6px; }
.mini-table th, .mini-table td { text-align: left; padding: 4px 6px; border-bottom: 1px solid var(--border); }
.edge-title { font-size: 12px; font-weight: 600; margin: 8px 0 6px; }
.edge-row { display: grid; grid-template-columns: 1.4fr 1fr 1.3fr 1fr 1.1fr auto; gap: 6px; margin-bottom: 6px; align-items: center; }
.edge-row input, .edge-row select { border: 1px solid var(--border-2); border-radius: var(--r-md); padding: 5px 6px; font-size: 12px; min-width: 0; background: var(--surface); color: var(--text); }
.edge-row .eq { border-color: var(--warn-border); background: var(--warn-soft); }
.in-edge { display: flex; gap: 8px; align-items: center; padding: 4px 0; flex-wrap: wrap; }
.linkbtn { border: none; background: none; color: var(--brand); cursor: pointer; padding: 0; font-size: 12.5px; text-decoration: underline; }
.dr-foot { display: flex; flex-wrap: wrap; align-items: center; gap: 8px; border-top: 1px solid var(--border); padding-top: 12px; }
.btn.danger { color: var(--danger); border-color: var(--danger-border); }
.modal-card { margin: auto; width: min(760px, 92vw); max-height: 86vh; overflow-y: auto; background: var(--surface); border-radius: var(--r-md); padding: 16px; }
.snap-body { margin-top: 8px; }
</style>
