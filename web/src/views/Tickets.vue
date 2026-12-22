<script setup>
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import RestartBlock from '../components/RestartBlock.vue';
import StateBlock from '../components/StateBlock.vue';
import UiDrawer from '../components/UiDrawer.vue';
import { api } from '../lib/api';
import { store, toast, can } from '../lib/store';import { useEsc } from '../lib/useEsc';

const route = useRoute();
const router = useRouter();

const tickets = ref([]);
const total = ref(0);
const PAGE = 50;
const groups = ref([]);
const loading = ref(true);
const err = ref('');
const statusFilter = ref('');
const teamFilter = ref('');   // '' = 全部；否则只看该团队
const myTeams = ref([]);     // 我所属的团队
const allGroups = ref([]);   // 全部可见团队（新建工单下拉用）
let teamInit = false;        // 首次加载时把 teamFilter 默认设为我的第一个团队
let suppressWatch = false;   // init 期间设 teamFilter 不重复触发 load
const me = computed(() => store.me);
const detail = ref(null);
// incident 详情：工单挂在哪个故障实例上、同实例还有哪些单、会不会被升级
const incident = ref(null);
const incLoading = ref(false);
const incErr = ref('');
// 人工反馈（US-702 / US-105）：这张单被标过「并错了」吗、拆分/标记的弹层。
// feedback 只装这张单相关的标记 —— 全局准确率在告警页看，这里只管"这张单"。
const feedback = ref([]);
const fbBusy = ref(false);
const splitOpen = ref(false);
const splitReason = ref('');
// 并回（US-105 反向入口）：拆分后可撤销。同一块里两个方向的动作，
// 弹层也分开 —— 各自的理由文案不同（"当初为什么拆" vs "为什么改口"）。
const mergeBackOpen = ref(false);
const mergeBackReason = ref('');
// 显式目标实例 id（可选，ADR 0002 Q5 遗留项）：留空 = 平台自动选目标。
// 原实例被删（拆分记录里 id 被 FK 置空）或想并进同键的另一个实例时才需要填。
const mergeBackTarget = ref('');
const wrongOpen = ref(false);
const wrongReason = ref('');
const linkedAlerts = ref([]);
// restart 是后端下发的重启汇总（US-204）。null = 这条单没有重启类告警，
// 页面整块不显示，而不是显示"0 次"。
const restart = ref(null);
const events = ref([]);
// 根因分析：enabled=false 表示后端没配模型服务，整块不渲染。
const rcaEnabled = ref(false);
const findings = ref([]);
const rcaBusy = ref(false);
let rcaTimer = null;           // 有 pending/running 时的轮询定时器
const creating = ref(null);
const action = ref('');      // '' | 'resolve' | 'close'
const actionText = ref('');
const rootCause = ref('');   // 解决工单时填写的根因
const assignee = ref({ email: '', name: '' });   // 指派/转派的目标人
const commentText = ref('');
const busy = ref(false);

const STATUS = {
  open: { label: '待处理', cls: 'bad' },
  in_progress: { label: '处理中', cls: 'run' },
  resolved: { label: '已解决', cls: 'ok' },
  closed: { label: '已关闭', cls: 'idle' },
};
const STATUS_OPTIONS = [
  ['', '全部状态'], ['open', '待处理'], ['in_progress', '处理中'],
  ['resolved', '已解决'], ['closed', '已关闭'],
];
const SEVERITY_CLS = { S1: 'bad', S2: 'warn', S3: 'idle', S4: 'idle' };
// 实例状态 → 胶囊配色。open 用 warn 而不是 bad：实例"开着"本身不是错误，
// 真正要抢眼的是"还在响"（那个由 label 里的级别 + 告警列表达）。
const INCIDENT_CLS = { open: 'warn', resolved: 'ok', closed: 'idle' };
// 故障树的类别中文名不再由前端维护：后端 FaultClassLabel 下发 fault_class_label，
// 列表徽标与详情块都直接读它（PRD 02 §0 #11：一份判据只留一处实现）。

const statusOf = (s) => STATUS[s] || { label: s, cls: 'idle' };

async function load() {
  loading.value = true;
  err.value = '';
  try {
    let d = await api.listTickets({ status: statusFilter.value, team: teamFilter.value, limit: PAGE, offset: 0 });
    myTeams.value = d.my_teams || [];
    // 首次进入默认落到「我的团队」——值班人打开就是自己的活。
    // 先拿一次 my_teams（此时 team 为空），确定默认团队后再查一次，
    // 顺序执行不递归，避免和 watch 竞争。
    //
    // 但有全局权限的人（admin/sre，caps 带 *）不收窄：他们的第一个团队可能
    // 只是碰巧排在前面的那个，一进来就被无声地筛掉别的团队的单。实测踩过：
    // 服务页说「未关闭 2」，工单页却只有 1 条已关闭的——因为默认缩到了
    // platform，而那两张是 serving 的。
    if (!teamInit) {
      teamInit = true;
      const globalView = (store.caps || []).includes('*');
      if (myTeams.value.length && !teamFilter.value && !globalView) {
        suppressWatch = true;
        teamFilter.value = myTeams.value[0];
        suppressWatch = false;
        d = await api.listTickets({ status: statusFilter.value, team: teamFilter.value, limit: PAGE, offset: 0 });
      }
    }
    tickets.value = d.tickets || [];
    total.value = d.total || 0;
    groups.value = d.groups || [];
    allGroups.value = d.all_groups || d.groups || [];
  } catch (e) {
    err.value = e.message || '加载工单失败';
  } finally {
    loading.value = false;
  }
}

// 加载更多是追加，不是翻页 —— 工单流不需要页码
async function loadMore() {
  loading.value = true;
  try {
    const d = await api.listTickets({ status: statusFilter.value, team: teamFilter.value, limit: PAGE, offset: tickets.value.length });
    tickets.value = tickets.value.concat(d.tickets || []);
    total.value = d.total || 0;
  } catch (e) {
    toast(e.message || '加载失败', 'bad');
  } finally {
    loading.value = false;
  }
}

// loadIncident 拉故障实例详情。没有 incident_id 时清空 ——
// 历史单、人工建的单本来就没有归属，不该显示一个空的"关联故障"块。
async function loadIncident(incID) {
  incident.value = null;
  incErr.value = '';
  if (!incID) return;
  incLoading.value = true;
  try {
    const d = await api.getIncident(incID);
    incident.value = d.incident || null;
  } catch (e) {
    incErr.value = e.message || '故障实例加载失败';
  } finally {
    incLoading.value = false;
  }
}

// loadFeedback 拉这张单的标记。位置：与 loadIncident 分开 ——
// 「并错了」标记在单被拆走之后**依然要看得到**（拆走之后 incident_id 为空，
// 若挂在 incident 块里就会跟着消失，人再也看不到自己标过什么）。
async function loadFeedback(ticketID) {
  feedback.value = [];
  if (!ticketID) return;
  try {
    const d = await api.listFeedback({ ticket_id: ticketID });
    feedback.value = d.feedback || [];
  } catch {
    // 标记读不到不该阻断工单详情：它只是附加信息
    feedback.value = [];
  }
}

// mergeWrongMark 是这张单当前有效的「并错了」标记（没有则 null）。
const mergeWrongMark = computed(() =>
  feedback.value.find((f) => f.kind === 'merge_wrong') || null,
);

// markMergeWrong 标「并错了」。**只标记不拆分** ——
// 这两件事经常一起做，但不是一回事：有的是"并错了但先不拆（还要一起看）"，
// 有的是"先拆出来分离跟进、是否算并错回头再说"。绑成一个按钮会逼人做完整套。
async function markMergeWrong() {
  const reason = wrongReason.value.trim();
  if ([...reason].length < 4) {
    toast('请写清理由（至少 4 个字）', 'warn');
    return;
  }
  fbBusy.value = true;
  try {
    await api.createFeedback({
      kind: 'merge_wrong',
      ticket_id: detail.value.id,
      incident_id: detail.value.incident_id || '',
      reason,
    });
    toast('已标记「并错了」，计入合并准确率');
    wrongOpen.value = false;
    wrongReason.value = '';
    await loadFeedback(detail.value.id);
  } catch (e) {
    toast(e.message || '标记失败', 'bad');
  } finally {
    fbBusy.value = false;
  }
}

// revokeMark 撤销标记（标错了）。软删：历史仍在，准确率回退。
async function revokeMark(fb) {
  fbBusy.value = true;
  try {
    await api.revokeFeedback(fb.id);
    toast('已撤销');
    await loadFeedback(detail.value.id);
  } catch (e) {
    toast(e.message || '撤销失败', 'bad');
  } finally {
    fbBusy.value = false;
  }
}

// doSplit 把这张单从实例里拆出来。理由可选但强烈建议写：
// 它会同时进时间线与排斥记录，是事后唯一能解释"当初为什么拆"的东西。
async function doSplit() {
  fbBusy.value = true;
  try {
    const r = await api.splitTicket(detail.value.id, splitReason.value.trim());
    const extra = r.close_incident ? '，原实例已无单、已收口' : '';
    toast(`已拆出${extra}；同一告警不会再并回该实例`);
    splitOpen.value = false;
    splitReason.value = '';
    // 重新拉单 + 实例 + 标记 + 时间线：拆分同时改了四处，只刷新一处会前后矛盾
    const fresh = await api.getTicket(detail.value.id);
    detail.value = fresh.ticket || fresh;
    await Promise.all([
      loadIncident(detail.value.incident_id),
      loadFeedback(detail.value.id),
      api.ticketEvents(detail.value.id).then((e) => { events.value = e.events || []; }),
    ]);
  } catch (e) {
    toast(e.message || '拆分失败', 'bad');
  } finally {
    fbBusy.value = false;
  }
}

// doMergeBack 把拆出去的单重新并回实例。
// 与 doSplit 对称：后端会**同时**设归属并撤销排斥记录，所以四处都要刷新。
// 目标是新实例（原实例已收口）时，toast 必须**照实说** —— 人以为复原了，
// 实际这单进了一个同合并键的新实例，不说的话这件事无从察觉。
async function doMergeBack() {
  fbBusy.value = true;
  try {
    const r = await api.mergeBackTicket(detail.value.id, mergeBackReason.value.trim(), mergeBackTarget.value.trim());
    let msg = r.target_is_orig ? '已并回原实例'
      : (r.explicit_target ? '已并进指定实例' : '原实例已收口，已并回同合并键的实例');
    if (r.reopened_orig) msg += '（原实例已重开）';
    if (r.reopened_target) msg += '（目标实例已重开）';
    if (r.revoked_marks) msg += `；已撤销 ${r.revoked_marks} 条拆分排斥`;
    toast(msg);
    mergeBackOpen.value = false;
    mergeBackReason.value = '';
    mergeBackTarget.value = '';
    const fresh = await api.getTicket(detail.value.id);
    detail.value = fresh.ticket || fresh;
    await Promise.all([
      loadIncident(detail.value.incident_id),
      loadFeedback(detail.value.id),
      api.ticketEvents(detail.value.id).then((e) => { events.value = e.events || []; }),
    ]);
  } catch (e) {
    toast(e.message || '并回失败', 'bad');
  } finally {
    fbBusy.value = false;
  }
}

// escClass 决定升级框的颜色：已升级最醒目，已确认最安静。
function escClass(e) {
  if (e.escalated) return 'bad';
  if (e.acked || e.after_minutes === 0) return 'ok';
  return 'warn';
}

// fmtRemaining 把秒数说成人话。负数/零都表示"已到期"。
function fmtRemaining(sec) {
  if (!sec || sec <= 0) return '即将';
  if (sec < 60) return sec + ' 秒';
  const m = Math.floor(sec / 60);
  if (m < 60) return m + ' 分钟';
  return Math.floor(m / 60) + ' 小时';
}

// mergeReason 把 merge_decision 翻成一句人话。
// 后端记的是结构（边/维度/候选数/是否升锚点），这里只挑能解释"凭什么并"的部分。
function mergeReason(d) {
  if (!d || typeof d !== 'object') return '';
  const parts = [];
  if (d.action) parts.push({ create: '新建实例', merge: '并入已有实例', ambiguous: '平局，留人工消歧' }[d.action] || d.action);
  if (d.edge) parts.push('依据因果边：' + d.edge);
  if (d.anchor_up) parts.push('本次把锚点上移到更靠根因的类别');
  if (d.scope) parts.push('作用域：' + d.scope);
  if (d.reason) parts.push(d.reason);
  return parts.join(' · ');
}

async function open(id) {
  try {
    const d = await api.getTicket(id);
    detail.value = d.ticket || d;
    loadIncident(detail.value.incident_id);
    loadFeedback(detail.value.id);
    linkedAlerts.value = d.alerts || [];
    // 重启汇总（US-204）：后端只在"这条单确实有重启类告警"时才下发，
    // 所以直接取值即可，前端不自己判断"是不是重启类"（那是第二套判据）。
    restart.value = d.restart || null;
    events.value = (await api.ticketEvents(id)).events || [];
    findings.value = [];   // 先清空，避免上一张单的结果闪一下
    await loadRCA(id);
    action.value = '';
    actionText.value = '';
    rootCause.value = '';
    assignee.value = { email: '', name: '' };
    commentText.value = '';
  } catch (e) {
    toast(e.message || '加载详情失败', 'bad');
  }
}

async function refresh() {
  if (!detail.value) return;
  await open(detail.value.id);
  await load();
}

async function doCreate() {
  const f = creating.value;
  busy.value = true;
  try {
    const t = await api.createTicket({
      title: f.title.trim(),
      description: f.description,
      team_name: f.team_name,
      severity: f.severity,
    });
    creating.value = null;
    await load();
    toast('已建单 ' + t.code);
  } catch (e) {
    toast(e.message || '建单失败', 'bad');
  } finally {
    busy.value = false;
  }
}

async function claim() {
  busy.value = true;
  try {
    await api.claimTicket(detail.value.id);
    await refresh();
    toast('已认领');
  } catch (e) {
    toast(e.message || '认领失败', 'bad');
  } finally {
    busy.value = false;
  }
}

async function ack() {
  busy.value = true;
  try {
    await api.ackTicket(detail.value.id);
    await refresh();
    toast('已确认接手');
  } catch (e) {
    toast(e.message || '确认失败', 'bad');
  } finally {
    busy.value = false;
  }
}

async function submitAction() {
  // 关闭工单是破坏性操作（不可再处理，只能重开），必须二次确认
  if (action.value === 'close' && !confirm('关闭这张工单？关闭后需要重开才能继续处理。')) return;
  busy.value = true;
  try {
    switch (action.value) {
      case 'assign':
        await api.assignTicket(detail.value.id, assignee.value.email.trim(), assignee.value.name.trim());
        break;
      case 'resolve':
        await api.resolveTicket(detail.value.id, rootCause.value.trim(), actionText.value.trim());
        break;
      case 'close':
        await api.closeTicket(detail.value.id, actionText.value.trim());
        break;
      case 'reopen':
        await api.reopenTicket(detail.value.id, actionText.value.trim());
        break;
    }
    action.value = '';
    actionText.value = '';
    rootCause.value = '';
    await refresh();
    toast('已提交');
  } catch (e) {
    toast(e.message || '提交失败', 'bad');
  } finally {
    busy.value = false;
  }
}

async function submitComment() {
  if (!commentText.value.trim()) return;
  busy.value = true;
  try {
    await api.commentTicket(detail.value.id, commentText.value.trim());
    commentText.value = '';
    await refresh();
  } catch (e) {
    toast(e.message || '评论失败', 'bad');
  } finally {
    busy.value = false;
  }
}

// ---------------------------------------------------------------- 根因分析
//
// 调查是异步的：触发只插一行 pending，rcad 到点才跑（手动立即，自动要等
// 并列告警）。所以这里不做「点一下等结果」，而是轮询——有 pending/running
// 时每 5 秒拉一次，全部终态就停。
async function loadRCA(id) {
  if (!id) return;
  try {
    const d = await api.ticketRCA(id);
    rcaEnabled.value = !!d.enabled;
    findings.value = d.findings || [];
    const busyNow = findings.value.some((f) => f.status === 'pending' || f.status === 'running');
    if (busyNow && !rcaTimer) {
      rcaTimer = setInterval(() => loadRCA(id), 5000);
    } else if (!busyNow && rcaTimer) {
      clearInterval(rcaTimer);
      rcaTimer = null;
    }
  } catch {
    // 根因分析是增强项：拉不到不该挡住工单详情，也不弹 toast
    rcaEnabled.value = false;
    findings.value = [];
  }
}

async function runRCA() {
  if (!detail.value) return;
  rcaBusy.value = true;
  try {
    await api.triggerRCA(detail.value.id);
    await loadRCA(detail.value.id);
  } catch (e) {
    toast(e.message || '触发失败', 'bad');
  } finally {
    rcaBusy.value = false;
  }
}

async function acceptRCA(f) {
  if (!detail.value) return;
  if (!confirm('把这条候选根因作为本单的根因结论？会覆盖当前的根因字段，并记录到时间线。')) return;
  rcaBusy.value = true;
  try {
    await api.acceptRCA(detail.value.id, f.id);
    await refresh();
  } catch (e) {
    toast(e.message || '采纳失败', 'bad');
  } finally {
    rcaBusy.value = false;
  }
}

const RCA_STATUS = {
  pending: { label: '排队中', cls: 'idle' },
  running: { label: '调查中', cls: 'run' },
  done: { label: '已完成', cls: 'ok' },
  failed: { label: '失败', cls: 'bad' },
};
const rcaStatus = (s) => RCA_STATUS[s] || { label: s, cls: 'idle' };
const VERDICT = {
  real_incident: { label: '真故障', cls: 'bad' },
  threshold: { label: '阈值问题', cls: 'warn' },
  data_missing: { label: '证据不足', cls: 'idle' },
};
// 后端渲染的是轻 markdown（**结论**：…），页面按纯文本展示，去掉标记符号
const plain = (s) => (s || '').replace(/\*\*/g, '');

// 后端只存「查了什么、成败、耗时」，不带返回原文；这里摊平成可展示的行。
function evidenceRows(f) {
  return (f.evidence || []).map((e) => {
    const res = e.result || {};
    const params = res.params || {};
    return {
      desc: e.description || e.tool_name || '',
      query: params.query || params.q || params.promql || params.command || '',
      status: res.status || '',
      elapsed: res.elapsed_seconds || 0,
    };
  });
}
const durationOf = (f) => (f.duration_ms > 0 ? `${(f.duration_ms / 1000).toFixed(1)}s` : '—');

// 重跑原因（后端 rca.ReasonLabel 的同款文案）。两个口径不一致的话，
// 同一个原因在时间线和这里会显示成两种说法，用户会以为不是一件事。
const REASON_LABEL = {
  merge: '并入新告警',
  anchor_up: '锚点升级',
  stale: '证据变化补偿',
  manual: '人工触发',
};
const reasonLabel = (r) => REASON_LABEL[r] || '证据变化';
// 悬停说明：光有「重跑 · 锚点升级」这五个字，看不懂为什么要重跑
const rerunHint = (f) =>
  ({
    merge: '同一故障实例又并进来新告警，证据变多了，重跑一次让结论跟上',
    anchor_up: '锚点升级（根因类别上移），结论的前提已变',
    stale: '上次调查期间证据有变化，跑完后自动补了一次',
    manual: '人工触发',
  }[f.rerun_reason] || '证据变化触发重跑');

const KIND_META = {
  create: { label: '建单', cls: 'run' },
  claim: { label: '认领', cls: 'run' },
  assign: { label: '指派', cls: 'run' },
  transfer: { label: '转派', cls: 'run' },
  acknowledge: { label: '接手', cls: 'ok' },
  resolve: { label: '解决', cls: 'ok' },
  close: { label: '关闭', cls: 'idle' },
  comment: { label: '评论', cls: 'idle' },
  reopen: { label: '重开', cls: 'warn' },
  // 订阅者（研发/业务）的申请接手（US-302）。与 acknowledge（接手，已改状态）
  // 必须用不同的标签：申请**不改状态、不停升级倒计时**，显示成「接手」
  // 会让运维以为这单已经有人管了。
  claim_request: { label: '申请接手', cls: 'idle' },
  // 拆分（迁移 0047 的 kind，feedback_api.go 真的往时间线写它 —— 见
  // `VALUES ($1::uuid, 'split', ...)`）。少了这一条会渲染成生词 "split"。
  //
  // 刻意**不列 merge_wrong**：0047 的 CHECK 允许它，但代码里从没往
  // core_ticket_events 写过（它只落在 core_merge_feedback 表）。加一条
  // 永远走不到的分支，比不加以后更难查。
  split: { label: '拆出实例', cls: 'warn' },
  // 并回（迁移 0052 的 kind，feedback_api.go 的并回事务真的往时间线写它）。
  // 与 split 必须用不同的标签与颜色：两者方向相反，
  // 都显示成「拆」或都显示成中性会让人看不出这张单是刚被拆走还是刚被收回。
  merge_back: { label: '并回实例', cls: 'ok' },
  rca: { label: 'AI 分析', cls: 'run' },
  rca_failed: { label: 'AI 失败', cls: 'warn' },
  rca_accepted: { label: 'AI 采纳', cls: 'ok' },
};
const kindOf = (k) => KIND_META[k] || { label: k, cls: 'idle' };

function close() {
  if (rcaTimer) {
    clearInterval(rcaTimer);
    rcaTimer = null;
  }
  findings.value = [];
  rcaEnabled.value = false;
  detail.value = null;
  if (route.params.id) router.replace('/ticket');
}

// Esc 关弹窗；抽屉的 Esc 由 UiDrawer 自己处理
useEsc(() => !!creating.value, () => { creating.value = null; });

const fmt = (s) => (s ? s.replace('T', ' ').slice(0, 16) : '—');
const isExpr = (s) => (s || '').startsWith('监控表达式');

onMounted(load);
watch(statusFilter, load);
watch(teamFilter, () => { if (suppressWatch) return; load(); });
watch(
  () => route.params.id,
  (id) => { if (id) open(id); },
  { immediate: true },
);
</script>

<template>
  <div class="page">
    <PageHead title="工单" sub="从 portal 迁入；按团队范围过滤，看不到的组连单子都不下发">
      <button class="btn" @click="creating = { title: '', description: '', team_name: teamFilter || allGroups[0] || '', severity: 'S3' }">
        新建工单
      </button>
    </PageHead>

    <!-- 筛选条统一为「标签 + 控件 + 结果计数」：团队多了 tab 会撑爆一行 -->
    <div class="filterbar">
      <template v-if="allGroups.length">
        <span class="lbl">团队</span>
        <select v-model="teamFilter" aria-label="按团队过滤">
          <option value="">全部</option>
          <option v-for="t in allGroups" :key="t" :value="t">
            {{ t }}{{ myTeams.includes(t) ? '（我）' : '' }}
          </option>
        </select>
      </template>
      <span class="lbl">状态</span>
      <select v-model="statusFilter" aria-label="按状态过滤">
        <option v-for="s in STATUS_OPTIONS" :key="s[0]" :value="s[0]">{{ s[1] }}</option>
      </select>
      <span class="cnt">共 {{ total }} 条</span>
    </div>

    <div v-if="err" class="card">
      <StateBlock kind="error" title="工单加载失败" :desc="err">
        <button class="btn ghost sm" @click="load">重试</button>
      </StateBlock>
    </div>
    <div v-else-if="loading && !tickets.length" class="card">
      <StateBlock kind="loading" variant="table" :rows="5" />
    </div>
    <div v-else-if="!tickets.length" class="card">
      <StateBlock
        kind="empty"
        title="没有工单"
        desc="要么还没迁移数据，要么你能看的团队里确实没有。"
      />
    </div>
    <div v-else class="card">
      <div class="tablewrap">
        <table>
          <thead>
            <tr>
              <th style="width:140px">编号</th><th>标题</th><th style="width:70px">级别</th>
              <th style="width:92px">状态</th><th style="width:160px">应用</th><th style="width:74px">告警</th>
              <th style="width:150px">故障实例</th><th style="width:110px">团队</th><th style="width:100px">创建人</th><th style="width:140px">创建时间</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="t in tickets" :key="t.id" class="clickable" @click="open(t.id)">
              <td class="mono dim nowrap">{{ t.code }}</td>
              <td><div class="cell-main">{{ t.title }}</div></td>
              <td><span class="pill" :class="SEVERITY_CLS[t.severity] || 'idle'">{{ t.severity }}</span></td>
              <td><span class="pill" :class="statusOf(t.status).cls">{{ statusOf(t.status).label }}</span></td>
              <td class="nowrap">
                <span v-if="t.app_id" class="mono">{{ t.app_id }}</span>
                <span v-else class="tiny">—</span>
                <div v-if="t.app_service" class="cell-sub">{{ t.app_service }}</div>
              </td>
              <td>
                <span v-if="t.alert_total" class="pill" :class="t.alert_firing ? 'bad' : 'idle'">
                  {{ t.alert_firing }}/{{ t.alert_total }}
                </span>
                <span v-else class="tiny">—</span>
              </td>
              <!-- 故障实例（#13）：列表上要能看出"这几张单是同一次故障"。
                   结论（类别中文名 / 标题 / "另有 N 张单"）全部由后端下发，
                   前端不做二次判断 —— 一份判据只留一处实现（PRD 02 §0 #11）。 -->
              <td class="nowrap">
                <template v-if="t.incident">
                  <span class="pill" :class="INCIDENT_CLS[t.incident.status] || 'idle'"
                        :title="t.incident.title">
                    {{ t.incident.class_label || '未判定类别' }}
                  </span>
                  <div v-if="t.incident.label" class="cell-sub">{{ t.incident.label }}</div>
                </template>
                <span v-else class="tiny" title="人工建的单、迁移过来的历史单没有故障归属">—</span>
              </td>
              <td class="dim mono nowrap">{{ t.team_name }}</td>
              <td class="dim nowrap">{{ t.creator_name || t.creator_email || '—' }}</td>
              <td class="dim mono nowrap">{{ fmt(t.created_at) }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <div v-if="tickets.length < total" class="more">
        <button class="btn ghost sm" :disabled="loading" @click="loadMore">
          {{ loading ? '加载中…' : `加载更多（还有 ${total - tickets.length} 条）` }}
        </button>
      </div>
    </div>

    <!-- 详情抽屉 -->
    <UiDrawer :open="!!detail" @close="close">
      <template #header>
        <div class="hd">
          <span class="pill" :class="statusOf(detail.status).cls">{{ statusOf(detail.status).label }}</span>
          <span class="pill" :class="SEVERITY_CLS[detail.severity] || 'idle'">{{ detail.severity }}</span>
          <span class="tiny mono">{{ detail.code }}</span>
        </div>
        <h2>{{ detail.title }}</h2>
        <p>
          <span v-if="detail.app_id">{{ detail.app_id }}<template v-if="detail.app_tier">（{{ detail.app_tier }}）</template> · </span>
          {{ detail.team_name }} · {{ detail.creator_name || detail.creator_email }} 创建于 {{ fmt(detail.created_at) }}
        </p>
      </template>

      <div class="dsec">
        <h3>描述</h3>
        <div :class="{ mono: isExpr(detail.description) }" class="pre">{{ detail.description || '（空）' }}</div>
      </div>

      <!-- 关联故障：同一实例下的其他单 + 合并依据 + 升级倒计时。
           一次故障可能带多张单 —— 值班最需要知道的是"这次故障还有别的单吗"。 -->
      <div v-if="detail.incident_id" class="dsec">
        <h3>
          关联故障
          <span class="tiny">同类告警已并入同一实例；工单状态仍各自独立</span>
        </h3>

        <div v-if="incLoading" class="tiny dim">加载中…</div>
        <div v-else-if="incErr" class="dnote warn">{{ incErr }}</div>
        <template v-else-if="incident">
          <div class="inline mb-2">
            <span class="pill idle">{{ incident.fault_class || '未判定类别' }}</span>
            <span v-if="incident.scope" class="pill idle">{{ incident.scope }}</span>
            <span class="pill idle">{{ incident.alert_count }} 条告警</span>
            <span v-if="incident.status !== 'open'" class="pill ok">已恢复</span>
          </div>

          <!-- 升级状态：值班要知道"还有多久会被升级"，而不是等研发收到通知才发现 -->
          <div v-if="incident.escalation" class="escbox" :class="escClass(incident.escalation)">
            <div class="escline">
              <span v-if="incident.escalation.escalated" class="pill bad">已升级研发</span>
              <span v-else-if="incident.escalation.acked" class="pill ok">已确认接手，不会升级</span>
              <span v-else-if="incident.escalation.after_minutes === 0" class="pill idle">该级别不升级</span>
              <span v-else class="pill warn">
                未确认 · 约 {{ fmtRemaining(incident.escalation.remaining_seconds) }}后升级研发
              </span>
              <span class="tiny">
                判据是「未确认」而非「未解决」：
                确认一次故障要几十分钟，用未解决会人人都在升级。
              </span>
            </div>
          </div>

          <!-- 同实例的其他单 -->
          <div v-if="incident.tickets && incident.tickets.length > 1" class="inc_tickets">
            <div class="tiny mb-1">同一故障实例下的其他工单（{{ incident.tickets.length - 1 }} 张）</div>
            <div v-for="t in incident.tickets.filter((x) => x.id !== detail.id)" :key="t.id" class="incrow">
              <span class="mono tiny">{{ t.code }}</span>
              <span class="incrow-title">{{ t.title }}</span>
              <span class="pill" :class="statusOf(t.status).cls">{{ statusOf(t.status).label }}</span>
            </div>
          </div>
          <div v-else-if="incident.tickets" class="tiny dim">
            这个故障实例下只有当前这一张工单。
          </div>

          <!-- 合并依据：并错了这是唯一能复盘的东西 -->
          <details v-if="incident.merge_decision && mergeReason(incident.merge_decision)" class="mergebox">
            <summary class="tiny">合并依据</summary>
            <div class="tiny mergebody">{{ mergeReason(incident.merge_decision) }}</div>
            <div v-if="incident.merge_decision.candidates" class="tiny dim">
              候选实例数：{{ incident.merge_decision.candidates }}
            </div>
          </details>

          <!-- 判定入口（US-702 / US-105）：并错了就标，并错了+要分开跟进就拆。
               两个动作分开 —— 标"并错了"只是评价（影响准确率），
               拆"出实例"是处置（还要写排斥，挡住这条告警再并回去）。
               按 alert:silence 收口（与后端同一能力）：只读用户不该能把
               准确率拉低或把单拆走。后端仍会再判一次，前端只是不给人点了白点。 -->
          <div v-if="can('alert:silence')" class="fbrow">
            <template v-if="mergeWrongMark">
              <span class="pill bad">已标记「并错了」</span>
              <span class="tiny">{{ mergeWrongMark.reason }}</span>
              <button class="btn ghost sm" :disabled="fbBusy" @click="revokeMark(mergeWrongMark)">撤销标记</button>
            </template>
            <template v-else>
              <button class="btn ghost sm" :disabled="fbBusy" @click="wrongOpen = true">并错了</button>
            </template>
            <button class="btn ghost sm" :disabled="fbBusy" @click="splitOpen = true">拆出实例</button>
            <span class="tiny dim">
              并错了 = 计入合并准确率；拆出 = 这张单不再属于本实例，且同一告警不会再并回来
            </span>
          </div>
          <div v-else class="fbrow">
            <span class="tiny dim">需要 alert:silence 才能标记「并错了」或拆出实例</span>
          </div>
        </template>
      </div>

      <!-- 标记在实例之外也要显示：拆走之后 incident_id 为空，
           若把标记挂在 incident 块里，人再也看不到自己标过什么。 -->
      <div v-if="!detail.incident_id && feedback.length" class="dsec">
        <h3>人工标记</h3>
        <div v-for="f in feedback" :key="f.id" class="fbline">
          <span class="pill bad">{{ f.kind === 'merge_wrong' ? '并错了' : '拆分排斥' }}</span>
          <span class="tiny">{{ f.reason }}</span>
          <span class="tiny dim">{{ f.reported_by }}</span>
          <!-- split_off 不能单独撤销（撤了排斥但单还在外面，下一条告警会
               静默并回去）。唯一的正确撤销方式是**并回实例**：它把
               归属与排斥一起处理，所以这里给的是「并回」而不是「撤销」。 -->
          <button v-if="f.kind === 'split_off' && can('alert:silence')" class="btn sm"
                  :disabled="fbBusy" @click="mergeBackOpen = true">并回实例</button>
          <button v-else-if="f.kind !== 'split_off'" class="btn ghost sm" :disabled="fbBusy" @click="revokeMark(f)">撤销</button>
        </div>
        <div class="tiny dim">
          并回 = 撤销拆分并让该告警重新可归并（排斥记录一并撤销）；
          拆分本身的排斥不能在别处单独撤销。
        </div>
      </div>

      <div class="dsec">
        <h3>处理人</h3>
        <div class="inline">
          <span>{{ detail.assignee_name || detail.assignee_email || '未指派' }}</span>
          <span v-if="detail.assignee_email && detail.assigned_at && !detail.acknowledged_at" class="pill warn">待确认接手</span>
          <span v-else-if="detail.acknowledged_at" class="pill ok">已接手</span>
        </div>
        <div v-if="detail.reopen_count" class="tiny">重开过 {{ detail.reopen_count }} 次</div>
        <!-- 抖动治理可见化（US-203）：只压制不标记等于把噪音藏起来。
             值班要能看到"这条一直在抖"，才有依据去调阈值或给规则加 for。 -->
        <div v-if="detail.flapping" class="tiny c-warn">
          抖动中 · 冷却期内已压下 {{ detail.flap_count }} 次，建议调整规则阈值或补 for 抑制
        </div>
        <div v-else-if="detail.flap_count" class="tiny">
          冷却期内已压下 {{ detail.flap_count }} 次（未重开）
        </div>
      </div>

      <div v-if="detail.fault_class" class="dsec">
        <h3>故障类别<span class="tiny">规则树按整单求值</span></h3>
        <div><span class="pill idle">{{ detail.fault_class_label || detail.fault_class || '未判定' }}</span></div>
        <div v-if="detail.fault_runbook" class="tiny">处置建议：{{ detail.fault_runbook }}</div>
      </div>

      <!-- 重启次数与分布（US-204）：与实例页共用同一个组件，
           措辞与画法不会两页分叉。不是重启类时后端不下发，整块不出现。 -->
      <RestartBlock :restart="restart" compact />

      <div v-if="linkedAlerts.length" class="dsec">
        <h3>关联告警<span class="tiny">{{ linkedAlerts.filter(a => a.status === 'firing').length }}/{{ linkedAlerts.length }} 在响</span></h3>
        <div v-for="a in linkedAlerts" :key="a.fingerprint" class="drow">
          <span class="pill" :class="a.status === 'firing' ? 'bad' : 'ok'">
            {{ a.status === 'firing' ? '在响' : '已恢复' }}
          </span>
          <div class="mid">
            <div class="cell-main">{{ a.rule_name || a.rule_id }}</div>
            <div v-if="a.app_service" class="tiny">{{ a.app_service }} · {{ fmt(a.last_seen) }}</div>
          </div>
          <span v-if="a.role === 'evidence'" class="pill idle" title="连锁症状：由根因触发，不是根因本身">症状</span>
          <span v-else-if="a.role === 'root'" class="pill bad" title="根因">根因</span>
          <span class="mono tiny">{{ a.value.toFixed(2) }}</span>
        </div>
      </div>

      <!-- AI 候选根因：分析在 rcad 里异步跑，这里只读结果 + 触发/采纳 -->
      <div v-if="rcaEnabled || findings.length" class="dsec">
        <h3>
          AI 候选根因
          <span v-if="findings.length" class="tiny">{{ findings.length }} 次调查</span>
          <button
            v-if="rcaEnabled"
            class="btn ghost sm push"
            :disabled="rcaBusy || findings.some(f => f.status === 'pending' || f.status === 'running')"
            @click="runRCA"
          >
            {{ findings.length ? '重新分析' : '分析根因' }}
          </button>
        </h3>
        <div v-if="!findings.length" class="tiny">
          还没有分析结果。点「分析根因」后，模型会去查指标、日志和链路再给结论。
        </div>
        <div v-for="f in findings" :key="f.id" class="finding">
          <div class="tiny inline">
            <span>{{ fmt(f.started_at) }}</span>
            <span class="mono">{{ f.model }}</span>
            <span>{{ f.trigger === 'manual' ? '手动触发' : '自动触发' }}</span>
            <span class="pill" :class="rcaStatus(f.status).cls">{{ rcaStatus(f.status).label }}</span>
            <span v-if="f.accepted_at" class="pill ok">已采纳</span>
            <!-- 真假判定比候选根因本身更该先看到：决定下一步是修系统还是调阈值 -->
            <span v-if="VERDICT[f.verdict]" class="pill" :class="VERDICT[f.verdict].cls">{{ VERDICT[f.verdict].label }}</span>
            <!-- 重跑链：为什么又跑了一遍。不说清楚的话，用户看到重复条目
                 会以为是 bug 或重复扣费。 -->
            <span v-if="f.rerun_reason" class="pill idle" :title="rerunHint(f)">
              重跑 · {{ reasonLabel(f.rerun_reason) }}
            </span>
            <!-- stale：跑的过程中证据又变了，跑完会补一次 -->
            <span v-if="f.stale" class="pill warn" title="本次调查开始后证据又变了，跑完会自动补一次">
              证据已变化
            </span>
          </div>

          <!-- 待复核：已采纳的结论遇上锚点升级。这是「不自动覆盖」这条约束
               在界面上的落点 —— 必须显眼，否则人不知道自己的结论已经可能过时。 -->
          <div v-if="f.needs_review" class="review">
            <b>这条结论待复核</b>
            <div class="tiny">
              采纳之后锚点升级了（根因类别变了），结论可能不再成立。
              系统<strong>没有</strong>自动覆盖 —— 需要你确认是否重新分析。
            </div>
            <button v-if="rcaEnabled" class="btn ghost sm" :disabled="rcaBusy" @click="runRCA">
              重新分析
            </button>
          </div>
          <!-- 豁免留痕：系统判过这次锚点升级、认为无需复核（资源/容量类结论）。
               这一条不能省 —— 只显示「什么都没发生」的话，值班人分不清是
               系统判过不用看，还是系统漏了没提醒。理由里带判据，可以反驳。 -->
          <div v-else-if="f.review_skip_reason" class="review exempt">
            <b>这次锚点升级已评估，无需复核</b>
            <div class="tiny">{{ f.review_skip_reason }}</div>
          </div>

          <div v-if="f.status === 'failed'" class="tiny err">{{ f.error }}</div>
          <template v-else-if="f.analysis">
            <div class="pre">{{ plain(f.summary) }}</div>
            <details v-if="f.summary !== f.analysis" class="fold">
              <summary class="tiny">展开完整分析（含证据与验证方法）</summary>
              <div class="pre quote">{{ plain(f.analysis) }}</div>
            </details>
            <div v-if="(f.alert_snapshot || []).length" class="tiny">
              本次结论基于 {{ f.alert_snapshot.length }} 条告警：
              <span v-for="(a, i) in f.alert_snapshot" :key="i" class="pill idle snap">[{{ a.severity || '—' }}] {{ a.rule }}</span>
            </div>
            <!-- 重跑前后的证据差异（US-406）：真正有用的是「多了什么」，
                 两个数字并排只是背景。新增的规则单独列出来。 -->
            <div v-if="f.rerun_of" class="tiny snapdiff">
              比上次调查
              <b>{{ f.alert_count || 0 }}</b> 条
              <template v-if="(f.new_rules || []).length">
                ，新增
                <span v-for="(r, i) in f.new_rules" :key="i" class="pill warn snap">+{{ r }}</span>
              </template>
              <template v-else>，没有新增告警（结论应保持一致）</template>
            </div>
            <details class="fold">
              <summary class="tiny">证据 {{ (f.evidence || []).length }} 条 · 耗时 {{ durationOf(f) }}</summary>
              <ol class="evlist">
                <li v-for="(e, i) in evidenceRows(f)" :key="i">
                  <span v-if="e.status && e.status !== 'success'" class="pill bad">{{ e.status }}</span>
                  {{ e.desc }}
                  <div v-if="e.query" class="mono tiny break">{{ e.query }}</div>
                </li>
              </ol>
            </details>
            <div v-if="!f.accepted_at && f.status === 'done'" class="inline">
              <button class="btn ghost sm" :disabled="rcaBusy" @click="acceptRCA(f)">采纳为根因</button>
              <span class="tiny">填入根因字段，标记已解决时自动带出，可在那里改</span>
            </div>
          </template>
          <div v-else class="tiny">
            {{ f.status === 'pending' ? '排队中（等并列告警到齐）' : '调查中，稍后自动刷新' }}
          </div>
          <!-- 影子引擎（多 Agent）结论：与正式调查并行跑出来的对照结果，只读，
               不参与采纳 / 自愈 / 通知。专门标出来，避免被误当成第二条正式结论。 -->
          <div v-if="f.shadow" class="shadowbox">
            <div class="tiny inline">
              <span class="pill idle" title="影子引擎只入库对照，不改正式结论">影子引擎 · {{ f.shadow.engine }}</span>
              <span class="pill" :class="rcaStatus(f.shadow.status).cls">{{ rcaStatus(f.shadow.status).label }}</span>
              <span v-if="VERDICT[f.shadow.verdict]" class="pill" :class="VERDICT[f.shadow.verdict].cls">{{ VERDICT[f.shadow.verdict].label }}</span>
              <span v-if="f.shadow.duration_ms" class="tiny">耗时 {{ (f.shadow.duration_ms / 1000).toFixed(0) }}s</span>
              <span v-if="f.shadow.agent_trace && f.shadow.agent_trace.total_tokens" class="tiny">{{ f.shadow.agent_trace.total_tokens }} tokens</span>
            </div>
            <div v-if="f.shadow.status === 'failed'" class="tiny err">{{ f.shadow.error }}</div>
            <template v-else-if="f.shadow.analysis">
              <div class="pre">{{ plain(f.shadow.summary) }}</div>
              <details v-if="f.shadow.summary !== f.shadow.analysis" class="fold">
                <summary class="tiny">展开影子完整分析</summary>
                <div class="pre quote">{{ plain(f.shadow.analysis) }}</div>
              </details>
              <div v-if="f.shadow.agent_trace && (f.shadow.agent_trace.agents_invoked || []).length" class="tiny">
                参与：{{ f.shadow.agent_trace.agents_invoked.join(' → ') }} · 裁决 {{ f.shadow.agent_trace.review_rounds || 1 }} 轮
              </div>
              <div v-if="f.shadow.remediation && (f.shadow.remediation.summary || (f.shadow.remediation.actions || []).length)" class="tiny">
                影子自愈提案（仅供参考，不可审批）：{{ f.shadow.remediation.summary || '—' }}
              </div>
            </template>
            <div v-else class="tiny">影子调查中…</div>
          </div>
        </div>
      </div>

      <div class="dsec">
        <h3>活动流<span class="tiny">{{ events.length }} 条</span></h3>
        <div v-for="(e, i) in events" :key="i" class="drow top">
          <span class="pill" :class="kindOf(e.kind).cls">{{ kindOf(e.kind).label }}</span>
          <div class="mid">
            <div class="tiny">
              {{ e.actor_name || e.actor_email }} · {{ fmt(e.at) }}
              <span v-if="e.from_status && e.from_status !== e.to_status">（{{ e.from_status }} → {{ e.to_status }}）</span>
            </div>
            <div v-if="e.body" class="pre">{{ e.body }}</div>
          </div>
        </div>
        <div v-if="!events.length" class="tiny">暂无记录</div>
      </div>

      <div class="dsec">
        <h3>加一条评论</h3>
        <textarea v-model="commentText" rows="2" placeholder="补充信息、排查过程…" />
        <div class="right">
          <button class="btn sm" :disabled="busy || !commentText.trim()" @click="submitComment">发表</button>
        </div>
      </div>
      <div v-if="detail.root_cause" class="dsec">
        <h3>根因</h3>
        <div class="dnote ok">{{ detail.root_cause }}</div>
      </div>
      <div v-if="detail.resolution" class="dsec">
        <h3>处理过程</h3>
        <div class="pre">{{ detail.resolution }}</div>
      </div>
      <div v-if="detail.review" class="dsec">
        <h3>复盘</h3>
        <div class="pre">{{ detail.review }}</div>
      </div>

      <template #footer>
        <button class="btn ghost sm" @click="close">关闭面板</button>
        <div class="right">
          <!-- 待处理：没指派就自己认领，指派给自己就确认接手 -->
          <template v-if="detail.status === 'open'">
            <button v-if="!detail.assignee_email || detail.assignee_email === me?.email"
                    class="btn sm" :disabled="busy" @click="claim">
              {{ detail.assignee_email ? '接手' : '认领' }}
            </button>
            <button v-if="detail.assignee_email && detail.assignee_email === me?.email"
                    class="btn sm" :disabled="busy" @click="ack">确认接手</button>
            <button class="btn ghost sm" :disabled="busy" @click="action = 'assign'">
              {{ detail.assignee_email ? '转派' : '指派' }}
            </button>
          </template>
          <template v-if="detail.status === 'in_progress'">
            <button class="btn sm" :disabled="busy" @click="action = 'resolve'; rootCause = ''; actionText = ''">解决</button>
            <button class="btn ghost sm" :disabled="busy" @click="action = 'assign'">转派</button>
          </template>
          <template v-if="detail.status === 'resolved'">
            <button class="btn sm" :disabled="busy" @click="action = 'close'; actionText = ''">关闭</button>
            <button class="btn ghost sm" :disabled="busy" @click="action = 'reopen'; actionText = ''">重开</button>
          </template>
          <button v-if="detail.status === 'closed'" class="btn ghost sm" :disabled="busy"
                  @click="action = 'reopen'; actionText = ''">重开</button>
        </div>

        <!-- 指派 -->
        <div v-if="action === 'assign'" class="full">
          <input v-model="assignee.email" class="input grow" placeholder="被指派人邮箱" />
          <input v-model="assignee.name" class="input w130" placeholder="显示名（可选）" />
          <button class="btn sm" :disabled="busy || !assignee.email.trim()" @click="submitAction">确定</button>
          <button class="btn ghost sm" @click="action = ''">取消</button>
        </div>

        <!-- 解决：根因 + 处理过程 -->
        <div v-if="action === 'resolve'" class="full col">
          <textarea v-model="rootCause" rows="2" placeholder="根因分析：为什么会发生（至少 4 个字）" />
          <div class="inline">
            <textarea v-model="actionText" rows="2" class="grow" placeholder="处理过程：做了什么让它恢复" />
            <button class="btn sm" :disabled="busy || !rootCause.trim() || !actionText.trim()" @click="submitAction">确认</button>
            <button class="btn ghost sm" @click="action = ''">取消</button>
          </div>
        </div>

        <!-- 关闭（复盘）/ 重开（原因） -->
        <div v-if="action === 'close' || action === 'reopen'" class="full">
          <textarea v-model="actionText" rows="2" class="grow"
                    :placeholder="action === 'close' ? '复盘：下次怎么避免（可选）' : '重开原因（至少 4 个字）'" />
          <button class="btn sm" :disabled="busy || (action === 'reopen' && !actionText.trim())" @click="submitAction">确认</button>
          <button class="btn ghost sm" @click="action = ''">取消</button>
        </div>
      </template>
    </UiDrawer>

    <!-- 新建工单 -->
    <Transition name="md">
      <div v-if="creating" class="modal-bg" @click.self="creating = null">
        <div class="modal" role="dialog" aria-modal="true">
          <h3>新建工单</h3>
          <div class="mb">
            <div class="fld"><label for="tk-title">标题</label><input id="tk-title" v-model="creating.title" placeholder="一句话说清现象（至少 4 个字）" /></div>
            <div class="fld">
              <label for="tk-team">团队</label>
              <select id="tk-team" v-model="creating.team_name">
                <option v-for="g in allGroups" :key="g" :value="g">{{ g }}</option>
              </select>
            </div>
            <div class="fld">
              <label for="tk-sev">级别</label>
              <select id="tk-sev" v-model="creating.severity">
                <option value="S1">S1（最高）</option>
                <option value="S2">S2</option>
                <option value="S3">S3</option>
              </select>
            </div>
            <div class="fld">
              <label for="tk-desc">描述</label>
              <textarea id="tk-desc" v-model="creating.description" rows="3" placeholder="现象、影响面、已经试过什么" />
            </div>
            <p class="tiny">只有在你具备该团队 ticket:write 权限时才能建单。</p>
          </div>
          <div class="mf">
            <button class="btn ghost sm" @click="creating = null">取消</button>
            <button class="btn sm" :disabled="busy" @click="doCreate">建立</button>
          </div>
        </div>
      </div>
    </Transition>

    <!-- 标记「并错了」（US-702）：只影响准确率统计，不动归属 -->
    <Transition name="md">
      <div v-if="wrongOpen" class="modal-bg" @click.self="wrongOpen = false">
        <div class="modal" role="dialog" aria-modal="true">
          <h3>标记「并错了」</h3>
          <div class="mb">
            <p class="tiny">
              这张单（{{ detail?.code }}）其实不属于它所在的故障实例。
              标记会计入<b>合并准确率</b>，是调合并策略的唯一依据 —— 所以理由要写清，
              否则事后没人能复盘"凭什么说并错了"。
            </p>
            <div class="fld">
              <label for="fb-reason">理由（至少 4 个字）</label>
              <textarea id="fb-reason" v-model="wrongReason" rows="3"
                        placeholder="例如：本次是这台机的磁盘满，与同实例的 DB 连接打满不是一回事" />
            </div>
            <p class="tiny dim">
              只标记不拆分 —— 如果还要把单从实例里拿出去，请在工单里点「拆出实例」。
            </p>
          </div>
          <div class="mf">
            <button class="btn ghost sm" @click="wrongOpen = false">取消</button>
            <button class="btn sm" :disabled="fbBusy || [...wrongReason.trim()].length < 4"
                    @click="markMergeWrong">标记</button>
          </div>
        </div>
      </div>
    </Transition>

    <!-- 拆出实例（US-105）：动归属 + 写排斥 -->
    <Transition name="md">
      <div v-if="splitOpen" class="modal-bg" @click.self="splitOpen = false">
        <div class="modal" role="dialog" aria-modal="true">
          <h3>拆出故障实例</h3>
          <div class="mb">
            <p class="tiny">
              把这张单从「{{ incident?.fault_class || '当前实例' }}」里拆出来。拆完之后：
              它不再参与本实例的关联、升级与通知；
              <b>同一告警（指纹）不会再被并回这个实例</b>，所以不会出现"拆完又自己回去"。
            </p>
            <p class="tiny dim">
              如果拆走的是这个实例的最后一张单，实例会被收口 ——
              否则它空着等在那里，下一条同类告警正好又并进去。
            </p>
            <div class="fld">
              <label for="sp-reason">拆分理由（建议写）</label>
              <textarea id="sp-reason" v-model="splitReason" rows="3"
                        placeholder="例如：这台机的问题要单独跟进，与 DB 那次故障无关" />
            </div>
          </div>
          <div class="mf">
            <button class="btn ghost sm" @click="splitOpen = false">取消</button>
            <button class="btn sm" :disabled="fbBusy" @click="doSplit">拆出</button>
          </div>
        </div>
      </div>
    </Transition>

    <!-- 并回实例（US-105 反向入口）：拆分可逆。设归属 + 撤销排斥。 -->
    <Transition name="md">
      <div v-if="mergeBackOpen" class="modal-bg" @click.self="mergeBackOpen = false">
        <div class="modal" role="dialog" aria-modal="true">
          <h3>并回故障实例</h3>
          <div class="mb">
            <p class="tiny">
              撤销这张单的拆分，让它重新属于故障实例。
              平台会同时<b>撤销拆分时记下的排斥记录</b> —— 只改归属不撤排斥的话，
              同一告警仍会被挡在实例外（排斥在建单之前判定），
              单看着并回去了、实际却再也吸不到这条告警。
            </p>
            <p class="tiny dim">
              如果拆分时的原实例已经收口（拆空后关闭），
              平台会并回<b>同一个合并键的现有实例</b>；没有的话则重开原实例。
              并进了别的实例时会照实告诉你。
            </p>
            <div class="fld">
              <label for="mb-target">目标实例 id（可选；留空 = 平台自动选）</label>
              <input id="mb-target" v-model="mergeBackTarget"
                     placeholder="原实例已被删除，或要并进同键的另一个实例时填它" />
              <div class="tiny dim">
                填了会校验：实例存在、与这张单同合并键、你对它有 ticket:write。
                不满足会被拒绝，不会乱并。
              </div>
            </div>
            <div class="fld">
              <label for="mb-reason">改口理由（建议写）</label>
              <textarea id="mb-reason" v-model="mergeBackReason" rows="3"
                        placeholder="例如：它和这次的 DB 超时确实是同一件事，刚才拆错了" />
            </div>
          </div>
          <div class="mf">
            <button class="btn ghost sm" @click="mergeBackOpen = false">取消</button>
            <button class="btn sm" :disabled="fbBusy" @click="doMergeBack">并回</button>
          </div>
        </div>
      </div>
    </Transition>
  </div>
</template>
