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

// 配置管理页：排查手册（可读写）与合并维度回退链（只读）。
// 判定分支与类别映射已随 ADR 0003 删除；规则语义在「规则与收敛配置」页维护。

const route = useRoute();
const domain = byKey('config');
const page = computed(() => pageOf(domain, route.params.page));
const tab = computed(() => page.value.k);

const loading = ref(false);
const err = ref('');
const busy = ref(false);

async function load() {
  loading.value = true;
  err.value = '';
  try {
    if (tab.value === 'playbooks') {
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

useEsc(() => !!pbEdit.value, () => { pbEdit.value = null; });
</script>

<template>
  <div class="page">
    <PageHead title="配置管理" sub="排查手册 / 合并维度" />

    <SubNav site="config" :pages="PAGES.config" :current="tab" />

    <div v-if="err" class="card mb-3">
      <StateBlock kind="error" title="配置加载失败" :desc="err">
        <button class="btn ghost sm" @click="load">重试</button>
      </StateBlock>
    </div>

    <!-- ============ 排查手册（US-602） ============ -->
    <template v-if="tab === 'playbooks'">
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
