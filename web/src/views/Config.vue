<script setup>
import { computed, onMounted, onUnmounted, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import StateBlock from '../components/StateBlock.vue';
import { api } from '../lib/api';
import { useEsc } from '../lib/useEsc';
import { toast } from '../lib/store';
import { byKey, pageOf } from '../domains';
import { PAGES } from '../data/mock';

// 排查手册页（原「配置管理」）：排查手册（可读写）、合并维度回退链（只读）与根因调查运行期配置（ADR 0004）。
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
    } else if (tab.value === 'rca') {
      await loadRca();
    } else if (tab.value === 'netflow') {
      await loadNetflow();
      await loadNetflowTopo();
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

// ---------- 根因调查运行期配置（断点续跑参数，ADR 0004） ----------
// 四个值都是正整数；区间校验以后端返回的 bounds 为准（前端只做 number 输入）。
const rca = ref(null);
const rcaEdit = ref({ orphan_after_seconds: 0, max_attempts: 0, resume_window_minutes: 0, checkpoint_ttl_hours: 0 });
const rcaBusy = ref(false);

async function loadRca() {
  const d = await api.configRCA();
  rca.value = d;
  const c = d.config || {};
  rcaEdit.value = {
    orphan_after_seconds: c.orphan_after_seconds,
    max_attempts: c.max_attempts,
    resume_window_minutes: c.resume_window_minutes,
    checkpoint_ttl_hours: c.checkpoint_ttl_hours,
  };
}

function fillRcaDefaults() {
  const d = rca.value && rca.value.defaults;
  if (!d) return;
  rcaEdit.value = {
    orphan_after_seconds: d.orphan_after_seconds,
    max_attempts: d.max_attempts,
    resume_window_minutes: d.resume_window_minutes,
    checkpoint_ttl_hours: d.checkpoint_ttl_hours,
  };
}

async function saveRca() {
  rcaBusy.value = true;
  try {
    await api.saveConfigRCA({
      orphan_after_seconds: Number(rcaEdit.value.orphan_after_seconds),
      max_attempts: Number(rcaEdit.value.max_attempts),
      resume_window_minutes: Number(rcaEdit.value.resume_window_minutes),
      checkpoint_ttl_hours: Number(rcaEdit.value.checkpoint_ttl_hours),
    });
    toast('已保存');
    await loadRca();
  } catch (e) {
    toast(e.message || '保存失败', 'bad');
  } finally {
    rcaBusy.value = false;
  }
}

// ---------- 四元组采集全局开关（ADR 0010） ----------
// 只有 enabled 一个值；生效路径（心跳下发 → 下一个采集窗口）由后端 effective_note 下发。
const netflow = ref(null);
const nfBusy = ref(false);

async function loadNetflow() {
  netflow.value = await api.configNetflow();
}

// 拨开关即提交：成功后服务端状态回显，失败自动回滚开关并提示，
// 不设独立「保存」按钮 —— 单值开关没有草稿态，两步反而让人怀疑没生效。
const nfOn = computed(() => !!(netflow.value && netflow.value.config && netflow.value.config.enabled));

async function toggleNetflow(enabled) {
  nfBusy.value = true;
  try {
    await api.saveConfigNetflow({ enabled });
    // PUT 响应不带 effective_note/updated_*，重拉一次拿全并回显服务端真值
    await loadNetflow();
    toast(enabled ? '已开启：随下一次心跳下发，下一个采集窗口生效' : '已关闭');
  } catch (e) {
    await loadNetflow(); // 回滚开关显示
    toast(e.message || '操作失败', 'bad');
  } finally {
    nfBusy.value = false;
  }
}

// ---------- 四元组数据列表（GET /api/v1/netflows，只读，需 asset:read） ----------
// 独立于开关卡片：开关管「采不采」，这张表管「看到了什么」。30s 自动刷新可选。
const nfData = ref(null);
const nfErr = ref('');
const nfLoading = ref(false);
const nfAuto = ref(false);
const nfFilter = ref({ host: '', dst: '', since_minutes: 15, limit: 200 });
let nfTimer = null;

async function loadNetflowData() {
  nfLoading.value = true;
  nfErr.value = '';
  try {
    const f = nfFilter.value;
    const q = new URLSearchParams();
    if (f.host.trim()) q.set('host', f.host.trim());
    if (f.dst.trim()) q.set('dst', f.dst.trim());
    q.set('since_minutes', String(f.since_minutes));
    q.set('limit', String(f.limit));
    const d = await api.listNetflows(q.toString());
    nfData.value = d.edges || [];
  } catch (e) {
    nfErr.value = e.message || '查询失败';
    nfData.value = null;
  } finally {
    nfLoading.value = false;
  }
}

function nfAutoToggle(on) {
  if (nfTimer) { clearInterval(nfTimer); nfTimer = null; }
  if (on) nfTimer = setInterval(() => { loadNetflowData(); loadNetflowTopo(); }, 30000);
}
watch(nfAuto, nfAutoToggle);
// 切走页签停自动刷新，定时器不留后台
watch(tab, (t) => { if (t !== 'netflow') { nfAuto.value = false; nfAutoToggle(false); } else { loadNetflowData(); } });
onUnmounted(() => nfAutoToggle(false));

const nfDir = (d) => (d === 'out' ? '出向' : '入向');
const nfSince = () => {
  const m = Number(nfFilter.value.since_minutes) || 15;
  return m >= 1440 ? (m / 1440) + ' 天' : m >= 60 ? (m / 60) + ' 小时' : m + ' 分钟';
};

// 时间按浏览器本地时区显示。不能直接截 ISO 字符串：后端返回 RFC3339 带
// 时区标记（Z 或 +08:00），slice 截断会把 UTC 当成「没有时区的本地时间」，
// 时区差 8 小时的假象就是这么来的（真机页面上看到过 06:12 = UTC 的 14:12）。
// ---------- 服务拓扑（身份聚合，GET /api/v1/netflow-topology） ----------
// 原始边列表看「哪个 IP 连了谁」，这张表看「哪个服务调用了哪个服务」。
// 身份来自 VM 的 kube-state-metrics 快照（5 分钟刷新），与采集窗口相互独立。
const nfTopo = ref(null);
const nfTopoErr = ref('');
const nfTopoLoading = ref(false);

async function loadNetflowTopo() {
  nfTopoLoading.value = true;
  nfTopoErr.value = '';
  try {
    const f = nfFilter.value;
    const q = new URLSearchParams();
    if (f.host.trim()) q.set('host', f.host.trim());
    q.set('since_minutes', String(f.since_minutes));
    const d = await api.netflowTopology(q.toString());
    nfTopo.value = d.edges || [];
  } catch (e) {
    nfTopoErr.value = e.message || '查询失败';
    nfTopo.value = null;
  } finally {
    nfTopoLoading.value = false;
  }
}

const fmtTs = (s) => {
  if (!s) return '—';
  const d = new Date(s);
  if (isNaN(d.getTime())) return String(s);
  const p = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`;
};
const bound = (k) => ((rca.value && rca.value.bounds && rca.value.bounds[k]) || [null, null]);

// ---------- 生命周期 ----------
// watch 而不是 onMounted：切子页只改 route.params.page，组件不重挂载。
watch(tab, load);
onMounted(load);

useEsc(() => !!pbEdit.value, () => { pbEdit.value = null; });
</script>

<template>
  <div class="page">
    <PageHead title="排查手册" sub="排查手册 / 合并维度 / 根因调查 / 四元组采集" />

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
        <div class="card-body pb-0">
          <p class="tiny hint">
            <b>依赖补齐</b>：手册声明 <code>depends_on</code> 的组件，且探测到该组件异常时，
            把对应组件手册一并加载（最多 2 条）。目前支持的组件：<b>{{ components.join(' / ') || '（后端未下发）' }}</b> ——
            写别的名字存不进去，因为运行时会静默跳过它。
          </p>
        </div>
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
        <div class="card-foot">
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
        <div v-else-if="dims" class="card-body">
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
        </div>
      </div>
    </template>

    <!-- ============ 根因调查运行期配置（断点续跑参数，ADR 0004） ============ -->
    <template v-else-if="tab === 'rca'">
      <div class="card">
        <div class="sec">
          <h2>根因调查</h2>
          <span class="tiny">断点续跑参数 · 运行期生效</span>
        </div>
        <StateBlock v-if="loading" kind="loading" variant="card" :rows="3" />
        <div v-else-if="rca" class="card-body">
          <p class="tiny hint">
            调查过程中 rcad 被重启/发布打断时，心跳超过<b>孤儿判定阈值</b>的调查会被重新领取，
            rca-agent 从最近完成的节点接着跑；重试达到<b>重试次数上限</b>仍失败则落 failed。
            checkpoint 超过<b>续跑窗口</b>或图版本不匹配时丢弃旧状态、从头重跑一次；
            已结束的 thread 由 rca-agent 按 <b>checkpoint 保留时长</b>定时清理。
          </p>
          <div class="grid2">
            <div class="fld">
              <label>孤儿判定阈值（秒）</label>
              <input v-model.number="rcaEdit.orphan_after_seconds" type="number" :min="bound('orphan_after_seconds')[0]" :max="bound('orphan_after_seconds')[1]" />
              <span class="tiny">rcad 每 10 秒一次心跳；范围 {{ bound('orphan_after_seconds')[0] }}–{{ bound('orphan_after_seconds')[1] }}，默认 {{ rca.defaults.orphan_after_seconds }}（≥3 倍心跳）</span>
            </div>
            <div class="fld">
              <label>重试次数上限</label>
              <input v-model.number="rcaEdit.max_attempts" type="number" :min="bound('max_attempts')[0]" :max="bound('max_attempts')[1]" />
              <span class="tiny">范围 {{ bound('max_attempts')[0] }}–{{ bound('max_attempts')[1] }}，默认 {{ rca.defaults.max_attempts }}；超过后调查直接 failed 并写时间线</span>
            </div>
            <div class="fld">
              <label>续跑窗口（分钟）</label>
              <input v-model.number="rcaEdit.resume_window_minutes" type="number" :min="bound('resume_window_minutes')[0]" :max="bound('resume_window_minutes')[1]" />
              <span class="tiny">范围 {{ bound('resume_window_minutes')[0] }}–{{ bound('resume_window_minutes')[1] }}，默认 {{ rca.defaults.resume_window_minutes }}；超窗的旧 checkpoint 不续跑，从头重跑</span>
            </div>
            <div class="fld">
              <label>checkpoint 保留时长（小时）</label>
              <input v-model.number="rcaEdit.checkpoint_ttl_hours" type="number" :min="bound('checkpoint_ttl_hours')[0]" :max="bound('checkpoint_ttl_hours')[1]" />
              <span class="tiny">范围 {{ bound('checkpoint_ttl_hours')[0] }}–{{ bound('checkpoint_ttl_hours')[1] }}，默认 {{ rca.defaults.checkpoint_ttl_hours }}；到期由 rca-agent 定时清理整个 thread</span>
            </div>
          </div>
          <p class="tiny hint">
            {{ rca.effective_note }}
            <template v-if="rca.config.updated_at">
              · 最后修改：{{ rca.config.updated_by || '—' }} · {{ fmtTs(rca.config.updated_at) }}
            </template>
          </p>
          <div class="row-end">
            <button class="btn ghost sm" :disabled="rcaBusy" @click="fillRcaDefaults">填入默认值</button>
            <button class="btn sm" :disabled="rcaBusy" @click="saveRca">保存</button>
          </div>
        </div>
      </div>
    </template>

    <!-- ============ 四元组采集全局开关（ADR 0010） ============ -->
    <template v-else-if="tab === 'netflow'">
      <div class="card">
        <div class="sec">
          <h2>四元组采集</h2>
          <span class="tiny">节点 TCP 边观测 · 全局开关</span>
        </div>
        <StateBlock v-if="loading" kind="loading" variant="card" :rows="2" />
        <div v-else-if="netflow" class="card-body">
          <p class="tiny hint">
            开启后，装了 runner（有 CAP_BPF）的机器每 60 秒在内核里记一次「谁连了谁」的 TCP 边，
            用于补 Istio/OTel 看不到的<b>直连依赖</b>（MySQL/Redis 等，ADR 0010）。
            数据只落平台表，不出现在任何对外接口；关闭即停止采集，已落的数据按 7 天保留期清理。
          </p>
          <div class="nf-toggle-row">
            <label class="nf-switch" :class="{ on: nfOn, disabled: nfBusy }">
              <input type="checkbox" :checked="nfOn" :disabled="nfBusy"
                     @change="toggleNetflow($event.target.checked)" />
              <span class="nf-track"><span class="nf-knob"></span></span>
              <span class="nf-state" :class="{ ok: nfOn }">{{ nfOn ? '采集中' : '已关闭' }}</span>
            </label>
            <span class="tiny">点击立即生效，无需保存</span>
          </div>
          <p class="tiny hint">
            {{ netflow.effective_note }}
            <template v-if="netflow.config.updated_at">
              · 最后修改：{{ netflow.config.updated_by || '—' }} · {{ fmtTs(netflow.config.updated_at) }}
            </template>
          </p>
        </div>
      </div>

      <div class="card">
        <div class="sec">
          <h2>服务拓扑</h2>
          <span class="tiny">最近 {{ nfSince() }} · {{ (nfTopo && nfTopo.length) || 0 }} 条业务边 · 采集 = 四元组（全覆盖），链路 = 追踪栈的服务图（插桩服务）</span>
        </div>
        <StateBlock v-if="nfTopoLoading && !nfTopo" kind="loading" variant="card" :rows="3" />
        <StateBlock v-else-if="nfTopoErr" kind="error" :title="nfTopoErr">
          <button class="btn ghost sm" @click="loadNetflowTopo">重试</button>
        </StateBlock>
        <StateBlock v-else-if="nfTopo && !nfTopo.length" kind="empty"
                    title="没有可聚合的边" desc="原始边列表里有数据但没有拓扑时，通常是 VM 快照未配置或 IP 匹配不上。" />
        <table v-else-if="nfTopo">
          <thead>
            <tr>
              <th style="width:220px">源（发起方）</th>
              <th style="width:220px">目的（接收方）</th>
              <th style="width:70px">端口</th>
              <th style="width:70px">方向</th>
              <th style="width:90px">次数</th>
              <th style="width:80px">来源</th>
              <th style="width:70px">状态</th>
              <th style="width:150px">最近活跃</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="(e, i) in nfTopo" :key="i">
              <td class="mono tiny">{{ e.src }}</td>
              <td class="mono tiny">{{ e.dst }}<span v-if="e.dst_kind === 'service'" class="pill ok" style="margin-left:6px">svc</span></td>
              <td>{{ e.dst_port }}</td>
              <td><span class="pill" :class="e.direction === 'out' ? 'ok' : 'off'">{{ nfDir(e.direction) }}</span></td>
              <td>{{ e.count }}</td>
              <td><span class="pill" :class="e.sample_comm === 'trace' ? 'ok' : 'off'">{{ e.sample_comm === 'trace' ? '链路' : '采集' }}</span></td>
              <td><span class="pill" :class="e.active ? 'ok' : 'off'">{{ e.active ? '活跃' : '空闲' }}</span></td>
              <td class="tiny">{{ fmtTs(e.last_seen) }}</td>
            </tr>
          </tbody>
        </table>
      </div>

      <div class="card">
        <div class="sec">
          <h2>最近采集的边</h2>
          <span class="tiny">最近 {{ nfSince() }} 活跃过 · {{ (nfData && nfData.length) || 0 }} 条 · 活跃 = 15 分钟内有流量，空闲边小时后仍保留，7 天没动静才清理</span>
        </div>
        <div class="nf-filters">
          <input v-model="nfFilter.host" placeholder="按主机名过滤" @keyup.enter="loadNetflowData" />
          <input v-model="nfFilter.dst" placeholder="按目的 IP 过滤" @keyup.enter="loadNetflowData" />
          <select v-model.number="nfFilter.since_minutes">
            <option :value="15">近 15 分钟</option>
            <option :value="60">近 1 小时</option>
            <option :value="360">近 6 小时</option>
            <option :value="1440">近 1 天</option>
            <option :value="4320">近 3 天</option>
          </select>
          <button class="btn ghost sm" :disabled="nfLoading || nfTopoLoading" @click="loadNetflowData(); loadNetflowTopo()">查询</button>
          <label class="nf-auto">
            <input v-model="nfAuto" type="checkbox" /> 30s 自动刷新
          </label>
        </div>
        <StateBlock v-if="nfLoading && !nfData" kind="loading" variant="card" :rows="4" />
        <StateBlock v-else-if="nfErr" kind="error" :title="nfErr">
          <button class="btn ghost sm" @click="loadNetflowData">重试</button>
        </StateBlock>
        <StateBlock v-else-if="nfData && !nfData.length" kind="empty"
                    title="没有采集到边"
                    desc="开关刚打开的话，等一个采集窗口（≤60s）；一直为空请检查对应机器的 agent 日志与 CAP_BPF。" />
        <table v-else-if="nfData">
          <thead>
            <tr>
              <th style="width:130px">主机</th>
              <th style="width:70px">方向</th>
              <th style="width:70px">状态</th>
              <th style="width:200px">源</th>
              <th style="width:200px">目的</th>
              <th style="width:70px">次数</th>
              <th style="width:110px">进程</th>
              <th style="width:150px">最近活跃</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="(e, i) in nfData" :key="i">
              <td>{{ e.hostname }}</td>
              <td><span class="pill" :class="e.direction === 'out' ? 'ok' : 'off'">{{ nfDir(e.direction) }}</span></td>
              <td><span class="pill" :class="e.active ? 'ok' : 'off'">{{ e.active ? '活跃' : '空闲' }}</span></td>
              <td class="mono tiny">{{ e.src_ip }}<template v-if="e.src_port">:{{ e.src_port }}</template></td>
              <td class="mono tiny">{{ e.dst_ip }}:{{ e.dst_port }}</td>
              <td>{{ e.count }}</td>
              <td class="mono tiny">{{ e.comm || '—' }}</td>
              <td class="tiny">{{ fmtTs(e.last_seen) }}</td>
            </tr>
          </tbody>
        </table>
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
/* 卡片内容区统一 18px 内边距；表头/单元格与正文左对齐 */
.nf-filters { display:flex; align-items:center; gap:8px; padding:12px 18px; flex-wrap:wrap; border-bottom:1px solid var(--divider); }
.nf-filters input, .nf-filters select { height:30px; padding:0 10px; border:1px solid var(--border); border-radius:var(--r-sm); background:var(--surface); color:var(--text); font-size:var(--fs-body); }
.nf-filters input { width:170px; }
.nf-auto { display:inline-flex; align-items:center; gap:6px; font-size:var(--fs-cap); color:var(--text-2); cursor:pointer; }
.nf-toggle-row { display:flex; align-items:center; gap:14px; margin:6px 0 10px; }
.nf-switch { display:inline-flex; align-items:center; gap:10px; cursor:pointer; user-select:none; }
.nf-switch input { position:absolute; opacity:0; width:0; height:0; }
.nf-track { width:44px; height:24px; border-radius:var(--r-pill); background:var(--border-2); position:relative; transition:background var(--t-fast) var(--ease); flex:none; }
.nf-knob { position:absolute; top:2px; left:2px; width:20px; height:20px; border-radius:50%; background:var(--surface); box-shadow:var(--sh-sm); transition:left var(--t-fast) var(--ease); }
.nf-switch.on .nf-track { background:var(--ok); }
.nf-switch.on .nf-knob { left:22px; }
.nf-switch input:focus-visible + .nf-track { outline:2px solid var(--brand); outline-offset:2px; }
.nf-switch.disabled { opacity:.55; cursor:not-allowed; }
.nf-state { font-weight:600; color:var(--text-2); }
.nf-state.ok { color:var(--ok); }
.card-body { padding: 14px 18px; }
.card-body.pb-0 { padding-bottom: 0; }
.card-foot { display: flex; justify-content: flex-end; gap: 8px; padding: 14px 18px; }
.card table th, .card table td { padding-left: 18px; padding-right: 18px; }
.card table td.ta-r .btn + .btn { margin-left: 6px; }
/* 标题行：标题不折行，右侧说明右对齐并与标题顶对齐（窄屏自然换行） */
.sec { align-items: flex-start; gap: 16px; }
.sec h2 { flex: 0 0 auto; line-height: 1.45; }
.sec > .tiny { text-align: right; line-height: 1.65; }
.hint { margin: 0 0 12px; line-height: 1.7; }
.hint:last-child { margin-bottom: 0; }
.hint code { font-size: 11.5px; padding: 1px 4px; border-radius: 3px; background: var(--surface-2); }
.hint.readonly { color: var(--text-3); }
.row-end { display: flex; justify-content: flex-end; gap: 8px; margin-top: 12px; }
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
