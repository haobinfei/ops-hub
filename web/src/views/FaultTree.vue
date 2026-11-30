<script setup>
import { ref, computed, onMounted, markRaw } from 'vue';
import { VueFlow, useVueFlow } from '@vue-flow/core';
import '@vue-flow/core/dist/style.css';
import '@vue-flow/core/dist/theme-default.css';
import PageHead from '../components/PageHead.vue';
import { api } from '../lib/api';
import { toast } from '../lib/store';

// ---------- 状态 ----------
const loading = ref(false);
const classes = ref([]);   // fault_classes
const edges = ref([]);     // fault_edges
const rules = ref([]);     // fault_rule_map
const selectedId = ref(null);

const colorOf = (c) => (c.layer === 'infra' ? '#e5484d' : '#f59e0b');

// ---------- Vue Flow ----------
const nodes = ref([]);
const flowEdges = ref([]);

function buildGraph() {
  const cols = ['node', 'k8s', 'dependency', 'service', 'traffic'];
  const idx = {};
  classes.value.forEach((c) => { idx[c.id] = c; });

  // 分层排布：根因层（infra）在左，症状层（app）在右
  const infra = classes.value.filter((c) => c.layer === 'infra');
  const app = classes.value.filter((c) => c.layer === 'app');
  const xInfra = 40, xApp = 400;
  const nodeList = [];
  infra.forEach((c, i) => {
    nodeList.push({
      id: c.id, type: 'default', position: { x: xInfra, y: 40 + i * 140 },
      data: { label: c.name, layer: c.layer, action: c.action },
      style: { background: '#fff', border: `2px solid ${colorOf(c)}`, borderRadius: '10px', padding: '10px 16px', width: '180px' },
    });
  });
  app.forEach((c, i) => {
    nodeList.push({
      id: c.id, type: 'default', position: { x: xApp, y: 40 + i * 140 },
      data: { label: c.name, layer: c.layer, action: c.action },
      style: { background: '#fff', border: `2px solid ${colorOf(c)}`, borderRadius: '10px', padding: '10px 16px', width: '180px' },
    });
  });
  const edgeList = edges.value.map((e) => ({
    id: e.id, source: e.from, target: e.to, label: '导致',
    animated: true,
    style: { stroke: '#9aa0a6', strokeWidth: 2 },
    markerEnd: { type: 'arrowclosed', color: '#9aa0a6' },
  }));
  nodes.value = nodeList;
  flowEdges.value = edgeList;
}

// ---------- 加载 ----------
async function load() {
  loading.value = true;
  try {
    const d = await api.faultTree();
    classes.value = d.classes || [];
    edges.value = d.edges || [];
    rules.value = d.rules || [];
    buildGraph();
  } catch (e) {
    toast(e.message || '加载失败', 'bad');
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
const newClass = ref({ id: '', name: '', layer: 'app', action: '', notify: 'page', description: '' });
const adding = ref(false);

async function addClass() {
  const c = newClass.value;
  if (!c.id || !c.name) return toast('id 和名称必填', 'bad');
  try {
    await api.upsertFaultClass(c.id, { ...c });
    toast('已添加类别');
    newClass.value = { id: '', name: '', layer: 'app', action: '', notify: 'page', description: '' };
    adding.value = false;
    await load();
  } catch (e) {
    toast(e.message || '添加失败', 'bad');
  }
}

onMounted(load);
</script>

<template>
  <div class="page">
    <PageHead title="故障树" sub="故障类别 + 因果边：左边根因、右边症状，边表示「根因触发症状」">
      <button class="btn sm ghost" @click="adding = true">＋ 类别</button>
      <button class="btn sm" @click="load">刷新</button>
    </PageHead>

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
        <div v-else-if="loading" class="empty">加载中…</div>
        <div v-else class="empty">还没有故障类别</div>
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
            <label>通知级别</label>
            <select v-model="selectedClass.notify" class="sel">
              <option value="page">page（立即叫）</option>
              <option value="ticket">ticket（建单不叫）</option>
              <option value="evidence">evidence（只记证据）</option>
            </select>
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
    <div class="card" style="margin-top:14px">
      <div class="sec"><h2>规则 → 类别映射</h2><span class="tiny">用 glob 模式（* 通配）把规则名归到故障类别，长模式优先</span></div>
      <table>
        <thead><tr><th>模式</th><th>类别</th><th></th></tr></thead>
        <tbody>
          <tr v-for="r in rules" :key="r.pattern">
            <td class="mono">{{ r.pattern }}</td>
            <td>{{ classes.find((c) => c.id === r.class)?.name || r.class }}</td>
            <td style="text-align:right">
              <button class="btn ghost sm" @click="api.deleteFaultRule(r.pattern).then(load)">删除</button>
            </td>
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
.ft-layout { display: flex; gap: 14px; align-items: stretch; }
.ft-canvas { flex: 1; height: 480px; border: 1px solid var(--border-2); border-radius: 10px; overflow: hidden; background: #fafafa; }
.ft-side { width: 280px; border: 1px solid var(--border-2); border-radius: 10px; padding: 14px; }
.ft-side h3 { margin: 0 0 12px; }
.ft-side .fld { margin-bottom: 10px; }
.ft-side label { display: block; font-size: 12px; color: var(--text-3); margin-bottom: 4px; }
.ft-side textarea, .ft-side input { width: 100%; }
</style>
