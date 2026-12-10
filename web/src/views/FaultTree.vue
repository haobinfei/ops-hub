<script setup>
import { ref, computed, onMounted, markRaw } from 'vue';
import { VueFlow, useVueFlow } from '@vue-flow/core';
import '@vue-flow/core/dist/style.css';
import '@vue-flow/core/dist/theme-default.css';
import PageHead from '../components/PageHead.vue';
import StateBlock from '../components/StateBlock.vue';
import { api } from '../lib/api';
import { useEsc } from '../lib/useEsc';
import { toast } from '../lib/store';

// ---------- 状态 ----------
const loading = ref(false);
const err = ref('');
const classes = ref([]);   // fault_classes
const edges = ref([]);     // fault_edges
const rules = ref([]);     // fault_rule_map
const selectedId = ref(null);
// 关系编辑：kind=causes 是「导致」，suppresses 是「抑制」（下游不建单）
const newEdge = ref({ from: '', to: '', kind: 'causes', equal: '' });
const newRule = ref({ pattern: '', class: '', notify: 'ticket' });

async function saveEdge(e) {
  try {
    await api.upsertFaultEdge({ from: e.from, to: e.to, kind: e.kind, equal: e.equal || '' });
    toast('已保存');
    await load();
  } catch (err) {
    toast(err.message || '保存失败', 'bad');
  }
}

async function addEdge() {
  const e = newEdge.value;
  if (!e.from || !e.to || e.from === e.to) return toast('from/to 必填且不能相同', 'bad');
  if (e.kind === 'suppresses' && !e.equal.trim()) return toast('抑制边必须填维度（如 node）', 'bad');
  await saveEdge(e);
  newEdge.value = { from: '', to: '', kind: 'causes', equal: '' };
}

// 用 token 而不是写死色值：VueFlow 把它写进行内样式，行内样式能解析 var()
// 双向节点用第三种颜色（它既不是纯根因也不是纯症状）；不是靠颜色区分，
// 但颜色能让人一眼看出"这个节点可两头站"，不必逐个点开看勾选框。
const colorOf = (c) => {
  if (c.bidirectional) return 'var(--brand)';
  return c.layer === 'infra' ? 'var(--danger)' : 'var(--warn)';
};

// ---------- Vue Flow ----------
const nodes = ref([]);
const flowEdges = ref([]);

function buildGraph() {
  // 三列排布：根因层（infra）在左、双向节点在**中间**、症状层（app）在右。
  //
  // 双向节点必须单占一列，不能按 layer 塞进左右任一侧：它的含义正是
  // "这次站在哪一侧取决于上游有没有在响"，所以"位置"这件事在它身上
  // 本来就没有确定答案。塞进左边会让人以为它是纯根因（画了勾也没人注意），
  // 塞进右边同理。放中间，位置本身就在说这件事。
  const infra = classes.value.filter((c) => !c.bidirectional && c.layer === 'infra');
  const both = classes.value.filter((c) => c.bidirectional);
  const app = classes.value.filter((c) => !c.bidirectional && c.layer === 'app');
  const xInfra = 40, xBoth = 400, xApp = 760;
  const mk = (c, x, i) => ({
    id: c.id, type: 'default', position: { x, y: 40 + i * 140 },
    data: { label: c.name, layer: c.layer, bidirectional: c.bidirectional, action: c.action },
    style: { background: 'var(--surface)', color: 'var(--text)', border: `2px solid ${colorOf(c)}`, borderRadius: '10px', padding: '10px 16px', width: '180px' },
  });
  const nodeList = [];
  infra.forEach((c, i) => nodeList.push(mk(c, xInfra, i)));
  both.forEach((c, i) => nodeList.push(mk(c, xBoth, i)));
  app.forEach((c, i) => nodeList.push(mk(c, xApp, i)));
  const edgeList = edges.value.map((e) => ({
    id: e.from + '-' + e.to,
    source: e.from, target: e.to,
    label: e.kind === 'suppresses' ? '抑制' : '导致',
    animated: e.kind !== 'suppresses',
    style: { stroke: 'var(--text-3)', strokeWidth: 2 },
    markerEnd: { type: 'arrowclosed', color: 'var(--text-3)' },
  }));
  nodes.value = nodeList;
  flowEdges.value = edgeList;
}

// ---------- 加载 ----------
async function load() {
  loading.value = true;
  err.value = '';
  try {
    const d = await api.faultTree();
    classes.value = d.classes || [];
    edges.value = d.edges || [];
    rules.value = d.rules || [];
    buildGraph();
  } catch (e) {
    // 失败要能就地重试：画布空着和「一条数据都没有」长得一样，只弹 toast 会让人以为树是空的
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}

// ---------- 选中节点 ----------
function onNodeClick({ node }) {
  selectedId.value = node.id;
}

const selectedClass = computed(() => classes.value.find((c) => c.id === selectedId.value) || null);

async function saveClass() {
  const c = selectedClass.value;
  if (!c) return;
  try {
    await api.upsertFaultClass(c.id, c);
    toast('已保存');
  } catch (e) {
    toast(e.message || '保存失败', 'bad');
  }
}

// ---------- 加边（画布里拖线） ----------
async function onConnect(params) {
  const from = params.source, to = params.target;
  if (from === to) return toast('不能连自己', 'bad');
  try {
    await api.upsertFaultEdge({ from, to, kind: 'causes' });
    toast('已加因果边');
    await load();
  } catch (e) {
    toast(e.message || '加边失败', 'bad');
  }
}

// ---------- 加节点 ----------
const newClass = ref({ id: '', name: '', layer: 'app', bidirectional: false, action: '', notify: 'ticket', description: '' });
const adding = ref(false);

async function addClass() {
  const c = newClass.value;
  if (!c.id || !c.name) return toast('id 和名称必填', 'bad');
  try {
    await api.upsertFaultClass(c.id, { ...c });
    toast('已添加类别');
    newClass.value = { id: '', name: '', layer: 'app', bidirectional: false, action: '', notify: 'ticket', description: '' };
    adding.value = false;
    await load();
  } catch (e) {
    toast(e.message || '添加失败', 'bad');
  }
}

onMounted(load);

// 新增边弹窗支持 Esc 关闭
useEsc(() => !!adding.value, () => { adding.value = false; });
</script>

<template>
  <div class="page">
    <PageHead title="故障树" sub="规则分诊（ticket/evidence）+ 因果/抑制边 + 按单求值；左边根因、右边症状">
      <button class="btn sm ghost" @click="adding = true">＋ 类别</button>
      <button class="btn sm" @click="load">刷新</button>
    </PageHead>

    <div v-if="err" class="card mb-3">
      <StateBlock kind="error" title="故障树加载失败" :desc="err">
        <button class="btn ghost sm" @click="load">重试</button>
      </StateBlock>
    </div>

    <div class="ft-layout">
      <!-- 画布 -->
      <div class="ft-canvas">
        <VueFlow
          v-if="nodes.length"
          :nodes="nodes"
          :edges="flowEdges"
          @node-click="onNodeClick"
          @connect="onConnect"
          fit-view-on-init
          :min-zoom="0.3"
          :max-zoom="1.5"
        >
          <template #node-custom v-if="false" />
        </VueFlow>
        <StateBlock v-else-if="loading" kind="loading" variant="card" :rows="2" />
        <StateBlock
          v-else kind="empty" title="还没有故障类别"
          desc="先点右上角「＋ 类别」建一个，再把告警模式映射到它，下面的分诊才有依据。"
        />
      </div>

      <!-- 右侧属性面板 -->
      <div class="ft-side">
        <template v-if="selectedClass">
          <h3>{{ selectedClass.name }}</h3>
          <div class="fld">
            <label>层级</label>
            <select v-model="selectedClass.layer" class="sel">
              <option value="infra">根因层（基础设施）</option>
              <option value="app">症状层（应用）</option>
            </select>
          </div>
          <div class="fld">
            <label>双向节点</label>
            <label class="chk">
              <input type="checkbox" v-model="selectedClass.bidirectional" />
              <span>既可当根因，也可当症状</span>
            </label>
            <div class="tiny">
              勾上后，这类告警在「声明的上游正在响」时降为证据（标为症状），
              否则仍按根因处理 —— 由每次故障的实际情况决定，而不是写死在层级里。
              典型：PG/Redis 慢既可能是根因（连接数打满），也可能是宿主磁盘满的后果。
              <b>依赖树上的因果边</b>：没有「上游 → 本类」的边时，问不出上游，勾了也不生效。
            </div>
          </div>
          <div class="fld">
            <label>说明</label>
            <div class="tiny">建不建单看下方「规则 → 类别映射」里的响应级别；类别本身不决定分诊。</div>
          </div>
          <div class="fld">
            <label>处置动作</label>
            <textarea v-model="selectedClass.action" rows="3" placeholder="谁处置、做什么" />
          </div>
          <div class="fld">
            <label>说明</label>
            <textarea v-model="selectedClass.description" rows="2" placeholder="这一类的特征" />
          </div>
          <button class="btn" @click="saveClass">保存</button>
        </template>
        <template v-else>
          <p class="tiny">点画布里的节点查看/编辑属性。<br />拖节点间的连线加因果关系。</p>
        </template>
      </div>
    </div>

    <!-- 规则映射（点开管理） -->
    <div class="card ft-sec">
      <div class="sec">
        <h2>规则 → 类别映射</h2>
        <span class="tiny">glob 模式（* 通配），长模式优先；evidence 的告警不建单，挂宿主单或建孤儿单</span>
      </div>
      <p class="tiny notifyhint">
        这里只决定<b>建不建单</b>。<b>叫不叫人</b>由故障实例的严重度 + 「告警 · 分诊与升级」里的升级策略决定 ——
        需要立刻叫人的规则，把严重度配成 S1（S1 升级时长默认 5 分钟）。
      </p>
      <table>
        <thead><tr><th>模式</th><th>类别</th><th style="width:170px">响应级别</th><th></th></tr></thead>
        <tbody>
          <tr v-for="r in rules" :key="r.pattern">
            <td class="mono">{{ r.pattern }}</td>
            <td>{{ classes.find((c) => c.id === r.class)?.name || r.class }}</td>
            <td>
              <select :value="r.notify === 'evidence' ? 'evidence' : 'ticket'" class="sel"
                      @change="api.upsertFaultRule({ pattern: r.pattern, class: r.class, notify: $event.target.value }).then(load)">
                <option value="ticket">ticket（建单）</option>
                <option value="evidence">evidence（不建单，只做证据）</option>
              </select>
            </td>
            <td class="ta-r">
              <button class="btn ghost sm" @click="api.deleteFaultRule(r.pattern).then(load)">删除</button>
            </td>
          </tr>
          <tr>
            <td><input v-model="newRule.pattern" placeholder="*磁盘*" class="mono" style="width:100%" /></td>
            <td>
              <select v-model="newRule.class" class="sel">
                <option value="" disabled>选择类别</option>
                <option v-for="c in classes" :key="c.id" :value="c.id">{{ c.name }}</option>
              </select>
            </td>
            <td>
              <select v-model="newRule.notify" class="sel">
                <option value="ticket">ticket（建单）</option>
                <option value="evidence">evidence（不建单）</option>
              </select>
            </td>
            <td class="ta-r">
              <button class="btn sm" :disabled="!newRule.pattern || !newRule.class"
                      @click="api.upsertFaultRule({ ...newRule }).then(() => { newRule = { pattern: '', class: '', notify: 'ticket' }; load(); })">添加</button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- 类别关系：因果 / 抑制 -->
    <div class="card ft-sec">
      <div class="sec"><h2>类别关系</h2><span class="tiny">causes=导致（仍建单）；suppresses=抑制（下游不建单，必须同维度）</span></div>
      <table>
        <thead><tr><th>上游</th><th>下游</th><th style="width:150px">类型</th><th style="width:120px">同维度</th><th>备注</th><th></th></tr></thead>
        <tbody>
          <tr v-for="e in edges" :key="e.from + '-' + e.to">
            <td>{{ classes.find((c) => c.id === e.from)?.name || e.from }}</td>
            <td>{{ classes.find((c) => c.id === e.to)?.name || e.to }}</td>
            <td>
              <select v-model="e.kind" class="sel" @change="saveEdge(e)">
                <option value="causes">导致</option>
                <option value="suppresses">抑制</option>
              </select>
            </td>
            <td><input v-model="e.equal" placeholder="node" @change="saveEdge(e)" style="width:100%" /></td>
            <td class="tiny">{{ e.note }}</td>
            <td class="ta-r">
              <button class="btn ghost sm" @click="api.deleteFaultEdge(e.from, e.to).then(load)">删除</button>
            </td>
          </tr>
          <tr>
            <td>
              <select v-model="newEdge.from" class="sel">
                <option value="" disabled>上游类别</option>
                <option v-for="c in classes" :key="c.id" :value="c.id">{{ c.name }}</option>
              </select>
            </td>
            <td>
              <select v-model="newEdge.to" class="sel">
                <option value="" disabled>下游类别</option>
                <option v-for="c in classes" :key="c.id" :value="c.id">{{ c.name }}</option>
              </select>
            </td>
            <td>
              <select v-model="newEdge.kind" class="sel">
                <option value="causes">导致</option>
                <option value="suppresses">抑制</option>
              </select>
            </td>
            <td><input v-model="newEdge.equal" placeholder="node" style="width:100%" /></td>
            <td class="tiny">抑制边必填维度</td>
            <td class="ta-r"><button class="btn sm" @click="addEdge">添加</button></td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- 加类别弹窗 -->
    <div v-if="adding" class="modal-bg" @click.self="adding = false">
      <div class="modal">
        <h3>新建故障类别</h3>
        <div class="fld"><label>id</label><input v-model="newClass.id" placeholder="node / gateway / ..." /></div>
        <div class="fld"><label>名称</label><input v-model="newClass.name" placeholder="节点" /></div>
        <div class="fld">
          <label>层级</label>
          <select v-model="newClass.layer" class="sel">
            <option value="infra">根因层（基础设施）</option>
            <option value="app">症状层（应用）</option>
          </select>
        </div>
        <div class="fld">
          <label>双向节点</label>
          <label class="chk">
            <input type="checkbox" v-model="newClass.bidirectional" />
            <span>既可当根因，也可当症状</span>
          </label>
        </div>
        <div class="fld"><label>处置动作</label><input v-model="newClass.action" placeholder="谁处置、做什么" /></div>
        <div class="mf">
          <button class="btn ghost sm" @click="adding = false">取消</button>
          <button class="btn sm" @click="addClass">创建</button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.notifyhint { margin: -6px 0 12px; line-height: 1.6; }
.ft-layout { display: flex; gap: 14px; align-items: stretch; }
.ft-canvas { flex: 1; height: 480px; border: 1px solid var(--border-2); border-radius: var(--r-md); overflow: hidden; background: var(--surface-2); }
.ft-side { width: 280px; border: 1px solid var(--border-2); border-radius: var(--r-md); padding: 14px; }
.ft-side h3 { margin: 0 0 12px; }
.ft-side .fld { margin-bottom: 10px; }
.ft-side label { display: block; font-size: 12px; color: var(--text-3); margin-bottom: 4px; }
.ft-side textarea, .ft-side input { width: 100%; }
.ft-sec { margin-top: 14px; }
.ft-side .chk { display: flex; align-items: center; gap: 6px; font-size: 12.5px; color: var(--text); cursor: pointer; }
.ft-side .chk input { width: auto; }
</style>
