<script setup>
/**
 * 发布单详情页（对齐原型 docs/prd/design/release-preview.html 的详情视图）：
 *   顶栏 ← 返回 / 单号 + 状态 / 版本模式 / 应用与生效文件 / commit
 *   左列：组件版本（多组件）、发布进度链（4 步）、准出判据（L4）、事件、执行记录
 *   右列：操作（放行/审批/判据/回滚/重试）、两侧当前、审批记录
 *
 * 数据来自 /api/v1/releases/{id}（order + app + events + executions）与 /api/v1/delivery/sides。
 * 所有 action 都 emit 给父组件去调接口。
 */
import { computed, onBeforeUnmount, onMounted, ref } from 'vue';

const props = defineProps({
  detail: { type: Object, required: true },
  sides: { type: Object, default: null },
  caps: { type: Object, default: () => ({ create: false, approve: false, rollback: false }) },
  busy: { type: Boolean, default: false },
});
const emit = defineEmits(['back', 'act']);

const order = computed(() => props.detail.order || {});
const app = computed(() => props.detail.app || null);
const events = computed(() => props.detail.events || []);
const executions = computed(() => props.detail.executions || []);
const comps = computed(() => order.value.components || []);

const STATE_TXT = {
  draft: '草稿', pending_approval: '待审批', approved: '已批准', promoting_next: '升小流量侧',
  observing: '观察中', promoting_main: '放行升主侧', succeeded: '已成功', failed: '已失败',
  rolling_back: '回滚中', rolled_back: '已回滚', cancelled: '已取消',
};
const STATE_CLS = {
  draft: 'idle', pending_approval: 'warn', approved: 'warn', promoting_next: 'run',
  observing: 'warn', promoting_main: 'run', succeeded: 'ok', failed: 'bad',
  rolling_back: 'warn', rolled_back: 'idle', cancelled: 'idle',
};
const state = computed(() => order.value.state);
const stateTxt = computed(() => STATE_TXT[state.value] || state.value);
const stateCls = computed(() => STATE_CLS[state.value] || 'idle');
const commit7 = computed(() => (order.value.commitSha || '').slice(0, 7));
const rollback7 = computed(() => (order.value.rollbackCommit || '').slice(0, 7));
const verTxt = computed(() => order.value.versionLabel || '—');
// 单侧应用（无 next 侧，ADR 0008）：side 两字段空 → 流程 approved → promoting_main → succeeded，
// 界面只画主侧一段：不显示小流量侧、观察窗、L4 判据。
const singleSide = computed(() => {
  const a = app.value;
  if (!a || a.versionMode === 'independent') return false;
  return !(a.sides?.next?.key || a.sides?.next?.argoApp);
});
// 后端时间串是 'YYYY-MM-DD HH:MM'（UTC，DB 会话时区）；显式按 UTC 解析，避免和本地时区混
function parseUTC(s) {
  const m = /^(\d{4})-(\d{2})-(\d{2})[ T](\d{2}):(\d{2})/.exec(s || '');
  return m ? Date.UTC(+m[1], +m[2] - 1, +m[3], +m[4], +m[5]) : NaN;
}

// 观察窗进度条（对齐原型 .win）：起点 = 进入观察窗（next_converged 事件）的时刻，终点 = observingUntil；
// 没事件时按默认 30 分钟兜底。每 10s 走一次（观察窗是分钟级）。
const nowMs = ref(Date.now());
let obsTick = null;
onMounted(() => { obsTick = setInterval(() => { nowMs.value = Date.now(); }, 10000); });
onBeforeUnmount(() => { if (obsTick) clearInterval(obsTick); });

const obsWindow = computed(() => {
  const until = parseUTC(order.value.observingUntil);
  const ev = [...events.value].reverse().find((e) => e.action === 'next_converged');
  const fromEv = ev ? parseUTC(ev.at) : NaN;
  const start = Number.isNaN(fromEv) ? (Number.isNaN(until) ? NaN : until - 30 * 60 * 1000) : fromEv;
  if (Number.isNaN(until) || Number.isNaN(start) || until <= start) return null;
  return { start, until, total: until - start };
});
const obsPct = computed(() => {
  const s = state.value;
  if (['promoting_main', 'succeeded', 'rolling_back', 'rolled_back'].includes(s)) return 100;
  if (s === 'failed') return (order.value.currentLeg || 'next') === 'main' ? 100 : 0;
  if (s !== 'observing') return 0;
  const w = obsWindow.value;
  if (!w) return 0;
  return Math.max(0, Math.min(100, ((nowMs.value - w.start) / w.total) * 100));
});
const obsOver = computed(() => {
  const s = state.value;
  if (['promoting_main', 'succeeded', 'rolling_back', 'rolled_back'].includes(s)) return true;
  if (s === 'failed') return (order.value.currentLeg || 'next') === 'main';
  return s === 'observing' && !!obsWindow.value && nowMs.value >= obsWindow.value.until;
});
const obsLeftTxt = computed(() => {
  const s = state.value;
  if (s === 'observing') {
    const w = obsWindow.value;
    if (!w) return '—';
    const left = w.until - nowMs.value;
    if (left <= 0) return '到点可放行';
    return `剩 ${Math.ceil(left / 60000)} 分`;
  }
  if (s === 'promoting_main' || s === 'succeeded') return '已完成';
  if (s === 'rolling_back' || s === 'rolled_back') return '已回滚';
  if (s === 'failed') return (order.value.currentLeg || 'next') === 'main' ? '已完成' : '未完成';
  return '—';
});
const obsReached = computed(() => !!obsWindow.value && nowMs.value >= obsWindow.value.until);
// 放行闸门：PASS 可放行；FAIL / INCONCLUSIVE 禁止（只能重判或回滚）；
// L4 自动判据未接入前：观察窗到点后审批人可直接放行（verdict 可留空，审批人确认即闸门）。
const releaseReady = computed(() => {
  const v = order.value.verdict;
  if (v === 'PASS') return true;
  if (v === 'FAIL' || v === 'INCONCLUSIVE') return false;
  return obsReached.value;
});
const releaseHint = computed(() => {
  const v = order.value.verdict;
  if (v === 'PASS') return '判据 PASS · 放行后只调 sync 主侧（不新 commit）';
  if (v === 'FAIL') return '判据 FAIL · 不放行主侧，只能回滚或重判';
  if (v === 'INCONCLUSIVE') return '判据 INCONCLUSIVE 不算通过 · 需重判 PASS 才可放行（或回滚）';
  if (obsReached.value) return '观察窗已到点 · 审批人确认即可直接放行（判据未判）';
  return '等待观察窗到点后可放行（判据未接入，未判可按审批人确认直接放行）';
});
const stepText = computed(() => {
  const s = state.value;
  if (singleSide.value) {
    // 单侧：2 步（建单 / 主侧发布）
    if (['succeeded', 'failed', 'rolled_back'].includes(s)) return '第 2 / 2 步';
    if (['promoting_main', 'rolling_back', 'cancelled'].includes(s)) return '第 2 / 2 步';
    return '第 1 / 2 步';
  }
  if (['succeeded', 'failed', 'rolled_back'].includes(s)) return '第 4 / 4 步';
  if (s === 'observing') return '第 3 / 4 步';
  if (['promoting_next', 'promoting_main', 'rolling_back', 'cancelled'].includes(s)) return '第 2 / 4 步';
  return '第 1 / 4 步';
});

// 进度链节点状态：cur | done | todo
function nodeCls(n) {
  const s = state.value;
  const leg = order.value.currentLeg || 'next';
  if (singleSide.value) {
    // 单侧：只有两步（1 建单 / 2 主侧发布）
    if (s === 'draft' || s === 'pending_approval' || s === 'cancelled') return n === 1 ? 'cur' : 'todo';
    if (s === 'approved') return n === 1 ? 'done' : n === 2 ? 'cur' : 'todo';
    if (s === 'promoting_main') return n === 1 ? 'done' : n === 2 ? 'cur' : 'todo';
    if (s === 'succeeded') return 'done';
    if (s === 'failed') return n === 1 ? 'done' : n === 2 ? 'cur' : 'done';
    if (s === 'rolling_back') return n === 2 ? 'cur' : 'done';
    if (s === 'rolled_back') return n === 1 ? 'done' : 'todo';
    return 'todo';
  }
  if (s === 'draft' || s === 'pending_approval' || s === 'cancelled') return n === 1 ? 'cur' : 'todo';
  if (s === 'approved') return n === 1 ? 'done' : n === 2 ? 'cur' : 'todo';
  if (s === 'promoting_next') return n === 1 ? 'done' : n === 2 ? 'cur' : 'todo';
  if (s === 'observing') return n < 3 ? 'done' : n === 3 ? 'cur' : 'todo';
  if (s === 'promoting_main') return n < 4 ? 'done' : 'cur';
  if (s === 'succeeded') return 'done';
  if (s === 'failed') return leg === 'next' ? (n === 1 ? 'done' : n === 2 ? 'cur' : 'todo') : (n === 4 ? 'cur' : 'done');
  if (s === 'rolling_back') return n <= 2 ? 'done' : 'cur';
  if (s === 'rolled_back') return n <= 2 ? 'done' : n === 3 ? 'cur' : 'todo';
  return 'todo';
}
const n1Pill = computed(() => {
  const s = state.value;
  if (s === 'draft') return ['idle', '草稿'];
  if (s === 'pending_approval') return ['warn', '待审批'];
  if (s === 'cancelled') return ['idle', '已取消'];
  return ['ok', '已批准'];
});
const n2Pill = computed(() => {
  const s = state.value;
  if (singleSide.value) {
    if (['draft', 'pending_approval'].includes(s)) return ['idle', '未开始'];
    if (s === 'approved') return ['idle', '待开始'];
    if (s === 'promoting_main') return ['run', '执行中'];
    if (s === 'failed') return ['bad', '失败'];
    if (s === 'rolling_back') return ['warn', '回滚中'];
    if (s === 'rolled_back') return ['idle', '已回滚'];
    if (s === 'cancelled') return ['idle', '未开始'];
    return ['ok', '已同步'];
  }
  if (['draft', 'pending_approval'].includes(s)) return ['idle', '未开始'];
  if (s === 'approved') return ['idle', '待开始'];
  if (s === 'promoting_next') return ['run', '执行中'];
  if (s === 'failed' && (order.value.currentLeg || 'next') !== 'main') return ['bad', '失败'];
  if (s === 'rolled_back') return ['idle', '已回滚'];
  if (s === 'rolling_back') return ['warn', '回滚中'];
  if (s === 'cancelled') return ['idle', '未开始'];
  return ['ok', '已同步'];
});
const n3Pill = computed(() => {
  const s = state.value;
  if (['draft', 'pending_approval', 'approved', 'promoting_next', 'cancelled'].includes(s)) return ['idle', '未开始'];
  if (s === 'observing') return ['warn', '观察中'];
  if (s === 'rolled_back') return ['idle', '已回滚'];
  if (s === 'failed' && (order.value.currentLeg || 'next') === 'main') return ['bad', '判据 FAIL'];
  if (s === 'failed' && state.value === 'failed' && order.value.verdict === 'FAIL') return ['bad', '判据 FAIL'];
  return ['ok', '已完成'];
});
const n4Pill = computed(() => {
  const s = state.value;
  if (s === 'promoting_main') return ['run', '放行中'];
  if (s === 'succeeded') return ['ok', '已放行'];
  if (s === 'failed' && (order.value.currentLeg || 'next') === 'main') return ['bad', '失败'];
  if (s === 'rolling_back') return ['warn', '回滚中'];
  if (s === 'rolled_back') return ['idle', '已回滚'];
  return ['idle', '未开始'];
});
const nextApp = computed(() => app.value?.sides?.next?.argoApp || '—');
const mainApp = computed(() => app.value?.sides?.main?.argoApp || '—');

const EV_META = {
  create: ['建单', 'brand'], submit: ['提交审批', 'brand'], approve: ['批准', 'ok'], reject: ['驳回', 'warn'],
  cancel: ['取消', 'warn'], start: ['升小流量侧 · 执行器', 'brand'], next_converged: ['sync 小流量侧 → 收敛 · 系统', 'ok'],
  release: ['放行升主侧 · 审批人', 'ok'], main_converged: ['sync 主侧 → 收敛 · 系统', 'ok'],
  judge: ['判据判定 · 人工', 'brand'], verdict_fail: ['判据 FAIL · 系统', 'bad'],
  retry_next: ['重试（next）· 执行器', 'brand'], retry_main: ['重试（main）· 执行器', 'brand'],
  rollback: ['回滚 · 执行器', 'warn'], rollback_done: ['回滚完成 · 系统', 'ok'], fail: ['执行失败 · 系统', 'bad'],
};
function evMeta(a) {
  if (a === 'start' && singleSide.value) return ['发布主侧 · 执行器', 'brand'];
  return EV_META[a] || [a, 'brand'];
}
function evTitle(e) { return `${evMeta(e.action)[0]}${e.actor ? ' · ' + e.actor : ''}`; }
function evSub(e) {
  if (e.comment) return e.comment;
  switch (e.action) {
    case 'create': return `锁定版本组合 ${verTxt.value}`;
    case 'start': return singleSide.value
      ? `一次 commit ${commit7.value ? '…' : ''} 写主侧 key（main）并 push`
      : `一次 commit ${commit7.value ? '…' : ''} 写两侧 key（next+main）并 push`;
    case 'next_converged': return `sync 小流量侧 → 收敛（Synced / Healthy）· revision ${verTxt.value}`;
    case 'release': return '放行 → 调 sync 主侧（不新 commit）';
    case 'main_converged': return `sync 主侧 → 收敛（Synced / Healthy）· revision ${verTxt.value}`;
    case 'rollback': return `回滚 commit ${rollback7.value || '—'}（恢复本单写过的 key）`;
    case 'judge': return `判据：${order.value.verdict || '—'}`;
    case 'verdict_fail': return '判据 FAIL → 不放行主侧，只能回滚';
    case 'fail': return e.detail?.error || '执行失败';
    default: return '';
  }
}

const verdictCls = computed(() => {
  const v = order.value.verdict;
  if (v === 'PASS') return 'ok';
  if (v === 'FAIL') return 'bad';
  if (v === 'INCONCLUSIVE') return 'warn';
  return 'warn';
});
const verdictNote = computed(() => {
  const v = order.value.verdict;
  if (v === 'PASS') return '结论：PASS · 可放行升主侧';
  if (v === 'FAIL') return '结论：FAIL · 不放行升主侧，只能回滚';
  if (v === 'INCONCLUSIVE') return '结论：INCONCLUSIVE · 样本量不足不算通过，单停在观察中，可重判';
  return '结论：未判（审批人用右侧「判据 PASS/INCONCLUSIVE/FAIL」记录）';
});

const sideRows = computed(() => {
  const compsSide = props.sides?.components || [];
  if (!compsSide.length) return [];
  const rows = [];
  for (const c of compsSide) {
    rows.push({
      id: `${c.component}-main`, label: '主侧', comp: c.component, app: c.main.argoApp || '—',
      ver: c.main.synced || c.main.target || '—', target: c.main.target || '', weight: '90%',
    });
    if (c.next.key || c.next.argoApp) {
      rows.push({
        id: `${c.component}-next`, label: '小流量侧', comp: c.component, app: c.next.argoApp || '—',
        ver: c.next.synced || c.next.target || '—', target: c.next.target || '', weight: '10%',
      });
    }
  }
  return rows;
});

function doAct(name, payload) {
  if (name === 'rollback' && !window.confirm('确认回滚本次发布？（一次回滚 commit 恢复本单写过的 key，并只 sync 已同步过的侧）')) return;
  emit('act', name, payload || {});
}
</script>

<template>
  <div>
    <div class="pagehead">
      <div style="display: flex; align-items: center; gap: 10px; flex-wrap: wrap">
        <button class="btn ghost sm" @click="$emit('back')">← 返回</button>
        <h1 style="font-size: var(--fs-h1); font-weight: 600; display: flex; align-items: center; gap: 8px">
          {{ order.id }}
          <span class="pill" :class="stateCls">{{ stateTxt }}</span>
          <span class="pill idle">{{ order.versionMode }} · {{ comps.length > 1 ? comps.length + ' 组件' : '单组件' }}</span>
        </h1>
      </div>
      <div class="acts">
        <span class="tiny">{{ app?.id }} · {{ app?.name }} · {{ app?.repo?.file || '—' }}</span>
        <span v-if="commit7" class="tag">commit {{ commit7 }}</span>
      </div>
    </div>

    <div class="detail">
      <div class="dmain">
        <!-- 多组件版本 -->
        <div v-if="comps.length > 1" class="card" style="margin-bottom: 14px">
          <div class="sec">
            <h2>本单组件（{{ order.versionMode === 'locked' ? '整组锁定' : '各自独立晋级' }}）</h2>
            <span class="tiny">{{ order.versionMode === 'locked' ? '全部组件写进同一个 commit；整组一次放行' : '每个组件有自己的生效 key 与 commit' }}</span>
          </div>
          <div class="tablewrap">
            <table>
              <thead><tr><th style="width: 120px">组件</th><th>本单版本</th><th>digest</th><th style="width: 160px">本单状态</th></tr></thead>
              <tbody>
                <tr v-for="c in comps" :key="c.component">
                  <td class="mono">{{ c.component }}</td>
                  <td class="mono"><b>{{ c.version }}</b></td>
                  <td class="mono tiny dim">{{ c.digest || '—' }}</td>
                  <td><span class="pill" :class="STATE_CLS[c.state] || 'idle'">{{ STATE_TXT[c.state] || c.state || '—' }}</span></td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>

        <!-- 发布进度链 -->
        <div class="card">
          <div class="sec"><h2>发布进度</h2><span class="tiny">{{ stepText }}</span></div>
          <div class="chain">
            <div class="ch-node" :class="nodeCls(1)">
              <div class="ch-k">1 · 建单</div>
              <div class="ch-v">{{ verTxt }}</div>
              <div class="ch-d">{{ order.id }} · {{ order.createdBy }} · {{ order.createdAt }}</div>
              <div class="ch-b"><span class="pill" :class="n1Pill[0]">{{ n1Pill[1] }}</span></div>
            </div>
            <div class="ch-arrow">→</div>
            <div class="ch-node" :class="nodeCls(2)">
              <div class="ch-k">{{ singleSide ? '2 · 发布主侧' : '2 · 升小流量侧' }}</div>
              <div class="ch-v">{{ singleSide ? `main → ${verTxt}` : `next → ${verTxt}` }}</div>
              <div class="ch-d">
                <template v-if="['draft', 'pending_approval', 'approved', 'cancelled'].includes(state)">未发起</template>
                <template v-else>
                  一次 commit <code class="mono">{{ commit7 || '—' }}</code>（{{ singleSide ? 'main' : 'next+main' }}）<br />
                  sync <code class="mono">{{ singleSide ? mainApp : nextApp }}</code>
                </template>
              </div>
              <div class="ch-b"><span class="pill" :class="n2Pill[0]">{{ n2Pill[1] }}</span></div>
            </div>
            <template v-if="!singleSide">
              <div class="ch-arrow">→</div>
              <div class="ch-node" :class="nodeCls(3)">
                <div class="ch-k">3 · 观察窗</div>
                <div class="ch-v">{{ obsLeftTxt }}</div>
                <div class="ch-d">
                  <div class="win" :class="{ over: obsOver }"><i :style="{ width: obsPct + '%' }"></i></div>
                  ≥ 30 分钟 · 到点后可放行<br /><span class="tiny">截止 {{ order.observingUntil || '—' }} · 判据：{{ order.verdict || '未判' }}</span>
                </div>
                <div class="ch-b"><span class="pill" :class="n3Pill[0]">{{ n3Pill[1] }}</span></div>
              </div>
              <div class="ch-arrow">→</div>
              <div class="ch-node" :class="nodeCls(4)">
                <div class="ch-k">4 · 放行升主侧</div>
                <div class="ch-v">main → {{ verTxt }}</div>
                <div class="ch-d">人工放行 · 唯一闸门 · 调 sync 主侧（不新 commit）<br /><code class="mono">{{ mainApp }}</code></div>
                <div class="ch-b"><span class="pill" :class="n4Pill[0]">{{ n4Pill[1] }}</span></div>
              </div>
            </template>
          </div>
        </div>

        <!-- 准出判据 L4（单侧应用没有观察窗/判据） -->
        <div v-if="!singleSide" class="card" style="margin-top: 14px">
          <div class="sec"><h2>准出判据（L4）</h2><span class="tiny">只读平台告警规则状态，平台不比阈值</span></div>
          <div class="crit">
            <span class="c-n" :class="verdictCls"></span>
            <span class="c-t">L4 准出判据</span>
            <span class="c-v">{{ order.verdict || '未判' }}</span>
          </div>
          <div class="note" :class="order.verdict === 'PASS' ? 'ok' : order.verdict === 'FAIL' ? 'danger' : 'warn'" style="margin: 10px 16px 14px">
            {{ verdictNote }}
            <template v-if="order.verdict === 'INCONCLUSIVE'">；样本不足不算通过（10% 流量下样本涨得慢）</template>
            <div class="tiny" style="margin-top: 4px">自动读平台告警规则状态与样本量待接入 —— 当前由审批人在右侧按钮人工记录判定。</div>
          </div>
        </div>

        <!-- 事件 -->
        <div class="card" style="margin-top: 14px">
          <div class="sec"><h2>事件</h2><span class="tiny">每一步操作留痕：谁、何时、哪条 git commit</span></div>
          <div v-if="events.length">
            <div v-for="e in events" :key="e.id" class="evt">
              <span class="e-dot" :class="evMeta(e.action)[1]"></span>
              <div class="e-b">
                <div class="e-t">{{ evTitle(e) }}</div>
                <div v-if="evSub(e)" class="e-s">{{ evSub(e) }}</div>
              </div>
              <span class="e-at">{{ e.at }}</span>
            </div>
          </div>
          <div v-else class="tiny" style="padding: 12px 16px">暂无事件</div>
        </div>

        <!-- 执行记录 -->
        <div v-if="executions.length" class="card" style="margin-top: 14px">
          <div class="sec"><h2>执行记录</h2><span class="tiny">release_executions（一次发布 = 1 次 commit + 2 次 sync）</span></div>
          <div class="tablewrap">
            <table>
              <thead><tr><th>action</th><th>状态</th><th>commit</th><th>Argo CD 应用</th><th>revision</th><th>health</th><th>message</th></tr></thead>
              <tbody>
                <tr v-for="x in executions" :key="x.id">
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
        </div>
      </div>

      <!-- 右列 -->
      <div class="dside">
        <!-- 操作 -->
        <div class="card">
          <div class="sec"><h2>操作</h2></div>
          <div style="padding: 14px 16px">
            <template v-if="state === 'draft'">
              <div class="approve neutral">
                <div class="a-b"><b>提交审批</b><span>草稿 → 待审批（跑 L3 门禁）</span></div>
                <button v-if="caps.create" class="btn" :disabled="busy" @click="doAct('submit')">提交</button>
              </div>
              <div class="foot">
                <button v-if="caps.create" class="btn ghost sm" :disabled="busy" @click="doAct('cancel')">取消草稿</button>
              </div>
            </template>

            <template v-else-if="state === 'pending_approval'">
              <div class="approve">
                <div class="a-b"><b>审批</b><span>批准后才会开始升小流量侧</span></div>
                <button v-if="caps.approve" class="btn" :disabled="busy" @click="doAct('approve')">批准</button>
              </div>
              <div class="foot">
                <button v-if="caps.approve" class="btn ghost sm" :disabled="busy" @click="doAct('reject')">驳回</button>
                <button v-if="caps.create" class="btn ghost sm" :disabled="busy" @click="doAct('cancel')">取消</button>
              </div>
            </template>

            <template v-else-if="state === 'approved'">
              <div class="approve">
                <div class="a-b"><b>开始发布</b><span>{{ singleSide ? '一次 commit 只写 main key → sync 主侧（无小流量侧/观察窗）' : '一次 commit 写 next+main 两侧 key → sync 小流量侧' }}</span></div>
                <button v-if="caps.create" class="btn" :disabled="busy" @click="doAct('start')">开始</button>
              </div>
              <div class="foot">
                <button v-if="caps.create" class="btn ghost sm" :disabled="busy" @click="doAct('cancel')">取消</button>
              </div>
            </template>

            <template v-else-if="state === 'observing'">
              <div class="approve">
                <div class="a-b">
                  <b>放行升主侧</b>
                  <span>{{ releaseHint }}</span>
                </div>
                <button v-if="caps.approve" class="btn" :disabled="busy || !releaseReady" @click="doAct('release')">放行</button>
              </div>
              <div class="foot">
                <button v-if="caps.approve" class="btn ghost sm" :disabled="busy" @click="doAct('judge', { verdict: 'PASS' })">判据 PASS</button>
                <button v-if="caps.approve" class="btn ghost sm" :disabled="busy" @click="doAct('judge', { verdict: 'INCONCLUSIVE' })">判据 INCONCLUSIVE</button>
                <button v-if="caps.approve" class="btn ghost sm" :disabled="busy" @click="doAct('judge', { verdict: 'FAIL' })">判据 FAIL</button>
                <button v-if="caps.rollback" class="btn danger sm" :disabled="busy" @click="doAct('rollback')">回滚小流量侧</button>
              </div>
              <div class="note">
                关闭自动同步：一次 commit 写两侧 key，两次 sync 分两次生效（先 next、放行后 main）。
                观察期回滚 = 回滚 commit 恢复两侧 key + 只 sync 小流量侧（主侧不动），故障半径锁死在 10%。
              </div>
            </template>

            <template v-else-if="state === 'failed'">
              <div class="approve warnbox">
                <div class="a-b"><b>已失败</b><span>可重试（不重写 git，只重新调 sync）或回滚</span></div>
                <button v-if="caps.create" class="btn" :disabled="busy" @click="doAct('retry')">重试</button>
              </div>
              <div class="foot">
                <button v-if="caps.rollback" class="btn danger sm" :disabled="busy" @click="doAct('rollback')">回滚</button>
              </div>
              <div class="note danger">失败原因见事件/执行记录；若 commit 已成功，重试不会重复写 git。</div>
            </template>

            <template v-else-if="state === 'succeeded' || state === 'promoting_main' || state === 'rolling_back'">
              <div class="approve neutral">
                <div class="a-b">
                  <b>{{ state === 'succeeded' ? '已成功' : state === 'promoting_main' ? '等待主侧收敛' : '回滚中' }}</b>
                  <span>{{ state === 'succeeded' ? (singleSide ? '本单已完成：主侧已同步到目标版本' : '本单已完成：next 与 main 两侧均已同步到目标版本') : '等待 Argo CD 收敛 / 回滚完成' }}</span>
                </div>
              </div>
              <div v-if="state === 'succeeded' && caps.rollback" class="foot">
                <button class="btn danger sm" :disabled="busy" @click="doAct('rollback')">{{ singleSide ? '回滚本次发布（主侧）' : '回滚本次发布（两侧都退）' }}</button>
              </div>
            </template>

            <div v-else class="tiny">当前状态 {{ state }} 无可用操作。</div>
          </div>
        </div>

        <!-- 两侧当前 -->
        <div class="card" style="margin-top: 14px">
          <div class="sec"><h2>{{ singleSide ? '主侧当前' : '两侧当前' }}</h2></div>
          <div style="padding: 6px 16px 14px">
            <div v-if="!sideRows.length" class="tiny">两侧版本暂不可用（读 gitops / Argo CD 失败或未连接）</div>
            <table v-else class="sides-t">
              <tbody>
                <tr v-for="r in sideRows" :key="r.id">
                  <td>
                    <b>{{ r.label }}</b>
                    <span v-if="comps.length > 1" class="tag" style="margin-left: 4px">{{ r.comp }}</span>
                    <div class="tiny mono dim">{{ r.app }}</div>
                  </td>
                  <td class="mono" style="text-align: right; font-size: 15px">
                    {{ r.ver }}
                    <div v-if="r.target && r.target !== r.ver" class="tiny dim">目标 {{ r.target }}</div>
                  </td>
                  <td class="mono tiny" style="text-align: right; width: 44px">{{ r.weight }}</td>
                </tr>
              </tbody>
            </table>
            <div class="note">权重是 git 常量，发布动作不改它。目标版本读 git key；已同步版本读 Argo CD <code class="mono">sync.revision</code>。</div>
          </div>
        </div>

        <!-- 审批记录 -->
        <div class="card" style="margin-top: 14px">
          <div class="sec"><h2>审批记录</h2></div>
          <div style="padding: 6px 16px 12px" class="tiny">
            <div>批准人：{{ order.approvedBy || (state === 'pending_approval' ? '待审批' : '—') }}</div>
            <div>建单人：{{ order.createdBy }} · {{ order.createdAt }}</div>
            <div v-if="order.observingUntil">观察窗截止：{{ order.observingUntil }}</div>
            <div class="note">操作人是 ops-hub 登录用户，git commit 的 author 记为操作人、committer 为 ops-hub 执行账号。</div>
          </div>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.detail { display: flex; gap: 14px; align-items: flex-start; }
.detail .dmain { flex: 1; min-width: 0; }
.detail .dside { width: 340px; flex: 0 0 340px; }

.chain { display: flex; align-items: stretch; gap: 0; padding: 16px; overflow-x: auto; }
.ch-node { flex: 0 0 196px; border: 1px solid var(--border); border-radius: var(--r-md); background: var(--surface); padding: 12px 14px; position: relative; }
.ch-node.cur { border-color: var(--brand); box-shadow: 0 0 0 3px var(--brand-soft); }
.ch-node.done { border-color: var(--ok-border, var(--border)); }
.ch-arrow { flex: 0 0 44px; display: grid; place-items: center; color: var(--text-3); font-size: 16px; }
.ch-node .ch-k { font-size: 10.5px; color: var(--text-3); letter-spacing: .4px; text-transform: uppercase; }
.ch-node .ch-v { font-size: 16px; font-weight: 600; font-family: var(--mono); letter-spacing: .4px; margin: 4px 0 2px; }
.ch-node .ch-d { font-size: 10.5px; color: var(--text-3); line-height: 1.55; }
.ch-node .ch-b { margin-top: 8px; display: flex; gap: 6px; flex-wrap: wrap; }

/* 观察窗进度条（对齐原型 .win） */
.win { height: 8px; border-radius: 999px; background: var(--surface-2); border: 1px solid var(--border); overflow: hidden; margin: 8px 0 4px; }
.win > i { display: block; height: 100%; background: var(--brand); border-radius: 999px; transition: width .3s; }
.win.over > i { background: var(--ok); }

.evt { display: flex; gap: 10px; padding: 9px 16px; border-bottom: 1px solid var(--divider); font-size: 12px; }
.evt:last-child { border-bottom: 0; }
.evt .e-dot { flex: 0 0 8px; width: 8px; height: 8px; border-radius: 50%; background: var(--border-2); margin-top: 5px; }
.evt .e-dot.brand { background: var(--brand); }
.evt .e-dot.ok { background: var(--ok); }
.evt .e-dot.bad { background: var(--danger); }
.evt .e-dot.warn { background: var(--warn); }
.evt .e-b { flex: 1; min-width: 0; }
.evt .e-t { font-size: 12px; }
.evt .e-s { font-size: 10.5px; color: var(--text-3); margin-top: 1px; }
.evt .e-at { font-size: 10.5px; color: var(--text-3); font-family: var(--mono); flex: 0 0 auto; }

.crit { display: flex; align-items: center; gap: 10px; padding: 8px 16px; border-bottom: 1px solid var(--divider); font-size: 12px; }
.crit .c-n { width: 9px; height: 9px; border-radius: 50%; flex: 0 0 auto; }
.crit .c-n.ok { background: var(--ok); }
.crit .c-n.bad { background: var(--danger); }
.crit .c-n.warn { background: var(--warn); }
.crit .c-t { flex: 1; }
.crit .c-v { font-family: var(--mono); font-size: 11px; color: var(--text-2); }

.note { font-size: 10.5px; color: var(--text-3); line-height: 1.65; background: var(--surface-2); border-radius: var(--r-sm); padding: 8px 10px; margin-top: 8px; }
.note.warn { background: var(--warn-soft); color: var(--warn); border: 1px solid var(--warn-border, var(--border)); }
.note.danger { background: var(--danger-soft); color: var(--danger); border: 1px solid var(--danger-border, var(--border)); }
.note.ok { background: var(--ok-soft); color: var(--ok); border: 1px solid var(--ok-border, var(--border)); }

.approve { display: flex; align-items: center; gap: 12px; padding: 14px 16px; background: var(--ok-soft); border: 1px solid var(--ok-border, var(--border)); border-radius: var(--r-md); }
.approve.neutral { background: var(--surface-2); border-color: var(--border); }
.approve.warnbox { background: var(--warn-soft); border-color: var(--warn-border, var(--border)); }
.approve .a-b { flex: 1; font-size: 12.5px; }
.approve .a-b b { font-weight: 600; }
.approve .a-b span { display: block; font-size: 10.5px; color: var(--text-2); margin-top: 2px; }
.foot { display: flex; gap: 8px; align-items: center; margin-top: 12px; flex-wrap: wrap; }

.sides-t td { padding: 8px 4px; border-bottom: 1px solid var(--divider); vertical-align: top; }
.sides-t tr:last-child td { border-bottom: 0; }
</style>
