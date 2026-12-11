<script setup>
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import StateBlock from '../components/StateBlock.vue';
import { api } from '../lib/api';
import { toast } from '../lib/store';
import { byKey, pageOf } from '../domains';
import { PAGES } from '../data/mock';

// 模型建议页（PRD 05 #18 / M7~M9，US-801~809）—— 两个子页：
//
//	suggestions  建议列表（含采纳方式与依据）  可采纳/驳回（按纪律）
//	eval         离线评估集（先回放后灰度）    可导出/标注
//
// 这一页的三条设计纪律（都是为了避免"看起来能用、实际不是那回事"）：
//
//	① **采纳方式由后端判并下发**，前端不自己算 —— 页面上少一个采纳按钮时，
//	   必须有 adoption_note 说清为什么（否则会被当成权限问题）。
//	② **一致率无样本时显示「暂无标记」而不是 0%**（US-702 定的口径）：
//	   0% 会被读成"模型全错"，而实际是"还没人处置过"。
//	③ **评估集的数只从列表接口取**（统计内联在同一响应里），
//	   不另开一个"取统计"的调用 —— 分开取会出现"列表刷新了、一致率还是旧的"。

const route = useRoute();
const domain = byKey('model');
const page = computed(() => pageOf(domain, route.params.page));
const tab = computed(() => page.value.k);

const loading = ref(false);
const err = ref('');
const busy = ref(false);

// ---------- 建议列表 ----------
const suggestions = ref([]);
const agreement = ref({});   // effect → { rate, accepted, decided }
const kinds = ref([]);       // 后端下发的类型清单（前端不写死）
const gateNote = ref('');
const generateReady = ref(false);

// 筛选。status 默认 pending：这一页的日常动作就是"处理待办的"。
// 但**必须能看全部**：一致率要统计历史处置，运维也需要回看采纳过什么。
const fStatus = ref('pending');
const fKind = ref('');

const EFFECT_LABEL = {
  config: '配置',
  routing: '通知',
  merge: '合并',
  silence: '抑制',
  tree: '因果边',
};

async function loadSuggestions() {
  loading.value = true;
  err.value = '';
  try {
    const d = await api.modelSuggestions({ status: fStatus.value, kind: fKind.value });
    suggestions.value = d.suggestions || [];
    agreement.value = d.agreement || {};
    kinds.value = d.kinds || [];
    gateNote.value = d.gate_note || '';
    generateReady.value = !!d.generate_ready;
  } catch (e) {
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}

// agreeText 一致率的人话。**无样本时不能显示 0%** ——
// 0% 会被读成"模型全错"，而真相是"这一档还没有任何已处置记录"。
function agreeText(effect) {
  const a = agreement.value[effect];
  if (!a || !a.decided) return '暂无标记';
  return `${a.accepted}/${a.decided}（${Math.round(a.rate * 100)}%）`;
}

// whyNoButton 这条为什么没有采纳按钮。优先用后端下发的 note。
function whyNoButton(sg) {
  return sg.adoption_note || '';
}

function canAccept(sg) {
  return sg.adoption === 'one_click';
}

async function accept(sg) {
  if (!confirm(`采纳这条【${sg.kind_label}】建议？\n\n它会真的写进配置表（${sg.target}）。`)) return;
  busy.value = true;
  try {
    const r = await api.acceptModelSuggestion(sg.id);
    toast(`已采纳，改动：${r.applied_ref || '—'}`);
    await loadSuggestions();
  } catch (e) {
    // 失败原因（纪律判定 / 落地失败 / 并发）由后端给，直接显示 ——
    // 退化成"操作失败"会让人不知道是权限、是纪律、还是配置有问题。
    toast(e.message || '采纳失败', 'bad');
  } finally {
    busy.value = false;
  }
}

async function reject(sg) {
  if (!confirm(`驳回这条【${sg.kind_label}】建议？\n\n驳回会留档并计入一致率的分母。`)) return;
  busy.value = true;
  try {
    await api.rejectModelSuggestion(sg.id);
    toast('已驳回');
    await loadSuggestions();
  } catch (e) {
    toast(e.message || '驳回失败', 'bad');
  } finally {
    busy.value = false;
  }
}

// ---------- 生成 ----------
// 一个入口按 kind 分发，而不是八条并行路径（后端的注释里说了理由：失败文案会分叉）。
const genOpen = ref(false);
const genForm = ref({ kind: '', class_id: '', rule_name: '', rule_expr: '', rule_note: '', ticket_id: '', other_ticket_id: '' });

function openGen() {
  genForm.value = {
    kind: (kinds.value[0] || {}).value || '',
    class_id: '', rule_name: '', rule_expr: '', rule_note: '',
    ticket_id: '', other_ticket_id: '',
  };
  genOpen.value = true;
}

// genNeeds 每类生成需要哪些输入字段。用一张表驱动表单，
// 加一类建议时只改这里 —— 各处 if 判断会与后端的入参校验慢慢分叉。
function genNeeds(kind) {
  switch (kind) {
    case 'playbook_draft': return ['class_id'];
    case 'rule_mapping': return ['rule_name', 'rule_expr', 'rule_note'];
    case 'branch_condition': return ['class_id'];
    case 'disambiguation': return ['ticket_id'];
    case 'verdict_action': return ['ticket_id'];
    case 'false_positive': return ['rule_name'];
    case 'edge_mining': return [];
    case 'cross_incident_merge': return ['ticket_id', 'other_ticket_id'];
    default: return [];
  }
}

const genFields = computed(() => genNeeds(genForm.value.kind));
const hasField = (f) => genFields.value.includes(f);

async function doGenerate() {
  busy.value = true;
  try {
    const payload = { kind: genForm.value.kind };
    for (const f of genFields.value) payload[f] = genForm.value[f];
    const r = await api.generateModelSuggestion(payload);
    toast('已生成一条建议');
    genOpen.value = false;
    fStatus.value = 'pending';
    await loadSuggestions();
    // 生成可能被后端拒（模型自创类别、缺输入等），提示已在 e.message 里。
    return r;
  } catch (e) {
    toast(e.message || '生成失败', 'bad');
  } finally {
    busy.value = false;
  }
}

// ---------- 评估集 ----------
const cases = ref([]);
const evalStats = ref(null);
const evalLabels = ref([]);
const evalNote = ref('');
const fSource = ref('');
const fLabeled = ref('');

// labelText 一个标签的中文名 + 判据（后端下发，前端不写死）。
function labelMeta(v) {
  return evalLabels.value.find((l) => l.value === v) || { label: v || '未标注', hint: '' };
}

async function loadEval() {
  loading.value = true;
  err.value = '';
  try {
    const d = await api.modelEvalCases({ source: fSource.value, labeled: fLabeled.value });
    cases.value = d.cases || [];
    evalStats.value = d.stats || null;
    evalLabels.value = d.labels || [];
    evalNote.value = d.note || '';
  } catch (e) {
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}

async function seed() {
  busy.value = true;
  try {
    const r = await api.seedModelEvalCases();
    // added=0 是有意义的：表示"没有新的可用 case"，不是操作失败。
    toast(r.added ? `已导出 ${r.added} 条候选` : '没有新的可用 case（已存在的不会改动）');
    await loadEval();
  } catch (e) {
    toast(e.message || '导出失败', 'bad');
  } finally {
    busy.value = false;
  }
}

// 逐条标注的编辑态：{ [ticketId]: label }
const labelEdit = ref({});

async function saveLabel(c, label) {
  busy.value = true;
  try {
    await api.labelModelEvalCase(c.ticket_id, label, '');
    toast(label ? '已标注' : '已撤销标注');
    delete labelEdit.value[c.ticket_id];
    await loadEval();
  } catch (e) {
    toast(e.message || '标注失败', 'bad');
  } finally {
    busy.value = false;
  }
}

// 一致率文本：**无标注时必须显示「暂无标注」**（不能显示 0%）。
const evalAgreeText = computed(() => {
  const s = evalStats.value;
  if (!s || !s.agreement || !s.agreement.decided) return '暂无标注';
  const a = s.agreement;
  return `${a.accepted}/${a.decided}（${Math.round(a.rate * 100)}%）`;
});

// 混淆矩阵的行（模型 verdict），列（人工 label）。
const confusionRows = computed(() => {
  const s = evalStats.value;
  if (!s || !s.confusion) return [];
  return Object.keys(s.confusion).sort();
});

function confusionCell(mv, lv) {
  const s = evalStats.value;
  return (s?.confusion?.[mv] || {})[lv] || 0;
}

function effectPill(sg) {
  const e = sg.effect;
  // 禁区（合并/抑制/因果边）用红色标出来：它们**永远**不会有一键采纳按钮，
  // 页面必须让这件事一眼可见，否则"为什么这条不能点"每次都要重问。
  if (e === 'merge' || e === 'silence' || e === 'tree') return { cls: 'bad', text: EFFECT_LABEL[e] || e };
  if (e === 'routing') return { cls: 'warn', text: EFFECT_LABEL[e] || e };
  return { cls: 'ok', text: EFFECT_LABEL[e] || e };
}

const adoptionPill = (sg) => ({
  shadow: { cls: 'idle', text: '影子' },
  one_click: { cls: 'ok', text: '可一键' },
  never: { cls: 'bad', text: '永不自动' },
}[sg.adoption] || { cls: 'idle', text: sg.adoption || '—' });

onMounted(load);
watch(tab, load);
watch([fStatus, fKind], () => { if (tab.value === 'suggestions') loadSuggestions(); });
watch([fSource, fLabeled], () => { if (tab.value === 'eval') loadEval(); });

function load() {
  if (tab.value === 'eval') return loadEval();
  return loadSuggestions();
}
</script>

<template>
  <div class="page">
    <PageHead title="模型建议" sub="模型出草稿、人审 —— 默认影子模式，不改任何行为" />

    <SubNav site="model" :pages="PAGES.model" :current="tab" />

    <div v-if="err" class="card mb-3">
      <StateBlock kind="error" title="加载失败" :desc="err">
        <button class="btn ghost sm" @click="load">重试</button>
      </StateBlock>
    </div>

    <!-- ============ 建议列表 ============ -->
    <template v-if="tab === 'suggestions'">
      <div class="card mb-3">
        <div class="sec">
          <h2>采纳纪律</h2>
          <span class="tiny">这一页的按钮能不能点，由后端按纪律判</span>
        </div>
        <p class="tiny hint">
          {{ gateNote }}
        </p>
        <p class="tiny hint">
          一致率按<b>落地影响</b>分档统计（不是按建议类型）——「调阈值」（安全）与「加静默」
          （会压掉告警）在同一个类型下，必须分开看。当前各档：
          <span class="mono">配置 {{ agreeText('config') }}</span>、
          <span class="mono">通知 {{ agreeText('routing') }}</span>。
          <b>「暂无标记」不等于 0%</b>：它表示这一档还没有任何已处置记录。
        </p>
      </div>

      <div class="card">
        <div class="sec">
          <h2>建议</h2>
          <span class="filters">
            <select v-model="fStatus">
              <option value="pending">待处理</option>
              <option value="accepted">已采纳</option>
              <option value="rejected">已驳回</option>
              <option value="">全部</option>
            </select>
            <select v-model="fKind">
              <option value="">全部类型</option>
              <option v-for="k in kinds" :key="k.value" :value="k.value">{{ k.label }}</option>
            </select>
          </span>
        </div>

        <p v-if="!generateReady" class="tiny hint readonly">
          <b>生成不可用</b>：未配置模型服务（HOLMES_URL 为空）。已生成的建议仍可查看与处置。
        </p>

        <StateBlock v-if="loading" kind="loading" variant="card" :rows="3" />
        <table v-else>
          <thead>
            <tr>
              <th style="width:130px">类型</th>
              <th style="width:170px">目标</th>
              <th style="width:110px">落地影响</th>
              <th style="width:90px">采纳方式</th>
              <th>依据 / 内容</th>
              <th style="width:130px"></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="sg in suggestions" :key="sg.id">
              <td>
                {{ sg.kind_label }}
                <span v-if="sg.confidence != null" class="tiny">（置信 {{ Math.round(sg.confidence * 100) }}%）</span>
              </td>
              <td class="mono tiny">{{ sg.target || '—' }}</td>
              <td>
                <span :class="['pill', effectPill(sg).cls]">{{ effectPill(sg).text }}</span>
              </td>
              <td>
                <span :class="['pill', adoptionPill(sg).cls]">{{ adoptionPill(sg).text }}</span>
              </td>
              <td class="tiny">
                <div v-if="sg.rationale">{{ sg.rationale }}</div>
                <pre class="payload">{{ JSON.stringify(sg.payload, null, 2) }}</pre>
                <div v-if="sg.status !== 'pending'" class="tiny">
                  {{ sg.status === 'accepted' ? '已采纳' : '已驳回' }}
                  · {{ sg.decided_by }} · 改动 <span class="mono">{{ sg.applied_ref || '—' }}</span>
                </div>
              </td>
              <td class="ta-r">
                <template v-if="sg.status === 'pending'">
                  <button
                    v-if="canAccept(sg)"
                    class="btn sm"
                    :disabled="busy"
                    @click="accept(sg)"
                  >采纳</button>
                  <button class="btn ghost sm" :disabled="busy" @click="reject(sg)">驳回</button>
                </template>
                <!-- 没有采纳按钮时**必须说清为什么**（后端下发的 note）：
                     否则会被当成"我没有权限"，去找管理员要一个不存在的能力。 -->
                <div v-if="sg.status === 'pending' && !canAccept(sg)" class="tiny why">
                  {{ whyNoButton(sg) }}
                </div>
              </td>
            </tr>
            <tr v-if="!suggestions.length">
              <td colspan="6" class="tiny">
                {{ fStatus === 'pending' ? '没有待处理的建议。' : '这一筛选下没有建议。' }}
                模型建议默认处于<b>影子模式</b>：只入库展示，不改任何行为（PRD §六.5 阶段一）。
              </td>
            </tr>
          </tbody>
        </table>
        <div class="row-end">
          <button class="btn sm" :disabled="!generateReady || busy" @click="openGen">＋ 生成建议</button>
        </div>
      </div>
    </template>

    <!-- ============ 离线评估集 ============ -->
    <template v-else-if="tab === 'eval'">
      <div class="card mb-3">
        <div class="sec">
          <h2>一致率</h2>
          <span class="tiny">{{ evalNote }}</span>
        </div>
        <div class="stats">
          <div class="stat">
            <span class="tiny">标注进度</span>
            <b class="mono">
              {{ evalStats ? `${evalStats.labeled} / ${evalStats.total}` : '—' }}
            </b>
            <span class="tiny">已标 / 总数{{ evalStats && evalStats.unlabeled ? `，还有 ${evalStats.unlabeled} 条未标` : '' }}</span>
          </div>
          <div class="stat">
            <span class="tiny">模型 verdict 与人工标注一致率</span>
            <b class="mono">{{ evalAgreeText }}</b>
            <span class="tiny">只在<b>已标注</b>的样本上算 —— 未标注不进分母</span>
          </div>
        </div>
        <template v-if="confusionRows.length">
          <p class="tiny hint">
            <b>混淆矩阵</b>（行=模型 verdict，列=人工标注）。只看总一致率不够：
            模型全猜 real_incident 时，在真实故障占多数的样本上也能拿到不错的数，而它其实什么都没判。
          </p>
          <table class="confusion">
            <thead>
              <tr>
                <th>模型 ↓ / 人工 →</th>
                <th v-for="l in evalLabels" :key="l.value">{{ l.label }}</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="mv in confusionRows" :key="mv">
                <td class="mono tiny">{{ mv }}</td>
                <td v-for="l in evalLabels" :key="l.value" class="mono">{{ confusionCell(mv, l.value) }}</td>
              </tr>
            </tbody>
          </table>
        </template>
      </div>

      <div class="card">
        <div class="sec">
          <h2>评估用例</h2>
          <span class="filters">
            <select v-model="fSource">
              <option value="">全部来源</option>
              <option value="replay">历史回放</option>
              <option value="gray">灰度积累</option>
            </select>
            <select v-model="fLabeled">
              <option value="">全部状态</option>
              <option value="yes">已标注</option>
              <option value="no">未标注</option>
            </select>
          </span>
        </div>
        <p class="tiny hint">
          <b>先回放后灰度</b>：导出只挑「有模型 verdict 的历史单」，已存在的 case 与已有标注不会被改动。
          标注只允许三个值，每个值的判据见列头提示。
        </p>

        <StateBlock v-if="loading" kind="loading" variant="card" :rows="3" />
        <table v-else>
          <thead>
            <tr>
              <th style="width:200px">工单</th>
              <th style="width:150px">主告警</th>
              <th style="width:100px">模型 verdict</th>
              <th style="width:190px">人工标注</th>
              <th>说明</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="c in cases" :key="c.ticket_id">
              <td class="tiny">
                <div>{{ c.title || c.ticket_id }}</div>
                <div class="mono">{{ c.ticket_id }}</div>
              </td>
              <td class="mono tiny">
                {{ c.rule_name || '—' }}
                <div v-if="c.alert_n" class="tiny">关联 {{ c.alert_n }} 条告警</div>
              </td>
              <td class="tiny">
                <span v-if="c.verdict" class="pill idle">{{ labelMeta(c.verdict).label }}</span>
                <span v-else class="tiny">—</span>
              </td>
              <td>
                <!-- 三个标签的说明由后端下发（判据而不是字面翻译）：
                     "real_incident = 真实故障"等于没说。 -->
                <select
                  :value="c.label || ''"
                  :title="evalLabels.map((l) => `${l.label}：${l.hint}`).join('\n')"
                  :disabled="busy"
                  @change="saveLabel(c, $event.target.value)"
                >
                  <option value="">未标注</option>
                  <option v-for="l in evalLabels" :key="l.value" :value="l.value">{{ l.label }}</option>
                </select>
                <div class="tiny">{{ labelMeta(c.label).hint }}</div>
              </td>
              <td class="tiny">
                <span v-if="c.labeled_by">由 {{ c.labeled_by }} 标于 {{ c.labeled_at }}</span>
                <span v-else>—</span>
              </td>
            </tr>
            <tr v-if="!cases.length">
              <td colspan="5" class="tiny">
                还没有评估用例。先点右上角「导出历史候选」—— 它从历史工单里挑出有模型 verdict 的单，
                不需要人工；标注是第二步。
              </td>
            </tr>
          </tbody>
        </table>
        <div class="row-end">
          <button class="btn sm" :disabled="busy" @click="seed">导出历史候选</button>
        </div>
      </div>
    </template>

    <!-- ============ 生成弹窗 ============ -->
    <div v-if="genOpen" class="modal-bg" @click.self="genOpen = false">
      <div class="modal wide">
        <h3>生成建议</h3>
        <div class="mb">
          <div class="fld">
            <label>建议类型</label>
            <select v-model="genForm.kind">
              <option v-for="k in kinds" :key="k.value" :value="k.value">{{ k.label }}</option>
            </select>
          </div>
          <div v-if="hasField('class_id')" class="fld">
            <label>故障类别 id</label>
            <input v-model="genForm.class_id" placeholder="如 node / service / dependency">
            <span class="tiny">生成会基于该类别下的历史告警与规则，模型不能自创类别</span>
          </div>
          <div v-if="hasField('rule_name')" class="fld">
            <label>告警规则名</label>
            <input v-model="genForm.rule_name" placeholder="如 PodRestarting / PGConnHigh">
          </div>
          <div v-if="hasField('rule_expr')" class="fld">
            <label>规则表达式（可选）</label>
            <input v-model="genForm.rule_expr" placeholder="PromQL，能给模型更多上下文">
          </div>
          <div v-if="hasField('rule_note')" class="fld">
            <label>规则说明（可选）</label>
            <textarea v-model="genForm.rule_note" rows="3"></textarea>
          </div>
          <div v-if="hasField('ticket_id')" class="fld">
            <label>工单 id</label>
            <input v-model="genForm.ticket_id" placeholder="要处置的那张单的 id">
          </div>
          <div v-if="hasField('other_ticket_id')" class="fld">
            <label>另一张单的 id</label>
            <input v-model="genForm.other_ticket_id" placeholder="判断这两张单是否同一次故障">
          </div>
          <p class="tiny hint readonly">
            生成只会写一条 <b>pending（影子）</b> 建议，不会改任何配置 ——
            配置的改动一律要人点「采纳」。
          </p>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="genOpen = false">取消</button>
          <button class="btn sm" :disabled="busy" @click="doGenerate">生成</button>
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
.filters { display: flex; gap: 8px; }
.filters select { font-size: 12px; }
.payload {
  margin: 4px 0 0; padding: 6px 8px; background: var(--surface-2);
  border-radius: var(--r-sm); font-family: var(--mono); font-size: 11px;
  line-height: 1.5; white-space: pre-wrap; word-break: break-all; max-height: 130px; overflow: auto;
}
.why { color: var(--text-3); line-height: 1.5; max-width: 160px; margin-left: auto; }
.stats { display: flex; gap: 28px; padding: 14px 18px; flex-wrap: wrap; }
.stat { display: flex; flex-direction: column; gap: 2px; }
.stat b { font-size: 18px; }
.confusion { margin: 0 18px 14px; width: auto; }
.confusion th, .confusion td { padding: 4px 12px; font-size: 12px; }
.modal.wide { width: min(680px, 92vw); }
.fld { margin-bottom: 12px; }
.fld label { display: block; font-size: 12px; color: var(--text-3); margin-bottom: 4px; }
.fld input, .fld textarea, .fld select { width: 100%; }
.fld .tiny { display: block; margin-top: 4px; line-height: 1.5; }
</style>
