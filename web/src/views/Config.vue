<script setup>
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import StateBlock from '../components/StateBlock.vue';
import { api } from '../lib/api';
import { useEsc } from '../lib/useEsc';
import { toast } from '../lib/store';
import { byKey, pageOf } from '../domains';
import { PAGES } from '../data/mock';

// 配置管理页（PRD 05 #17 / M6）—— 三个子页：
//
//	branches   判定分支（US-601）   可读可写
//	playbooks  排查手册（US-602）   可读可写
//	dimensions 合并维度（US-603）   **只读**
//
// 与故障树页的分工：那边管"有哪些类别、它们怎么连"，这里管"每类怎么判定、
// RCA 该看哪些手册、按什么维度合并"。分开放是因为三块配置的修改频率、
// 影响面、权限都不同，混在一个画布页里会让人以为它们是一件事。

const route = useRoute();
const domain = byKey('config');
const page = computed(() => pageOf(domain, route.params.page));
const tab = computed(() => page.value.k);

const loading = ref(false);
const err = ref('');

// ---------- 判定分支（US-601） ----------
const branches = ref([]);
const classes = ref([]);
const busy = ref(false);

// 条件编辑器：分片成"结构化行"而不是让用户直接写 JSON。
//
// 为什么不直接给个 JSON 文本框：条件里有四种形态（rule / any / patterns /
// metric+阈值），填错一个字段名的表现是"保存成功、分支永远不命中"。
// 结构化输入让类型错误变成不可能（下拉里没有的选项填不进去），
// 而真正的语义错误（比如 metric 没填阈值）后端会拒掉并说明原因。
const condKind = ['rule', 'any', 'patterns', 'metric'];
const judgeOps = [
  { v: 'lt', n: '小于（<）' },
  { v: 'gt', n: '大于（>）' },
];

const editing = ref(null); // 正在编辑的分支（null = 未开弹窗）

function blankBranch() {
  return {
    id: '',
    fault_class: '',
    position: 0,
    enabled: true,
    runbook: '',
    // UI 态的字段（提交前组成 conditions JSON）
    kind: 'patterns',
    rulesText: '',      // rule: 单个规则名；any: 逗号分隔；patterns: 逗号分隔 glob
    metric: '',
    op: 'lt',
    threshold: 0,
    unlessText: '',
    isNew: true,
  };
}

// toUI 把库里的分支条件摊平成编辑态。
//
// 只支持**单条件**分支的往返（all 里恰好一个条件）：多条件分支（all 里两个以上）
// 打开编辑时会被标成"复杂条件、请用 SQL"，而不是硬摊平 —— 摊平会丢条件，
// 而丢了条件的"保存"会把一条正确配置改坏，这比不让编辑严重得多。
function toUI(b) {
  const ui = {
    id: b.id,
    fault_class: b.fault_class,
    position: b.position,
    enabled: b.enabled,
    runbook: b.runbook,
    unlessText: '',
    kind: 'patterns',
    rulesText: '',
    metric: '',
    op: 'lt',
    threshold: 0,
    isNew: false,
    complex: false,
  };
  let cond = null;
  try {
    cond = JSON.parse(b.conditions || '{}');
  } catch {
    ui.complex = true;
    return ui;
  }
  const all = cond.all || [];
  if (all.length !== 1) {
    ui.complex = true;
    return ui;
  }
  const c = all[0];
  if (c.rule) {
    ui.kind = 'rule';
    ui.rulesText = c.rule;
  } else if (c.any) {
    ui.kind = 'any';
    ui.rulesText = (c.any || []).join(', ');
  } else if (c.patterns) {
    ui.kind = 'patterns';
    ui.rulesText = (c.patterns || []).join(', ');
  } else if (c.metric) {
    ui.kind = 'metric';
    ui.metric = c.metric;
    ui.op = c.lt != null ? 'lt' : 'gt';
    ui.threshold = c.lt != null ? c.lt : c.gt;
  }
  ui.unlessText = (cond.unless || []).join(', ');
  return ui;
}

// fromUI 把编辑态组装成 conditions JSON（后端仍会复校一遍）。
function fromUI(ui) {
  const split = (s) => String(s || '').split(',').map((x) => x.trim()).filter(Boolean);
  let cond;
  if (ui.kind === 'rule') {
    cond = { rule: String(ui.rulesText || '').trim() };
  } else if (ui.kind === 'any') {
    cond = { any: split(ui.rulesText) };
  } else if (ui.kind === 'metric') {
    const expr = String(ui.metric || '').trim();
    if (!expr) return { error: '指标表达式必填，例如 pg_up' };
    // 阈值用 Number 而不是 parseInt：0.5 这类阈值 parseInt 会变成 0，
    // 而 0 是个"恒成立"的阈值 —— 静默失效的经典形态。
    const v = Number(ui.threshold);
    if (!Number.isFinite(v)) return { error: '阈值必须是数字' };
    cond = { metric: expr };
    cond[ui.op] = v;
  } else {
    cond = { patterns: split(ui.rulesText) };
  }
  if (!cond.rule && !cond.any && !cond.patterns && !cond.metric) {
    return { error: '至少填一个条件' };
  }
  const out = { all: [cond] };
  const unless = split(ui.unlessText);
  if (unless.length) out.unless = unless;
  return { conditions: out };
}

async function load() {
  loading.value = true;
  err.value = '';
  try {
    if (tab.value === 'branches') {
      const d = await api.configBranches();
      branches.value = d.branches || [];
      classes.value = d.classes || [];
    } else if (tab.value === 'playbooks') {
      const d = await api.configPlaybooks();
      playbooks.value = d.playbooks || [];
      components.value = d.components || [];
    } else if (tab.value === 'dimensions') {
      dims.value = await api.configDimensions();
    }
  } catch (e) {
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}

function openBranch(b) {
  editing.value = b ? toUI(b) : blankBranch();
}

async function saveBranch() {
  const ui = editing.value;
  if (!ui) return;
  const id = String(ui.id || '').trim();
  if (!id) return toast('分支 id 必填', 'bad');
  if (!ui.fault_class) return toast('必须选择所属类别', 'bad');
  const built = fromUI(ui);
  if (built.error) return toast(built.error, 'bad');
  busy.value = true;
  try {
    await api.saveConfigBranch(id, {
      id,
      fault_class: ui.fault_class,
      conditions: built.conditions,
      runbook: ui.runbook || '',
      position: Number(ui.position) || 0,
      enabled: ui.enabled !== false,
    });
    toast('已保存');
    editing.value = null;
    await load();
  } catch (e) {
    toast(e.message || '保存失败', 'bad');
  } finally {
    busy.value = false;
  }
}

async function delBranch(b) {
  if (!confirm(`删除分支「${b.id}」？这一类的判定会少一条依据。`)) return;
  try {
    await api.deleteConfigBranch(b.id);
    toast('已删除');
    await load();
  } catch (e) {
    toast(e.message || '删除失败', 'bad');
  }
}

// 条件的人话描述（列表里显示，避免为了看懂一条分支还要打开弹窗）。
function condText(b) {
  let cond;
  try {
    cond = JSON.parse(b.conditions || '{}');
  } catch {
    return '（条件解析失败）';
  }
  const parts = (cond.all || []).map((c) => {
    if (c.rule) return `规则 = ${c.rule}`;
    if (c.any) return `命中任一：${(c.any || []).join(' / ')}`;
    if (c.patterns) return `匹配：${(c.patterns || []).join(' / ')}`;
    if (c.metric) {
      const op = c.lt != null ? `< ${c.lt}` : `> ${c.gt}`;
      return `${c.metric} ${op}`;
    }
    return '（空条件）';
  });
  const un = (cond.unless || []).length ? `，除非命中 ${cond.unless.join(' / ')}` : '';
  return (parts.join(' 且 ') || '（无条件）') + un;
}

function className(id) {
  return classes.value.find((c) => c.id === id)?.name || id;
}

// ---------- 排查手册（US-602） ----------
const playbooks = ref([]);
const components = ref([]); // 后端下发的"依赖补齐支持的组件"，页面不写死
const pbEdit = ref(null);

function blankPlaybook() {
  return { name: '', match_pattern: '', body: '', priority: 100, enabled: true, depends_on: '', isNew: true };
}

function openPlaybook(p) {
  pbEdit.value = p
    ? { ...p, isNew: false }
    : blankPlaybook();
}

async function savePlaybook() {
  const p = pbEdit.value;
  if (!p) return;
  if (!String(p.name || '').trim()) return toast('手册名必填', 'bad');
  if (!String(p.body || '').trim()) return toast('正文不能为空（想停用请关掉「启用」）', 'bad');
  busy.value = true;
  try {
    await api.saveConfigPlaybook({
      name: p.name,
      match_pattern: p.match_pattern || '',
      body: p.body,
      priority: Number(p.priority) || 0,
      enabled: p.enabled !== false,
      depends_on: p.depends_on || '',
    });
    toast('已保存');
    pbEdit.value = null;
    await load();
  } catch (e) {
    toast(e.message || '保存失败', 'bad');
  } finally {
    busy.value = false;
  }
}

async function delPlaybook(p) {
  if (!confirm(`删除手册「${p.name}」？RCA 将不再带上它。`)) return;
  try {
    await api.deleteConfigPlaybook(p.name);
    toast('已删除');
    await load();
  } catch (e) {
    toast(e.message || '删除失败', 'bad');
  }
}

// ---------- 合并维度（US-603，只读） ----------
const dims = ref(null);

// ---------- 生命周期 ----------
// watch 而不是 onMounted：切子页只改 route.params.page，组件不重挂载。
watch(tab, load);
onMounted(load);

useEsc(
  () => !!editing.value || !!pbEdit.value,
  () => { editing.value = null; pbEdit.value = null; },
);
</script>

<template>
  <div class="page">
    <PageHead title="配置管理" sub="判定分支 / 排查手册 / 合并维度 —— 原本只能写 SQL 的三块配置" />

    <SubNav site="config" :pages="PAGES.config" :current="tab" />

    <div v-if="err" class="card mb-3">
      <StateBlock kind="error" title="配置加载失败" :desc="err">
        <button class="btn ghost sm" @click="load">重试</button>
      </StateBlock>
    </div>

    <!-- ============ 判定分支（US-601） ============ -->
    <template v-if="tab === 'branches'">
      <div class="card">
        <div class="sec">
          <h2>判定分支</h2>
          <span class="tiny">
            一个类别可有多条分支，按优先级（position 小的在前）依次试；
            <b>第一个命中且指标校验通过</b>的决定这一单属于哪一类。
          </span>
        </div>
        <p class="tiny hint">
          分支存的是「与门」条件：<code>all</code> 里的条件要全部成立，<code>unless</code> 命中即排除该分支。
          指标条件查不到时<b>不算条件不满足</b>（记「未校验」并跳过这条分支，而不是落选）——
          这是有意的：查不到指标时把类别判成别的，比不判更糟。
        </p>
        <StateBlock v-if="loading" kind="loading" variant="card" :rows="3" />
        <table v-else>
          <thead>
            <tr>
              <th style="width:120px">分支 id</th>
              <th style="width:120px">类别</th>
              <th>条件</th>
              <th style="width:70px">优先级</th>
              <th style="width:80px">启用</th>
              <th style="width:130px"></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="b in branches" :key="b.id">
              <td class="mono">{{ b.id }}</td>
              <td>{{ className(b.fault_class) }}</td>
              <td class="tiny">{{ condText(b) }}</td>
              <td>{{ b.position }}</td>
              <td>
                <span :class="['pill', b.enabled ? 'ok' : 'off']">{{ b.enabled ? '启用' : '停用' }}</span>
              </td>
              <td class="ta-r">
                <button class="btn ghost sm" @click="openBranch(b)">编辑</button>
                <button class="btn ghost sm" @click="delBranch(b)">删除</button>
              </td>
            </tr>
            <tr v-if="!branches.length">
              <td colspan="6" class="tiny">还没有分支配置。没有分支时按规则映射分诊，不会错判 —— 只是类别不会随证据细化。</td>
            </tr>
          </tbody>
        </table>
        <div class="row-end">
          <button class="btn sm" @click="openBranch(null)">＋ 新建分支</button>
        </div>
      </div>
    </template>

    <!-- ============ 排查手册（US-602） ============ -->
    <template v-else-if="tab === 'playbooks'">
      <div class="card">
        <div class="sec">
          <h2>排查手册</h2>
          <span class="tiny">
            RCA 按告警规则名做<b>正则</b>匹配，最多带 2 条进 prompt。
            正文写「该看什么、常见误判」。
          </span>
        </div>
        <p class="tiny hint">
          <b>依赖补齐</b>：手册声明 <code>depends_on</code> 的组件，且探测到该组件异常时，
          把对应组件手册一并加载（最多 2 条）。目前支持的组件：<b>{{ components.join(' / ') || '（后端未下发）' }}</b> ——
          写别的名字存不进去，因为运行时会静默跳过它。
        </p>
        <StateBlock v-if="loading" kind="loading" variant="card" :rows="3" />
        <table v-else>
          <thead>
            <tr>
              <th style="width:180px">手册名</th>
              <th style="width:170px">匹配模式</th>
              <th style="width:110px">依赖组件</th>
              <th style="width:70px">优先级</th>
              <th style="width:80px">启用</th>
              <th style="width:130px"></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="p in playbooks" :key="p.id">
              <td>{{ p.name }}</td>
              <td class="mono tiny">{{ p.match_pattern || '（不自动匹配）' }}</td>
              <td class="mono tiny">{{ p.depends_on || '—' }}</td>
              <td>{{ p.priority }}</td>
              <td>
                <span :class="['pill', p.enabled ? 'ok' : 'off']">{{ p.enabled ? '启用' : '停用' }}</span>
              </td>
              <td class="ta-r">
                <button class="btn ghost sm" @click="openPlaybook(p)">编辑</button>
                <button class="btn ghost sm" @click="delPlaybook(p)">删除</button>
              </td>
            </tr>
            <tr v-if="!playbooks.length">
              <td colspan="6" class="tiny">还没有排查手册。没有手册时 RCA 照常跑，只是少一层领域知识的引导。</td>
            </tr>
          </tbody>
        </table>
        <div class="row-end">
          <button class="btn sm" @click="openPlaybook(null)">＋ 新建手册</button>
        </div>
      </div>
    </template>

    <!-- ============ 合并维度（US-603，只读） ============ -->
    <template v-else-if="tab === 'dimensions'">
      <div class="card">
        <div class="sec">
          <h2>合并维度回退链</h2>
          <span class="tiny">决定「两条告警算不算同一次故障」</span>
        </div>
        <StateBlock v-if="loading" kind="loading" variant="card" :rows="2" />
        <template v-else-if="dims">
          <div class="chain">
            <template v-for="(lv, i) in dims.chain" :key="lv">
              <span :class="['lv', { weak: lv === dims.weakest }]">
                <b class="mono">{{ lv }}</b>
                <em v-if="lv === dims.weakest">弱兜底 · 标低置信</em>
              </span>
              <span v-if="i < dims.chain.length - 1" class="arrow">→</span>
            </template>
          </div>
          <ul class="notes">
            <li v-for="lv in dims.chain" :key="lv">
              <b class="mono">{{ lv }}</b>：{{ (dims.notes || {})[lv] || '' }}
            </li>
          </ul>
          <p class="tiny hint">
            回退链从强到弱依次尝试，命中即用；<b>一个都没命中就不合并</b>（宁可多开一个实例，也不把不相干的事并成一次）。
            靠 <b class="mono">{{ dims.weakest }}</b> 兜底合并的实例会被标「低置信」。
          </p>
          <p v-if="dims.editable === false" class="tiny hint readonly">
            <b>只读</b>：{{ dims.editable_note }}
          </p>
        </template>
      </div>
    </template>

    <!-- ============ 分支编辑弹窗 ============ -->
    <div v-if="editing" class="modal-bg" @click.self="editing = null">
      <div class="modal wide">
        <h3>{{ editing.isNew ? '新建判定分支' : '编辑判定分支' }}</h3>

        <div v-if="editing.complex" class="warn">
          这条分支的条件是<b>多条与门</b>（all 里不止一个条件），这里不提供图形编辑 ——
          摊平会丢条件，而"保存"会把一条正确配置改坏。请用 SQL 维护它。
        </div>

        <template v-else>
          <div class="grid2">
            <div class="fld">
              <label>分支 id</label>
              <input v-model="editing.id" class="mono" :disabled="!editing.isNew" placeholder="pg-slow" />
              <span class="tiny">唯一标识，建成后不可改（改 id 等于删旧建新）</span>
            </div>
            <div class="fld">
              <label>所属类别</label>
              <select v-model="editing.fault_class" class="sel">
                <option value="" disabled>选择类别</option>
                <option v-for="c in classes" :key="c.id" :value="c.id">{{ c.name }}（{{ c.id }}）</option>
              </select>
            </div>
          </div>

          <div class="grid2">
            <div class="fld">
              <label>条件类型</label>
              <select v-model="editing.kind" class="sel">
                <option value="patterns">glob 模式（推荐，可写 Redis*）</option>
                <option value="rule">精确规则名</option>
                <option value="any">命中任一规则</option>
                <option value="metric">指标阈值</option>
              </select>
            </div>
            <div class="fld">
              <label>优先级 position</label>
              <input v-model.number="editing.position" type="number" />
              <span class="tiny">小的先试</span>
            </div>
          </div>

          <div v-if="editing.kind !== 'metric'" class="fld">
            <label>{{ editing.kind === 'rule' ? '规则名' : '规则名 / 模式（逗号分隔）' }}</label>
            <input v-model="editing.rulesText" class="mono"
                   :placeholder="editing.kind === 'rule' ? 'PG 连接数超阈值' : 'Redis*, PG*'" />
          </div>
          <div v-else class="grid3">
            <div class="fld">
              <label>指标表达式</label>
              <input v-model="editing.metric" class="mono" placeholder="pg_up" />
            </div>
            <div class="fld">
              <label>判定</label>
              <select v-model="editing.op" class="sel">
                <option v-for="o in judgeOps" :key="o.v" :value="o.v">{{ o.n }}</option>
              </select>
            </div>
            <div class="fld">
              <label>阈值</label>
              <input v-model.number="editing.threshold" type="number" step="any" />
            </div>
          </div>

          <div class="fld">
            <label>禁止门 unless（逗号分隔，命中即排除本分支）</label>
            <input v-model="editing.unlessText" class="mono" placeholder="计划内变更*" />
            <span class="tiny">支持 glob。留空 = 不禁任何规则</span>
          </div>

          <div class="fld">
            <label>runbook（命中这条分支时给的值班提示）</label>
            <textarea v-model="editing.runbook" rows="2" placeholder="先看连接数，再看慢查询" />
          </div>

          <label class="chk">
            <input type="checkbox" v-model="editing.enabled" />
            <span>启用（停用的分支不参与求值，但保留在列表里可随时开回来）</span>
          </label>
        </template>

        <div class="mf">
          <button class="btn ghost sm" @click="editing = null">取消</button>
          <button class="btn sm" :disabled="busy || editing.complex" @click="saveBranch">保存</button>
        </div>
      </div>
    </div>

    <!-- ============ 手册编辑弹窗 ============ -->
    <div v-if="pbEdit" class="modal-bg" @click.self="pbEdit = null">
      <div class="modal wide">
        <h3>{{ pbEdit.isNew ? '新建排查手册' : '编辑排查手册' }}</h3>
        <div class="grid2">
          <div class="fld">
            <label>手册名</label>
            <input v-model="pbEdit.name" :disabled="!pbEdit.isNew" placeholder="Redis 集群失联" />
            <span class="tiny">唯一标识。改名会新建一条，旧的留着 —— 所以建后不可改</span>
          </div>
          <div class="fld">
            <label>优先级</label>
            <input v-model.number="pbEdit.priority" type="number" />
            <span class="tiny">数值大的优先，命中多条时取前 2</span>
          </div>
        </div>
        <div class="fld">
          <label>匹配模式（对告警规则名做正则匹配）</label>
          <input v-model="pbEdit.match_pattern" class="mono" placeholder="Redis|redis" />
          <span class="tiny">留空 = 不自动匹配，只靠别的册子 depends_on 引进</span>
        </div>
        <div class="fld">
          <label>依赖组件（逗号分隔，可留空）</label>
          <input v-model="pbEdit.depends_on" class="mono" :placeholder="components.join(',')" />
          <span class="tiny">只支持：{{ components.join(' / ') }}。写别的会被拒 —— 因为它运行时会被静默跳过</span>
        </div>
        <div class="fld">
          <label>正文</label>
          <textarea v-model="pbEdit.body" rows="10" placeholder="该看什么、常见误判（空正文会被拒）" />
        </div>
        <label class="chk">
          <input type="checkbox" v-model="pbEdit.enabled" />
          <span>启用</span>
        </label>
        <div class="mf">
          <button class="btn ghost sm" @click="pbEdit = null">取消</button>
          <button class="btn sm" :disabled="busy" @click="savePlaybook">保存</button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.hint { margin: -6px 0 12px; line-height: 1.65; }
.hint code { font-size: 11.5px; padding: 1px 4px; border-radius: 3px; background: var(--surface-2); }
.hint.readonly { color: var(--text-3); }
.row-end { display: flex; justify-content: flex-end; margin-top: 10px; }
.pill { display: inline-block; padding: 1px 7px; border-radius: 10px; font-size: 11px; }
.pill.ok { background: var(--ok-bg, var(--surface-2)); color: var(--ok, var(--text)); }
.pill.off { background: var(--surface-2); color: var(--text-3); }
.warn {
  margin-bottom: 12px; padding: 10px 12px; border-radius: var(--r-md);
  border: 1px solid var(--warn); color: var(--text); font-size: 12.5px; line-height: 1.6;
}
.modal.wide { width: min(680px, 92vw); }
.grid2 { display: grid; grid-template-columns: 1fr 1fr; gap: 12px; }
.grid3 { display: grid; grid-template-columns: 2fr 1fr 1fr; gap: 12px; }
.fld { margin-bottom: 12px; }
.fld label { display: block; font-size: 12px; color: var(--text-3); margin-bottom: 4px; }
.fld input, .fld textarea, .fld select { width: 100%; }
.fld .tiny { display: block; margin-top: 4px; line-height: 1.5; }
.chk { display: flex; align-items: center; gap: 6px; font-size: 12.5px; cursor: pointer; margin-bottom: 12px; }
.chk input { width: auto; }
.chain { display: flex; align-items: center; flex-wrap: wrap; gap: 8px; margin: 6px 0 14px; }
.chain .lv {
  display: flex; flex-direction: column; gap: 1px;
  padding: 7px 14px; border-radius: var(--r-md);
  border: 1px solid var(--border-2); background: var(--surface-2);
}
.chain .lv.weak { border-color: var(--warn); }
.chain .lv em { font-style: normal; font-size: 10.5px; color: var(--text-3); }
.chain .arrow { color: var(--text-3); }
.notes { margin: 0 0 12px; padding-left: 18px; font-size: 12.5px; line-height: 1.9; color: var(--text-2); }
</style>
