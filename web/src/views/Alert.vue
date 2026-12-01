<script setup>
import { computed, onMounted, ref } from 'vue';
import PageHead from '../components/PageHead.vue';
import { api } from '../lib/api';
import { toast } from '../lib/store';

const apps = ref([]);
const active = ref([]);
const recent = ref([]);
const groups = ref([]);
const rules = ref([]);
const tab = ref('active');    // active | rules | silences
const groupFilter = ref('');
const openExpr = ref('');
const loading = ref(false);
const expanded = ref('');

// ---------- 静默 ----------
const silences = ref([]);
const silenceFor = ref(null); // 正在给哪条告警建静默（null=关闭）
const silenceForm = ref({ duration: '1h', reason: '' });

async function loadSilences() {
  try {
    const d = await api.listSilences();
    silences.value = d.silences || [];
  } catch (e) {
    toast(e.message || '加载静默失败', 'bad');
  }
}

// 规则名当 glob 用时转义特殊字符，保证「只静默这一条」是精确匹配
function globEscape(name) {
  // Go path.Match 的特殊字符只有 * ? [ ] \，别的不用转
  return (name || '').replace(/[\\*?\[\]]/g, (m) => '\\' + m);
}

function openSilence(x) {
  silenceFor.value = x;
  silenceForm.value = { duration: '1h', reason: '' };
}

async function submitSilence() {
  const x = silenceFor.value;
  if (!x) return;
  try {
    await api.createSilence({
      rule_pattern: globEscape(x.rule_name || x.rule_id),
      team: x.busi_group_id || '',
      duration: silenceForm.value.duration,
      reason: silenceForm.value.reason,
    });
    silenceFor.value = null;
    await loadSilences();
    toast('已静默');
  } catch (e) {
    toast(e.message || '静默失败', 'bad');
  }
}

async function removeSilence(sn) {
  if (!confirm(`解除这条静默？\n${sn.rule_pattern || '(不限规则)'} · ${sn.team || '(不限团队)'}`)) return;
  try {
    await api.deleteSilence(sn.id);
    await loadSilences();
    toast('已解除');
  } catch (e) {
    toast(e.message || '解除失败', 'bad');
  }
}

const fmtTime = (t) => (t ? new Date(t).toLocaleString() : '—');

// glob 匹配（和 Go path.Match 同语义：* ? 和 \ 转义），用来判断告警是否落在某条静默里
function globMatch(pattern, str) {
  let re = '';
  for (let i = 0; i < pattern.length; i++) {
    const c = pattern[i];
    if (c === '\\') {
      const next = pattern[++i];
      if (next) re += next.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
    } else if (c === '*') re += '.*';
    else if (c === '?') re += '.';
    else re += c.replace(/[.*+?^${}()|[\]\\]/g, '\\$&');
  }
  return new RegExp('^' + re + '$').test(str);
}

// 这条告警是否被某条生效中的静默命中（多维度 AND，空维度不限制）
function isSilenced(x) {
  return silences.value.some((sn) => sn.active
    && (!sn.rule_pattern || globMatch(sn.rule_pattern, x.rule_name || x.rule_id))
    && (!sn.team || sn.team === x.busi_group_id)
    && (!sn.label_key || (x.labels?.[sn.label_key] || '') === sn.label_value));
}

async function load() {
  loading.value = true;
  try {
    const d = await api.listAlerts();
    apps.value = d.apps || [];
    active.value = d.active || [];
    recent.value = d.recent || [];
    groups.value = d.groups || [];
  } catch (e) {
    toast(e.message || '加载告警失败', 'bad');
  } finally {
    loading.value = false;
  }
}

const totalFiring = computed(() => active.value.length);
const totalApps = computed(() => apps.value.filter((a) => a.app_id).length);
const unlabeled = computed(() => apps.value.find((a) => !a.app_id)?.firing || 0);

function detailOf(appID) {
  return active.value.filter((a) => a.app_id === appID);
}

const fmt = (s) => (s ? s.replace('T', ' ').slice(0, 19) : '—');

async function loadRules() {
  try {
    const d = await api.alertRules();
    rules.value = d.rules || [];
  } catch (e) {
    toast(e.message || '加载规则失败', 'bad');
  }
}

const ruleGroups = computed(() => {
  const m = {};
  for (const r of rules.value) {
    if (groupFilter.value && r.busi_group !== groupFilter.value) continue;
    (m[r.busi_group] = m[r.busi_group] || []).push(r);
  }
  return m;
});
const ruleGroupNames = computed(() => Object.keys(ruleGroups.value).sort());

onMounted(() => { load(); loadRules(); loadSilences(); });
</script>

<template>
  <div class="page">
    <div class="tabs" style="margin-bottom:12px">
      <span class="tab" :class="{ on: tab === 'active' }" @click="tab = 'active'">
        当前告警<template v-if="totalFiring"> · {{ totalFiring }}</template>
      </span>
      <span class="tab" :class="{ on: tab === 'rules' }" @click="tab = 'rules'">
        规则<template v-if="rules.length"> · {{ rules.length }}</template>
      </span>
      <span class="tab" :class="{ on: tab === 'silences' }" @click="tab = 'silences'">
        静默<template v-if="silences.filter(s => s.active).length"> · {{ silences.filter(s => s.active).length }}</template>
      </span>
    </div>

    <PageHead v-if="tab === 'active'" title="告警" sub="按应用聚合 —— 每个 Pod 的 catalog 身份由 platform.io/app-id 标签带出来">
      <span class="tiny">
        当前 {{ totalFiring }} 条 · 涉及 {{ totalApps }} 个应用<template v-if="unlabeled"> · {{ unlabeled }} 条未标记</template>
      </span>
    </PageHead>

    <div v-if="tab === 'active'">
    <!-- 当前告警：按应用 -->
    <div v-if="!apps.length" class="card" style="padding:26px 16px;text-align:center">
      <div style="font-size:13px;font-weight:500">当前没有告警</div>
      <p class="tiny" style="margin-top:6px">
        alertd 在运行，规则已加载；没有事件说明指标都在阈值内。
        最近一次评估的结果会在下面「最近事件」里出现。
      </p>
    </div>

    <div v-for="a in apps" :key="a.app_id || '_unlabeled'" class="card" style="margin-bottom:10px">
      <div style="display:flex;align-items:center;gap:10px;padding:12px 16px;cursor:pointer"
           @click="expanded = expanded === a.app_id ? '' : a.app_id">
        <div style="flex:1;min-width:0">
          <div class="cell-main" style="display:flex;align-items:center;gap:8px">
            <span class="mono">{{ a.app_id || '未标记应用' }}</span>
            <span v-if="a.app_tier" class="pill" :class="a.app_tier === 'P0' ? 'bad' : a.app_tier === 'P1' ? 'warn' : 'idle'">{{ a.app_tier }}</span>
            <span v-if="a.app_owner" class="tiny">· {{ a.app_owner }}</span>
          </div>
          <div class="cell-sub">
            <span v-for="s in a.services" :key="s" class="capchip" style="margin-right:4px">{{ s }}</span>
            <span v-if="!a.services.length" class="tiny">—</span>
          </div>
        </div>
        <div style="display:flex;align-items:center;gap:10px;flex:0 0 auto">
          <span v-for="t in a.tickets" :key="t" class="pill run">{{ t }}</span>
          <span class="pill bad">{{ a.firing }} 条告警</span>
          <span class="tiny">{{ expanded === a.app_id ? '收起' : '展开' }}</span>
        </div>
      </div>

      <table v-if="expanded === a.app_id" style="border-top:1px solid var(--border)">
        <thead>
          <tr><th>规则</th><th style="width:130px">对象</th><th style="width:90px">触发值</th><th style="width:150px">开始</th><th style="width:110px">业务组</th><th style="width:70px"></th></tr>
        </thead>
        <tbody>
          <tr v-for="x in detailOf(a.app_id)" :key="x.fingerprint">
            <td><div class="cell-main" style="font-size:12px">{{ x.rule_name || x.rule_id }}</div>
              <div class="cell-sub">{{ x.labels?.summary || x.labels?.name || '' }}</div></td>
            <td class="mono dim" style="font-size:11px">{{ x.target || '—' }}</td>
            <td class="mono">{{ x.value.toFixed(2) }}</td>
            <td class="mono dim" style="font-size:11px">{{ x.firing_since }}</td>
            <td class="dim">{{ x.busi_group_id }}</td>
            <td style="text-align:right">
              <span v-if="isSilenced(x)" class="pill idle" style="margin-right:6px" title="命中静默，不会建单">已静默</span>
              <button v-else class="btn ghost sm" @click="openSilence(x)">静默</button>
            </td>
          </tr>
        </tbody>
      </table>
    </div>

    <!-- 最近事件 -->
    <div class="card" style="margin-top:12px">
      <div class="sec"><h2>最近事件</h2><span class="tiny">firing / resolved，最近 50 条</span></div>
      <table>
        <thead><tr><th style="width:150px">时间</th><th style="width:80px">状态</th><th style="width:110px">应用</th><th>规则</th><th style="width:130px">对象</th></tr></thead>
        <tbody>
          <tr v-for="(e, i) in recent" :key="i">
            <td class="mono dim" style="font-size:11px">{{ e.at }}</td>
            <td><span class="pill" :class="e.status === 'firing' ? 'bad' : 'ok'">{{ e.status === 'firing' ? '触发' : '恢复' }}</span></td>
            <td class="mono dim" style="font-size:11px">{{ e.app_id || '—' }}</td>
            <td>
              <div class="cell-main" style="font-size:12px">{{ e.rule_name || e.rule_id }}</div>
              <div class="cell-sub mono" v-if="e.rule_id && e.rule_name" style="font-size:10px">{{ e.rule_id }}</div>
            </td>
            <td class="mono dim" style="font-size:11px">{{ e.target || '—' }}</td>
          </tr>
          <tr v-if="!recent.length && !loading"><td colspan="5"><div class="empty">还没有任何告警事件。</div></td></tr>
        </tbody>
      </table>
    </div>
    </div>

    <!-- 规则 -->
    <div v-if="tab === 'rules'">
      <PageHead title="告警规则" sub="来自 gitops 的 alertd-rules ConfigMap；改规则走 PR，alertd 60 秒内热加载">
        <select v-model="groupFilter" class="tiny" style="padding:4px 8px">
          <option value="">全部业务组</option>
          <option v-for="g in [...new Set(rules.map(r => r.busi_group))]" :key="g" :value="g">{{ g }}</option>
        </select>
      </PageHead>

      <div v-for="g in ruleGroupNames" :key="g" class="card" style="margin-bottom:12px">
        <div class="sec"><h2>{{ g }}</h2><span class="tiny">{{ ruleGroups[g].length }} 条</span></div>
        <table>
          <thead><tr><th>规则</th><th style="width:70px">级别</th><th style="width:70px">for</th><th style="width:80px">数据源</th><th style="width:70px">状态</th></tr></thead>
          <tbody>
            <template v-for="r in ruleGroups[g]" :key="r.id">
              <tr style="cursor:pointer" @click="openExpr = openExpr === r.id ? '' : r.id">
                <td>
                  <div class="cell-main">{{ r.name || r.id }}</div>
                  <div class="cell-sub" v-if="r.summary">{{ r.summary }}</div>
                </td>
                <td><span class="pill" :class="r.severity === 'S1' ? 'bad' : r.severity === 'S2' ? 'warn' : 'idle'">{{ r.severity }}</span></td>
                <td class="mono dim">{{ r.for_sec ? r.for_sec + 's' : '—' }}</td>
                <td class="dim">{{ r.datasource || 'vm' }}</td>
                <td><span class="pill" :class="r.enabled ? 'ok' : 'idle'">{{ r.enabled ? '启用' : '停用' }}</span></td>
              </tr>
              <tr v-if="openExpr === r.id">
                <td colspan="5" style="background:var(--bg-2,#FAF9F7)">
                  <pre class="mono" style="margin:0;font-size:11.5px;white-space:pre-wrap">{{ r.expr }}</pre>
                  <div class="tiny" style="margin-top:4px">id={{ r.id }}</div>
                </td>
              </tr>
            </template>
          </tbody>
        </table>
      </div>

      <div v-if="!rules.length" class="card" style="padding:16px">
        <div style="font-size:13px">没有读到规则</div>
        <p class="tiny" style="margin-top:6px">
          core 需要挂载 alertd-rules ConfigMap 到 /etc/alerts。如果 ConfigMap 不存在，这里会是空的。
        </p>
      </div>
    </div>

    <!-- 静默 -->
    <div v-if="tab === 'silences'">
      <PageHead title="告警静默" sub="命中静默的告警只记事件、不建单；到期自动失效">
        <button class="btn ghost sm" @click="loadSilences">刷新</button>
      </PageHead>

      <div class="card">
        <table>
          <thead>
            <tr><th style="width:90px">状态</th><th>规则模式</th><th style="width:110px">团队</th><th style="width:150px">标签</th><th style="width:160px">到期</th><th>原因</th><th style="width:110px">创建人</th><th style="width:80px"></th></tr>
          </thead>
          <tbody>
            <tr v-for="sn in silences" :key="sn.id" :class="{ umuted: !sn.active }">
              <td><span class="pill" :class="sn.active ? 'run' : 'idle'">{{ sn.active ? '生效中' : '已过期' }}</span></td>
              <td class="mono" style="font-size:11.5px">{{ sn.rule_pattern || '（不限）' }}</td>
              <td class="dim">{{ sn.team || '—' }}</td>
              <td class="mono dim" style="font-size:11px">{{ sn.label_key ? sn.label_key + '=' + sn.label_value : '—' }}</td>
              <td class="dim mono" style="font-size:11px">{{ fmtTime(sn.ends_at) }}</td>
              <td class="dim" style="font-size:12px">{{ sn.reason || '—' }}</td>
              <td class="dim" style="font-size:11.5px">{{ sn.created_by }}</td>
              <td style="text-align:right">
                <button v-if="sn.active" class="btn ghost sm" @click="removeSilence(sn)">解除</button>
              </td>
            </tr>
            <tr v-if="!silences.length"><td colspan="8"><div class="empty">没有静默规则。</div></td></tr>
          </tbody>
        </table>
      </div>
    </div>

    <!-- 建静默弹窗 -->
    <div v-if="silenceFor" class="modal-bg" @click.self="silenceFor = null">
      <div class="modal">
        <h3>静默告警</h3>
        <div class="mb">
          <div class="fld">
            <label>规则</label>
            <div class="mono" style="font-size:12px;padding:6px 0">{{ silenceFor.rule_name || silenceFor.rule_id }}</div>
          </div>
          <div class="fld">
            <label>团队</label>
            <div class="dim" style="font-size:12px;padding:2px 0">{{ silenceFor.busi_group_id || '（不限）' }}</div>
          </div>
          <div class="fld">
            <label>时长</label>
            <select v-model="silenceForm.duration">
              <option value="1h">1 小时</option>
              <option value="4h">4 小时</option>
              <option value="24h">24 小时</option>
              <option value="7d">7 天</option>
            </select>
          </div>
          <div class="fld">
            <label>原因（给自己和别人留个交代）</label>
            <input v-model="silenceForm.reason" placeholder="如：正在发布 serving v2，5xx 预期内" />
          </div>
          <p class="tiny">命中范围内同名规则的告警不再建单，但事件仍记录；到期自动失效。</p>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="silenceFor = null">取消</button>
          <button class="btn sm" @click="submitSilence">静默</button>
        </div>
      </div>
    </div>
  </div>
</template>
