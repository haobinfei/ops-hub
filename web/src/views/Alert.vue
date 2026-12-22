<script setup>
import { computed, onMounted, onUnmounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import RestartBlock from '../components/RestartBlock.vue';
import SubNav from '../components/SubNav.vue';
import StateBlock from '../components/StateBlock.vue';
import UiDrawer from '../components/UiDrawer.vue';
import { api } from '../lib/api';
import { toast } from '../lib/store';
import { byKey, pageOf } from '../domains';
import { PAGES } from '../data/mock';
import { useEsc } from '../lib/useEsc';

const route = useRoute();
const router = useRouter();
const domain = byKey('alert');

// 二级导航走路由（/alert/rules、/alert/silence…）：刷新不丢位置，深链可达。
// 之前是本地 state 的 .tabs，刷新回到第一页，而状态栏仍写着「深链可达」。
const page = computed(() => pageOf(domain, route.params.page));
const tab = computed(() => page.value.k);

// ---------- 活跃告警 ----------
const apps = ref([]);
const active = ref([]);
const recent = ref([]);
const groups = ref([]);
const loading = ref(true);
const err = ref('');
const expanded = ref('');

// globalView：这个人的告警视图是否**真的**没被团队收窄（后端 global_view）。
//
// #13 把团队筛选去掉了（团队不再是路由单位，一线只有一个值班面），
// 但「去掉筛选」不等于「看到的就是全部」—— 没有全局 alert:read 的人
// 仍只按可见团队过滤。所以提示文案必须照这个值写，不能一律写"不看团队"。
const globalView = ref(true);
const keyword = ref('');

async function load() {
  loading.value = true;
  err.value = '';
  try {
    const d = await api.listAlerts();
    apps.value = d.apps || [];
    active.value = d.active || [];
    recent.value = d.recent || [];
    groups.value = d.groups || [];
    globalView.value = d.global_view !== false;
  } catch (e) {
    err.value = e.message || '加载告警失败';
  } finally {
    loading.value = false;
  }
}

const totalFiring = computed(() => active.value.length);
const totalApps = computed(() => apps.value.filter((a) => a.app_id).length);
const unlabeled = computed(() => apps.value.find((a) => !a.app_id)?.firing || 0);

// ---------- 降噪漏斗（PRD 02 · M0 / E7 / US-701）----------
// 数字来自 core 的 /api/v1/alerts/metrics：窗口内的事件数 / 建单数 / 被抑制 / 被合并。
// 页面不再自己「按当前活跃告警估算」—— 估算值和真实口径混在一张卡上，比没有更糟。
const metrics = ref(null);
const mLoading = ref(true);
const mErr = ref('');

async function loadMetrics() {
  mLoading.value = true;
  mErr.value = '';
  try {
    const d = await api.alertMetrics(7);
    // 归一：老后端不返回 missing_dim_rate / low_confidence / anchor_up_count，
    // 直接算 undefined*100 会显示成 NaN（本项目 12-09 有过同类"页面显示异常值"的教训）。
    // health 整体可能缺 → 补一个全零的对象，下面模板就能无条件读。
    if (d && d.health) {
      d.health = {
        orphans_open: d.health.orphans_open || 0,
        orphan_oldest_hours: d.health.orphan_oldest_hours || 0,
        missing_app_rate: d.health.missing_app_rate || 0,
        missing_dim_rate: d.health.missing_dim_rate || 0,
        low_confidence: d.health.low_confidence || 0,
        anchor_up_count: d.health.anchor_up_count || 0,
        split_count: d.health.split_count || 0,
        // 准确率两项的 rate **故意不做 `|| 0`**：null 表示"没有样本"，
        // 归成 0 会显示成"误抑制率 0%"（看着很好）或"合并准确率 0%"（看着很糟），
        // 两种都是谎。模板用 accText() 区分 null 与数值。
        merge_accuracy: {
          samples: d.health.merge_accuracy?.samples || 0,
          wrong: d.health.merge_accuracy?.wrong || 0,
          rate: d.health.merge_accuracy?.rate ?? null,
        },
        silence_accuracy: {
          effective: d.health.silence_accuracy?.effective || 0,
          flagged: d.health.silence_accuracy?.flagged || 0,
          orphaned: d.health.silence_accuracy?.orphaned || 0,
          rate: d.health.silence_accuracy?.rate ?? null,
        },
      };
    }
    // 数据质量阈值告警（US-205）的派生结论。
    //
    // **空数组不等于"一切正常"**：老后端不返回这个字段、或配置读不到时都是空。
    // 所以下面刻意区分"没有配置"与"判定为正常"两种显示 ——
    // 把空当成正常，就等于页面在替后端说一句它没说过的话。
    metrics.value = d;
  } catch (e) {
    mErr.value = e.message || '度量接口不可用';
    metrics.value = null;
  } finally {
    mLoading.value = false;
  }
}

// qualityRows 是后端算好的判定结论（PRD 02 §0 #11：后端算、前端只显示）。
//
// 前端**绝不**自己拿 missing_dim_rate 与某个阈值比：那个阈值已经可以在
// 「阈值告警」卡片里改，前端再写一份就会出现"页面标红、通知没发"——
// 而且改完阈值后页面不会跟着变。原来这里的 `> 0.2` 就是这个 bug 的种子。
const qualityRows = computed(() => {
  const q = metrics.value?.quality;
  return Array.isArray(q) ? q : [];
});
const qualityConfigured = computed(() => qualityRows.value.length > 0);
// 有任一指标处于告警中（后端判的）
const qualityAlerting = computed(() => qualityRows.value.some((r) => r.state === 'alerting'));

const funnel = computed(() => {
  const f = metrics.value?.funnel;
  if (!f) return null;
  return {
    total: f.alert_events,
    ticketed: f.tickets,
    silenced: f.silenced,
    merged: f.merged,
    silencedRate: f.alert_events ? f.silenced / f.alert_events : 0,
  };
});

// accText 把「有样本的率」与「没样本」区分开显示（US-702）。
//
// rate 为 null = 窗口内没有任何标记 → 显示"暂无标记"，**不显示 0% 或 100%**。
// 这是后端 feedback.go 刻意返回 null 的原因，前端不能顺手 `|| 0` 抹掉它 ——
// 那会让"没人标记"看起来像"一条都没错"，于是永远没人去标记。
function accText(a, invert = false) {
  if (!a || a.rate === null || a.rate === undefined) return '暂无标记';
  const pct = (a.rate * 100).toFixed(a.rate === 1 || a.rate === 0 ? 0 : 1);
  return `${pct}%`;
}

// accWarn 给出"这个率是否值得警惕"的等级：'' / 'c-warn' / 'bad'。
// 合并准确率低于 90% 就已经不健康了（十次合并错一次）；误抑制率反过来，越低越好。
function accWarn(rate, threshold, invert = false) {
  if (rate === null || rate === undefined) return '';
  const bad = invert ? rate > threshold : rate < threshold;
  return bad ? 'c-warn' : '';
}

const filteredActive = computed(() => {
  const kw = keyword.value.trim().toLowerCase();
  return active.value.filter((x) => {
    if (!kw) return true;
    const hay = `${x.rule_name || ''} ${x.rule_id || ''} ${x.app_id || ''} ${x.app_service || ''} ${x.target || ''}`;
    return hay.toLowerCase().includes(kw);
  });
});

// 过滤后仍有点击的分组才展示
const visibleApps = computed(() => {
  const hit = new Set(filteredActive.value.map((x) => x.app_id || '_unlabeled'));
  return apps.value.filter((a) => hit.has(a.app_id || '_unlabeled'));
});

function detailOf(appID) {
  return filteredActive.value.filter((a) => a.app_id === appID);
}

const fmt = (s) => (s ? s.replace('T', ' ').slice(0, 19) : '—');
const since = (s) => {
  if (!s) return '—';
  const ms = Date.now() - new Date(s).getTime();
  if (Number.isNaN(ms) || ms < 0) return '—';
  const m = Math.floor(ms / 60000);
  if (m < 60) return `${m} 分钟`;
  const h = Math.floor(m / 60);
  if (h < 24) return `${h} 小时`;
  return `${Math.floor(h / 24)} 天`;
};
const sevOf = (x) => String(x.labels?.severity || '').toUpperCase();
const sevCls = (s) => (s === 'S1' || s === 'P1' ? 'p1' : s === 'S2' || s === 'P2' ? 'p2' : 'p3');

// ---------- 规则 ----------
const rules = ref([]);
const notifyFilter = ref('');   // page | ticket | evidence，空 = 全部
const openExpr = ref('');
const rulesLoading = ref(true);
const rulesErr = ref('');

async function loadRules() {
  rulesLoading.value = true;
  rulesErr.value = '';
  try {
    const d = await api.alertRules();
    rules.value = d.rules || [];
  } catch (e) {
    rulesErr.value = e.message || '加载规则失败';
  } finally {
    rulesLoading.value = false;
  }
}

// 规则分组：一律按**类别**（#13）。
//
// 团队不再是路由单位（PRD 02 §0 #9），按它分组只会让人困惑 ——
// 「这条规则归 platform 组」既不代表谁处置，也不代表告警进哪个值班面。
// 类别才是"这条规则算哪类故障"，与合并口径一致。
const ruleGroups = computed(() => {
  const m = {};
  for (const r of rules.value) {
    if (notifyFilter.value && ruleMapOf(r).notify !== notifyFilter.value) continue;
    const key = classNameOf(ruleMapOf(r).class) || ruleMapOf(r).class || '未分类';
    (m[key] = m[key] || []).push(r);
  }
  return m;
});
const ruleGroupNames = computed(() => Object.keys(ruleGroups.value).sort());

// ---------- 规则 → 类别 / 响应级别（来自故障树的 fault_rule_map）----------
// 规则页不再只列 expr：一条规则「算哪类故障、响了叫不叫人」才是值班时要看的。
// 口径与后端 faulttree.Route 一致：glob 匹配、**长模式优先**。
const ftRules = ref([]);
const ftClasses = ref([]);
const ftMapErr = ref('');
async function loadFaultMap() {
  ftMapErr.value = '';
  try {
    const d = await api.faultTree();
    ftRules.value = d.rules || [];
    ftClasses.value = d.classes || [];
  } catch (e) {
    // 映射读不到不影响规则本身展示，只在表头下面提示一句
    ftMapErr.value = e.message || '类别映射读取失败';
  }
}

const classNameOf = (id) => ftClasses.value.find((c) => c.id === id)?.name || '';
function ruleMapOf(r) {
  const name = r.name || r.id;
  let best = null;
  for (const m of ftRules.value) {
    if (!m.pattern) continue;
    if (!globMatch(m.pattern, name)) continue;
    if (!best || m.pattern.length > best.pattern.length) best = m; // 长模式优先
  }
  return best || { class: '', notify: '' };
}
// 只有两档了：建单 / 做证据。"叫不叫人"由实例严重度 + 升级策略决定，
// 不再是一条规则的属性（见 FaultTree.vue 的说明与迁移 0039）。
const NOTIFY_META = {
  ticket: { cls: 'warn', label: 'ticket', tip: '建单；叫不叫人由严重度 + 升级策略决定' },
  evidence: { cls: 'idle', label: 'evidence', tip: '不建单，只做证据' },
};
// 某条规则现在有几条在响（按 rule_id / rule_name 对齐 active 告警）
function firingOf(r) {
  return active.value.filter((x) => x.rule_id === r.id || x.rule_name === (r.name || r.id)).length;
}
// 其中被静默吞掉几条 —— 与「被抑制」同口径
function silencedOf(r) {
  return active.value.filter(
    (x) => (x.rule_id === r.id || x.rule_name === (r.name || r.id)) && isSilenced(x),
  ).length;
}

// ---------- 通知模板预览 ----------
// 模板错了只有真出事时才发现，而那时在救火没空看排版。
// 这里把服务端渲染的结果直接摆出来：飞书卡片可看 JSON，邮件可看渲染效果。
const tplKind = ref('firing');
const tplSeverity = ref('S1');
const tpl = ref(null);
const tplLoading = ref(false);
const tplErr = ref('');
const tplView = ref('email'); // email | feishu

const TPL_KINDS = [
  { k: 'firing', n: '告警' },
  { k: 'update', n: '影响扩大' },
  { k: 'escalated', n: '升级研发' },
  { k: 'resolved', n: '恢复' },
];
const TPL_SEVERITIES = ['S1', 'S2', 'S3'];

async function loadTemplate() {
  tplLoading.value = true;
  tplErr.value = '';
  try {
    tpl.value = await api.notifyPreview(tplKind.value, tplSeverity.value);
  } catch (e) {
    tplErr.value = e.message || '模板预览加载失败';
    tpl.value = null;
  } finally {
    tplLoading.value = false;
  }
}

function copyCard() {
  const text = tpl.value?.feishu || '';
  navigator.clipboard?.writeText(text).then(
    () => toast('卡片 JSON 已复制'),
    () => toast('复制失败，请手动选中', 'bad'),
  );
}

// ---------- 分诊与升级策略（页面可配）----------
// 只有「升级时长 / 渠道」可写；重启分档与抖动冷却期是只读口径，
// 它们写死在 faulttree.RestartNotify 与 ticket.FlapCooldown 里，运行期改不安全。
const policies = ref([]);
const pLoading = ref(true);
const pErr = ref('');
const pSaving = ref(false);
const restartTiers = ref([]);
const flapSec = ref(900);
// restartWinText 是后端给的中文说法（"20 分钟"），渲染只用它。**不给兜底数字**：
// 后端是唯一知道真实窗口的地方（faulttree.EventWindow），前端写一个 300 会在
// 加载失败时显示"5 分钟"而实际按 20 分钟判 —— 那正是本项目最忌的"文案静默撒谎"。
// 也不自己拿秒数除 60：除第二次就是同一个窗口的第二处换算，窗口不是整分钟时
// 两边还会说法不一（后端"90 秒"、前端"1.5 分钟"）。空串表示还没拿到。
const restartWinText = ref('');

async function loadPolicies() {
  pLoading.value = true;
  pErr.value = '';
  try {
    const d = await api.alertPolicies();
    policies.value = (d.policies || []).map((p) => ({
      ...p,
      minutes: Math.round(p.after_seconds / 60),
      im: (p.channels || []).includes('im'),
      phone: (p.channels || []).includes('phone'),
    }));
    restartTiers.value = d.restart_tiers || [];
    flapSec.value = d.flap_cooldown_seconds || 900;
    // 窗口只用后端下发的值；不写 `|| '5 分钟'` 之类的兜底 —— 那会在后端字段
    // 缺失时显示一个与真实判定不符的窗口。保持空串让页面显式说"事件窗"。
    restartWinText.value = d.restart_window_text || '';
  } catch (e) {
    pErr.value = e.message || '策略加载失败';
  } finally {
    pLoading.value = false;
  }
}

async function savePolicies() {
  pSaving.value = true;
  try {
    const body = policies.value.map((p) => {
      const channels = [];
      if (p.im) channels.push('im');
      if (p.phone) channels.push('phone');
      return { severity: p.severity, after_seconds: Math.round((p.minutes || 0) * 60), channels, note: p.note };
    });
    const d = await api.saveAlertPolicies(body);
    policies.value = (d.policies || []).map((p) => ({
      ...p,
      minutes: Math.round(p.after_seconds / 60),
      im: (p.channels || []).includes('im'),
      phone: (p.channels || []).includes('phone'),
    }));
    toast('策略已保存');
  } catch (e) {
    toast(e.message || '保存失败', 'bad');
  } finally {
    pSaving.value = false;
  }
}

// ---------- 数据质量阈值告警（US-205）----------
//
// 与上面的升级策略同页但**是另一张表**（core_quality_alert_policy），
// 刻意不合并：升级策略决定"研发什么时候被叫"，这里决定"数据质量问题
// 什么时候报"。两者的读者、调参依据、默认值都不同。
const qPolicies = ref([]);
const qStatus = ref([]);
const qNotes = ref([]);
const qOptions = ref([]);
const qLoading = ref(true);
const qErr = ref('');
const qSaving = ref(false);

async function loadQuality() {
  qLoading.value = true;
  qErr.value = '';
  try {
    const d = await api.qualityAlerts();
    // percent 是**给输入框用的**（人填 20，不是 0.2）。后端存比例，
    // 转换只在这一处做 —— 散在多处早晚有人漏乘 100。
    qPolicies.value = (d.policies || []).map((p) => ({
      ...p,
      percent: +(p.threshold * 100).toFixed(2),
      cooldown_minutes: Math.round(p.cooldown_seconds / 60),
    }));
    qStatus.value = d.status || [];
    qNotes.value = d.metric_notes || [];
    qOptions.value = d.metric_options || [];
  } catch (e) {
    qErr.value = e.message || '阈值配置加载失败';
  } finally {
    qLoading.value = false;
  }
}

async function saveQuality() {
  qSaving.value = true;
  try {
    const body = qPolicies.value.map((p) => {
      // 空值必须挡在这里：Number('') = 0，直接提交会把阈值悄悄改成 0，
      // 之后所有指标都"超阈值" —— 而用户以为自己只是没填。
      const pct = p.percent === '' || p.percent === null ? NaN : Number(p.percent);
      const cd = p.cooldown_minutes === '' || p.cooldown_minutes === null ? NaN : Number(p.cooldown_minutes);
      if (!Number.isFinite(pct)) throw new Error('阈值不能为空');
      if (!Number.isFinite(cd)) throw new Error('冷却期不能为空');
      return {
        metric: p.metric,
        enabled: !!p.enabled,
        threshold: pct / 100,
        min_events: Number(p.min_events) || 0,
        window_days: Number(p.window_days) || 7,
        cooldown_seconds: Math.round(cd * 60),
        note: p.note,
      };
    });
    const d = await api.saveQualityAlerts(body);
    qPolicies.value = (d.policies || []).map((p) => ({
      ...p,
      percent: +(p.threshold * 100).toFixed(2),
      cooldown_minutes: Math.round(p.cooldown_seconds / 60),
    }));
    toast('阈值告警配置已保存');
    // 判定结论随配置变化（阈值改了，同一个数可能从"正常"变"超阈值"），
    // 所以重取一次 —— 不重取的话页面会留着上一次的结论，与输入框里的新阈值矛盾。
    loadMetrics();
    loadQuality();
  } catch (e) {
    toast(e.message || '保存失败', 'bad');
  } finally {
    qSaving.value = false;
  }
}

// qStatusOf 取某个指标的当前判定（后端算的结论，前端只显示）。
function qStatusOf(metric) {
  return qStatus.value.find((s) => s.metric === metric) || null;
}

// qStatusText 把后端的状态翻译成人话。
//
// **未判定 ≠ 正常**：这是这一整块最要紧的区分。样本不足时平台根本没在判，
// 显示成"正常"等于替后端说了一句它没说过的话 —— 然后运维就会以为
// "这个数已经被看着了"，实际上它没有。没有结论时也要说清是没有结论。
function qStatusText(s) {
  if (!s) return '无结论';
  if (s.state === 'alerting') return '超阈值 · 已告警';
  if (s.state === 'disabled') return '规则已关闭';
  if (!s.decided) return '未判定';
  return '正常';
}

// ---------- 静默 ----------
const silences = ref([]);
const silencesLoading = ref(true);
const silencesErr = ref('');
const silenceFor = ref(null); // 正在给哪条告警建静默（null=关闭）
const silenceForm = ref({ duration: '1h', reason: '' });

async function loadSilences() {
  silencesLoading.value = true;
  silencesErr.value = '';
  try {
    const d = await api.listSilences();
    silences.value = d.silences || [];
  } catch (e) {
    silencesErr.value = e.message || '加载静默失败';
  } finally {
    silencesLoading.value = false;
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
      team: x.team_name || '',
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

useEsc(() => !!silenceFor.value, () => { silenceFor.value = null; });

// ---------- 值班表 ----------
// 通知的接收者由后端算：群兜底（ops-oncall / dev-group）+ 此刻在班的人。
// 这一页只做两件事：让人一眼看到「现在是谁」，以及排下一班。
const shifts = ref([]);
const shiftsLoading = ref(true);
const shiftsErr = ref('');
const serverNow = ref(''); // 服务端当前时刻：前端时钟可能不准，交接倒计时以它为准
const shiftForm = ref(emptyShiftForm());
const showShiftForm = ref(false);

function emptyShiftForm() {
  return { role: 'oncall', person: '', email: '', im_webhook: '', phone: '', starts_at: '', ends_at: '', note: '' };
}

async function loadShifts() {
  shiftsLoading.value = true;
  shiftsErr.value = '';
  try {
    const d = await api.oncallShifts();
    shifts.value = d.shifts || [];
    serverNow.value = d.now || '';
  } catch (e) {
    shiftsErr.value = e.message || '加载值班表失败';
  } finally {
    shiftsLoading.value = false;
  }
}

// 在班的人：后端已按 now() 标好 active_now，前端不再自己比时间
const onDuty = computed(() => shifts.value.filter((s) => s.active_now));

// 下一次交接 = 在班班次里最早的那个 ends_at。
// 双人值班时取最早的一个：那是「即将少一个人」的时刻，才是需要交接提醒的点。
const nextHandover = computed(() => {
  const ends = onDuty.value.map((s) => s.ends_at).filter(Boolean).sort();
  return ends[0] || '';
});

// 距离交接还有多久（用服务端时间算，避免本机时钟偏差把倒计时算成负数）
const handoverLeft = computed(() => {
  if (!nextHandover.value) return '';
  const base = serverNow.value ? new Date(serverNow.value) : new Date();
  const mins = Math.round((new Date(nextHandover.value) - base) / 60000);
  if (mins <= 0) return '已到交接点';
  if (mins < 60) return `${mins} 分钟后`;
  const h = Math.floor(mins / 60);
  const m = mins % 60;
  return m ? `${h} 小时 ${m} 分钟后` : `${h} 小时后`;
});

// 人话渠道：这一班会通过哪些方式叫到人。空的一个不显示。
function shiftChannels(s) {
  const out = [];
  if (s.im_webhook) out.push('IM');
  if (s.email) out.push('邮箱');
  if (s.phone) out.push('电话');
  return out;
}

// datetime-local 的值（本地时间，无时区）→ 后端要的 RFC3339。
// new Date('2026-12-09T09:00') 在浏览器里按本地时区解析，toISOString 再转成 UTC，
// 后端存 timestamptz，显示时再按本地渲染 —— 往返一致，不会差 8 小时。
function toRFC3339(v) {
  if (!v) return '';
  const d = new Date(v);
  return isNaN(d) ? '' : d.toISOString();
}

function openShiftForm() {
  shiftForm.value = emptyShiftForm();
  // 默认排「现在到 8 小时后」——最常见的排班粒度，省得每次手填两个时间
  const st = new Date();
  const en = new Date(st.getTime() + 8 * 3600 * 1000);
  shiftForm.value.starts_at = localInput(st);
  shiftForm.value.ends_at = localInput(en);
  showShiftForm.value = true;
}

// Date → datetime-local 需要的 'YYYY-MM-DDTHH:mm'（本地时区，不能直接用 toISOString）
function localInput(d) {
  const p = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T${p(d.getHours())}:${p(d.getMinutes())}`;
}

async function submitShift() {
  const f = shiftForm.value;
  // 前端先拦一道：至少要有一个能送达的渠道，和 validateShift 同口径。
  // 不拦的话用户会拿到一个后端 400，还得自己回想哪里没填。
  if (!f.person.trim()) { toast('值班人不能为空', 'bad'); return; }
  if (!f.email.trim() && !f.im_webhook.trim() && !f.phone.trim()) {
    toast('至少要填一个联系方式（邮箱 / IM / 电话），否则这一班叫不到人', 'bad');
    return;
  }
  const starts = toRFC3339(f.starts_at);
  const ends = toRFC3339(f.ends_at);
  if (!starts || !ends) { toast('请填写开始与结束时间', 'bad'); return; }
  if (!(new Date(ends) > new Date(starts))) { toast('结束时间必须晚于开始时间', 'bad'); return; }
  try {
    const d = await api.createOncallShift({
      role: f.role,
      person: f.person.trim(),
      email: f.email.trim(),
      im_webhook: f.im_webhook.trim(),
      phone: f.phone.trim(),
      starts_at: starts,
      ends_at: ends,
      note: f.note.trim(),
    });
    showShiftForm.value = false;
    await loadShifts();
    // 重叠是允许的（双人值班），但后端会回 warning —— 提示出来，因为多数是手滑
    if (d && d.warning) toast(d.warning, 'warn');
    else toast('已排班');
  } catch (e) {
    toast(e.message || '排班失败', 'bad');
  }
}

async function removeShift(s) {
  if (!confirm(`删除这一班？\n${s.person} · ${fmtTime(s.starts_at)} → ${fmtTime(s.ends_at)}`)) return;
  try {
    await api.deleteOncallShift(s.id);
    await loadShifts();
    toast('已删除');
  } catch (e) {
    toast(e.message || '删除失败', 'bad');
  }
}

useEsc(() => showShiftForm.value, () => { showShiftForm.value = false; });

// ---------- 轮换规则（#7 后半） ----------
// 值班不同的人不重复手排：写一条规则（起点 + 每人值多久 + 成员顺序），
// 平台按固定间隔把班次铺出来。
//
// 两条纪律：
//  ① **「现在该谁 / 下一班是谁」一律读后端下发的 roster.current / next**，
//     前端一个时间比较都不做。前端算要用浏览器时钟与本地时区，与后端
//     （服务端时钟 + 库里的 timestamptz）不一致时会出现"页面说张三、
//     通知发给李四"，而这类偏差不会有任何报错。
//  ② **轮换顺序就是表单里成员的排列顺序**，不额外传 idx —— 让前端同时给出
//     两个判据（顺序 + 序号），两者不一致时没人能回答"到底按哪个轮"。
const rosters = ref([]);
const rosterErr = ref('');
const rosterLoading = ref(true);
const showRosterForm = ref(false);
const rosterSaving = ref(false);
const rosterForm = ref(emptyRosterForm());

// 周期用「人话单位 + 数字」，不用秒：让人填 604800 是让人算错的地方。
// 换算只在这里做一次，展示时也走同一个单位表反算。
const UNIT_OPTIONS = [
  { label: '8 小时', seconds: 8 * 3600 },
  { label: '12 小时', seconds: 12 * 3600 },
  { label: '1 天', seconds: 24 * 3600 },
  { label: '1 周', seconds: 7 * 24 * 3600 },
  { label: '2 周', seconds: 14 * 24 * 3600 },
];

function emptyRosterForm() {
  return {
    id: '',
    role: 'oncall',
    name: '',
    unit_seconds: 7 * 24 * 3600,
    // 默认从「下周一 09:00」起：按周轮换最常见的起点，也是交接时刻。
    anchor_at: nextMondayInput(),
    skip_dates: '',
    horizon_days: 30,
    enabled: true,
    note: '',
    members: [emptyRosterMember()],
  };
}

function emptyRosterMember() {
  return { person: '', email: '', im_webhook: '', phone: '' };
}

// 下周一的 09:00（本地时间，给 datetime-local 用）。
// 用「下周一」而不是「现在」：现在多半在某个槽位中间，从中间起算的话
// 第一班只有半天，看起来像算法算错了。
function nextMondayInput() {
  const d = new Date();
  const add = ((8 - d.getDay()) % 7) || 7;
  d.setDate(d.getDate() + add);
  d.setHours(9, 0, 0, 0);
  const p = (n) => String(n).padStart(2, '0');
  return `${d.getFullYear()}-${p(d.getMonth() + 1)}-${p(d.getDate())}T09:00`;
}

async function loadRosters() {
  rosterLoading.value = true;
  rosterErr.value = '';
  try {
    const d = await api.oncallRosters();
    rosters.value = d.rosters || [];
  } catch (e) {
    rosterErr.value = e.message || '加载轮换规则失败';
  } finally {
    rosterLoading.value = false;
  }
}

// 已是「当前槽位」的那一条规则（用来判断谁在班，与班次表的 active_now 是同一个来源）
function rosterNowOf(r) {
  return r.current || null;
}

function unitLabel(sec) {
  const hit = UNIT_OPTIONS.find((u) => u.seconds === sec);
  if (hit) return hit.label;
  // 自定义周期照实显示 —— 不要四舍五入成"1 周"：那会让人以为存的是 7 天。
  const h = sec / 3600;
  return h % 24 === 0 ? `${h / 24} 天` : `${h} 小时`;
}

// 成员渠道（与班次表的渠道口径同一套判据：有值才算有）
function memberChannels(m) {
  const out = [];
  if (m.im_webhook) out.push('IM');
  if (m.email) out.push('邮箱');
  if (m.phone) out.push('电话');
  return out;
}

function openRosterForm(r) {
  if (r) {
    rosterForm.value = {
      id: r.id,
      role: r.role,
      name: r.name,
      unit_seconds: r.unit_seconds,
      anchor_at: localInput(new Date(r.anchor_at)),
      skip_dates: (r.skip_dates || []).join(', '),
      horizon_days: r.horizon_days,
      enabled: r.enabled,
      note: r.note || '',
      members: (r.members || []).map((m) => ({
        person: m.person, email: m.email || '', im_webhook: m.im_webhook || '', phone: m.phone || '',
      })),
    };
    if (!rosterForm.value.members.length) rosterForm.value.members = [emptyRosterMember()];
  } else {
    rosterForm.value = emptyRosterForm();
  }
  showRosterForm.value = true;
}

function addRosterMember() {
  rosterForm.value.members.push(emptyRosterMember());
}

function removeRosterMember(i) {
  // 至少留一个：全删光的话保存必然被后端拒（"没有成员就轮不起来"），
  // 不如在这里就挡住，省一轮往返。
  if (rosterForm.value.members.length <= 1) { toast('至少要有一个轮换成员', 'bad'); return; }
  rosterForm.value.members.splice(i, 1);
}

function moveRosterMember(i, dir) {
  const ms = rosterForm.value.members;
  const j = i + dir;
  if (j < 0 || j >= ms.length) return;
  const t = ms[i];
  ms[i] = ms[j];
  ms[j] = t;
}

// 跳过日期：允许逗号 / 空格 / 换行分隔，统一成后端要的 YYYY-MM-DD 数组。
// 前端只做**分隔**，格式校验交给后端（skipSet 用 time.Parse 真校验）；
// 这里自己写一份正则的话，两处口径迟早不一致 —— 而跳过日期写错是
// "那天照常排班、排班人以为跳过了"的静默失效。
function parseSkipDates(v) {
  return String(v || '')
    .split(/[\s,，、]+/)
    .map((s) => s.trim())
    .filter(Boolean);
}

async function submitRoster() {
  const f = rosterForm.value;
  if (!f.name.trim()) { toast('规则名不能为空', 'bad'); return; }
  if (!f.anchor_at) { toast('请填写轮换起点（同时决定交接时刻）', 'bad'); return; }
  const members = f.members.map((m) => ({
    person: m.person.trim(),
    email: m.email.trim(),
    im_webhook: m.im_webhook.trim(),
    phone: m.phone.trim(),
  }));
  if (!members.length || members.some((m) => !m.person)) { toast('每个轮换成员都要填名字', 'bad'); return; }
  // 与后端 ValidateRoster 同口径的**必要**拦截（不是第二份判据：后端仍是权威，
  // 这里只是省一次往返）。真正复杂的判据（重复序号、间隔上限）留给后端。
  if (members.some((m) => !m.email && !m.im_webhook && !m.phone)) {
    toast('每个成员至少要填一个联系方式，否则轮到他那班叫不到人', 'bad');
    return;
  }
  const anchor = toRFC3339(f.anchor_at);
  if (!anchor) { toast('轮换起点格式不对', 'bad'); return; }
  rosterSaving.value = true;
  try {
    const d = await api.saveOncallRoster({
      id: f.id || undefined,
      role: f.role,
      name: f.name.trim(),
      unit_seconds: Number(f.unit_seconds),
      anchor_at: anchor,
      skip_dates: parseSkipDates(f.skip_dates),
      horizon_days: Number(f.horizon_days) || 30,
      enabled: !!f.enabled,
      note: f.note.trim(),
      members,
    });
    showRosterForm.value = false;
    await loadRosters();
    await loadShifts();
    if (d && d.warning) toast(d.warning, 'warn');
    else toast(`已保存并铺了 ${d.applied || 0} 班`);
  } catch (e) {
    toast(e.message || '保存失败', 'bad');
  } finally {
    rosterSaving.value = false;
  }
}

async function applyRoster(r) {
  try {
    const d = await api.applyOncallRoster(r.id);
    await loadRosters();
    await loadShifts();
    toast(d.applied ? `新铺了 ${d.applied} 班` : '没有新班次需要铺（已铺到 ' + r.horizon_days + ' 天后）');
  } catch (e) {
    toast(e.message || '铺班失败', 'bad');
  }
}

async function removeRoster(r) {
  if (!confirm(`删除规则「${r.name}」？\n会清掉它铺的、还没开始的班次（已过去的保留）；人工排的班次不受影响。`)) return;
  try {
    const d = await api.deleteOncallRoster(r.id);
    await loadRosters();
    await loadShifts();
    toast(d.removed_shifts ? `已删除，清掉 ${d.removed_shifts} 条未开始的班次` : '已删除');
  } catch (e) {
    toast(e.message || '删除失败', 'bad');
  }
}

useEsc(() => showRosterForm.value, () => { showRosterForm.value = false; });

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

// 这条告警是否被某条静默命中（多维度 AND，空维度不限制）
function silenceMatch(sn, x) {
  return !!(sn.active
    && (!sn.rule_pattern || globMatch(sn.rule_pattern, x.rule_name || x.rule_id))
    && (!sn.team || sn.team === x.team_name)
    && (!sn.label_key || (x.labels?.[sn.label_key] || '') === sn.label_value));
}

function isSilenced(x) {
  return silences.value.some((sn) => silenceMatch(sn, x));
}

// 静默页：这条静默此刻吞掉了几条告警（PRD 子页里写的「被抑制条数」，
// 现在只能按当前活跃告警算；历史累计需要后端按静默 id 统计，接口还没有）
function silenceHits(sn) {
  if (!sn.active) return null;
  return active.value.filter((x) => silenceMatch(sn, x)).length;
}

// ---------- 故障实例列表（PRD 02 · E1 / US-105 可视化）----------
// 之前只有详情接口、列表接口没人用（返回的信息看不出"该先管哪个"）。
// 这里补上：排序由后端按"急的在前"给，前端只负责展示与筛选。
const incList = ref([]);
const incSummary = ref(null);
const incStatus = ref('open');
const incLoading = ref(false);
const incErr = ref('');
const incOpen = ref(null);      // 抽屉里正在看的实例
const incOpenLoading = ref(false);

async function loadIncidents() {
  incLoading.value = true;
  incErr.value = '';
  try {
    const d = await api.listIncidents(incStatus.value);
    incList.value = d.incidents || [];
    incSummary.value = d.summary || null;
  } catch (e) {
    incErr.value = e.message || '故障实例加载失败';
    incList.value = [];
    incSummary.value = null;
  } finally {
    incLoading.value = false;
  }
}

// loadIncidentsOnce 只在还没加载过时拉列表。
//
// 深链进来时要先有列表：抽屉里"同实例还有哪些单"之外的上下文（比如返回列表）
// 依赖它，而且列表为空时抽屉会在一个空页面上方弹出来，看着像页面坏了。
async function loadIncidentsOnce() {
  if (incList.value.length || incLoading.value) return;
  await loadIncidents();
}

// openIncident 点行 → 拉详情（列表不展开工单，详情才有）
async function openIncident(id) {
  // 切到另一个实例：旧的 RCA 轮询必须先停，否则它每 5 秒把上一个实例的
  // 结论刷回来（抽屉里显示的是新实例，RCA 区却是旧的）。
  stopIncRCATimer();
  incRCA.value = [];
  incOpen.value = null;
  incOpenLoading.value = true;
  try {
    const d = await api.getIncident(id);
    incOpen.value = d.incident || null;
  } catch (e) {
    toast(e.message || '实例详情加载失败', 'bad');
  } finally {
    incOpenLoading.value = false;
  }
  // 实例级根因分析另拉一份：它是 503/不可用了也不该挡住详情
  loadIncidentRCA(id);
}

// ---------- 实例级根因分析（ADR 0002 Q6）----------
//
// 一次调查覆盖整个故障实例：证据是该实例下全部成员工单的告警，采纳后
// 根因写回整组未关闭的工单。所以这块挂在实例抽屉上，不是某一张单上。
//
// 调查是异步的（触发只插一行 pending，rcad 到点跑），有 pending/running
// 时每 5 秒拉一次，全部终态就停 —— 与工单详情同一套做法。
const incRCA = ref([]);
const incRCAEnabled = ref(false);
const incRCABusy = ref(false);
const incRCALoading = ref(false);
let incRCATimer = null;

async function loadIncidentRCA(id) {
  if (!id) return;
  incRCALoading.value = true;
  try {
    const d = await api.incidentRCA(id);
    incRCAEnabled.value = !!d.enabled;
    incRCA.value = d.findings || [];
    const busyNow = incRCA.value.some((f) => f.status === 'pending' || f.status === 'running');
    if (busyNow && !incRCATimer) {
      incRCATimer = setInterval(() => loadIncidentRCA(id), 5000);
    } else if (!busyNow && incRCATimer) {
      clearInterval(incRCATimer);
      incRCATimer = null;
    }
  } catch {
    // 增强项：拉不到不该让抽屉空着，也不弹 toast
    incRCAEnabled.value = false;
    incRCA.value = [];
    if (incRCATimer) {
      clearInterval(incRCATimer);
      incRCATimer = null;
    }
  } finally {
    incRCALoading.value = false;
  }
}

function stopIncRCATimer() {
  if (incRCATimer) {
    clearInterval(incRCATimer);
    incRCATimer = null;
  }
}

async function runIncidentRCA() {
  if (!incOpen.value || incRCABusy.value) return;
  incRCABusy.value = true;
  try {
    await api.triggerIncidentRCA(incOpen.value.id);
    await loadIncidentRCA(incOpen.value.id);
  } catch (e) {
    toast(e.message || '触发失败', 'bad');
  } finally {
    incRCABusy.value = false;
  }
}

async function acceptIncidentRCA(f) {
  if (!incOpen.value) return;
  if (!confirm('把这条候选根因作为本实例下所有未关闭工单的根因结论？会覆盖它们现有的根因字段，并记到时间线。')) return;
  incRCABusy.value = true;
  try {
    await api.acceptIncidentRCA(incOpen.value.id, f.id);
    // 采纳会改整组的根因字段 → 重拉详情（它内部会一并重拉 RCA）
    await openIncident(incOpen.value.id);
  } catch (e) {
    toast(e.message || '采纳失败', 'bad');
  } finally {
    incRCABusy.value = false;
  }
}

const INC_RCA_STATUS = {
  pending: { label: '排队中', cls: 'idle' },
  running: { label: '调查中', cls: 'run' },
  done: { label: '已完成', cls: 'ok' },
  failed: { label: '失败', cls: 'bad' },
};
const incRCAStatus = (s) => INC_RCA_STATUS[s] || { label: s, cls: 'idle' };
const INC_VERDICT = {
  real_incident: { label: '真故障', cls: 'bad' },
  threshold: { label: '阈值问题', cls: 'warn' },
  data_missing: { label: '证据不足', cls: 'idle' },
};
// 后端渲染的是轻 markdown（**结论**：…），页面按纯文本展示
const incPlain = (s) => (s || '').replace(/\*\*/g, '');

// ANCHOR_LABEL 与后端 AnchorLabel 同一份口径：namespace 与空锚点是**弱兜底**，
// 列表上必须看出来 —— 那两种最容易"同 namespace 就当同故障"。
const ANCHOR_LABEL = {
  cluster: '集群', node: '节点', service: '服务',
  namespace: '命名空间', dep: '共享依赖',
};
const ANCHOR_WEAK = new Set(['namespace', '']);

// FAULT_CLASS 已删除：类别中文名由后端 incident_badge.go / FaultClassLabel 下发
// （fault_class_label 字段），前端不再维护第二份表 —— PRD 02 §0 #11。

// fmtRemaining 把升级倒计时说成人话（与工单详情同口径）
function fmtRemaining(sec) {
  if (!sec || sec <= 0) return '即将';
  if (sec < 60) return sec + ' 秒';
  const m = Math.floor(sec / 60);
  if (m < 60) return m + ' 分钟';
  return Math.floor(m / 60) + ' 小时';
}

// anchorName / anchorWeak 优先用后端下发的 anchor_label / anchor_weak，
// 本地那张表只作旧接口/兜底用 —— **不再作为判据来源**。
// 理由同 incUrgent：后端 AnchorLabel 把未知层级（如 pod）也按弱兜底处理，
// 前端本地表不会认，两份实现迟早显示不一致。
function anchorName(inc) {
  if (inc && inc.anchor_label) return inc.anchor_label;
  const lv = inc && inc.anchor_level;
  if (!lv) return '无锚点';
  return ANCHOR_LABEL[lv] || lv;
}
function anchorWeak(inc) {
  if (inc && typeof inc.anchor_weak === 'boolean') return inc.anchor_weak;
  const lv = (inc && inc.anchor_level) || '';
  return ANCHOR_WEAK.has(lv);
}

// incUrgent 直接用后端下发的 urgent 结论，**不再自己推一遍**。
// 判据牵涉升级策略（该级别是否升级、倒计时、是否已 ack），前端重推必然漂移 ——
// 收尾时后端那版就漏了"该级别不升级时倒计时恒为 0"，把永不升级的 S3 判成了需处理。
// 一份判据只能有一处实现。
function incUrgent(inc) {
  return !!(inc && inc.urgent);
}

function incStatusLabel(s) {
  return { open: '进行中', resolved: '已恢复', closed: '已关闭' }[s] || s;
}

// ackIncidentGroup 整组确认接手（ADR 0002 Q6）。
//
// 值班主任在实例卡片上一次接手该实例下所有 open 工单；指派给别人名下的单
// 后端会跳过（返回 skipped），不因一张单让整组失败。
const incAcking = ref(false);
async function ackIncidentGroup() {
  if (!incOpen.value || incAcking.value) return;
  incAcking.value = true;
  try {
    const res = await api.ackIncident(incOpen.value.id);
    const acked = res?.acked || 0;
    const skipped = res?.skipped || 0;
    if (acked && skipped) {
      toast(`已确认接手 ${acked} 张；${skipped} 张指派给别人，未改动`);
    } else if (acked) {
      toast(`已确认接手 ${acked} 张`);
    } else if (skipped) {
      toast(`${skipped} 张工单都指派给了别人，需对方确认或管理员代确认`, 'bad');
    } else {
      toast('没有待处理的工单需要确认');
    }
    await openIncident(incOpen.value.id);
    loadIncidents();
  } catch (e) {
    toast(e.message || '确认失败', 'bad');
  } finally {
    incAcking.value = false;
  }
}

// closeIncidentDrawer 关抽屉时一起停掉 RCA 轮询 —— 否则抽屉关了定时器还在
// 每 5 秒打一次接口（实例还在跑的话）。
function closeIncidentDrawer() {
  incOpen.value = null;
  incOpenLoading.value = false;
  stopIncRCATimer();
}

// gotoTicket 跳到工单详情（工单页的操作都在那边，这里只做导航）
function gotoTicket(id) {
  closeIncidentDrawer();
  router.push(`/ticket/${id}`);
}

onUnmounted(stopIncRCATimer);

// fmtAgo 把时间说成"多久以前"（列表上比绝对时间好读）
function fmtAgo(t) {
  if (!t) return '—';
  const sec = Math.max(0, (Date.now() - new Date(t).getTime()) / 1000);
  if (sec < 60) return '刚刚';
  if (sec < 3600) return Math.floor(sec / 60) + ' 分钟前';
  if (sec < 86400) return Math.floor(sec / 3600) + ' 小时前';
  return Math.floor(sec / 86400) + ' 天前';
}

// 实例详情里的合并依据复用详情页那套说明（同一份 merge_decision 结构）
function incMergeReason(d) {
  if (!d || typeof d !== 'object') return '';
  const parts = [];
  if (d.action) parts.push({ create: '新建实例', merge: '并入已有实例', ambiguous: '平局，留人工消歧' }[d.action] || d.action);
  if (d.edge) parts.push('依据因果边：' + d.edge);
  if (d.anchor_up) parts.push('本次把锚点上移到更靠根因的类别');
  if (d.reason) parts.push(d.reason);
  return parts.join(' · ');
}

// 切筛选立刻重取
watch(incStatus, () => { if (tab.value === 'incidents') loadIncidents(); });
// 进入该子页时加载（避免首屏为没人看的页付一次请求）
watch(tab, (t) => { if (t === 'incidents' && !incList.value.length && !incLoading.value) loadIncidents(); });

// 深链：通知里的「查看故障实例」按钮指向 /#/alert/incidents?inc=<id>，
// 这里把那个 id 对应的抽屉自动打开。
//
// 为什么需要：没有它，用户在飞书里点通知只能落到实例列表页，
// 还得自己在几十行里找"刚才通知说的是哪个" —— 那和不给链接差别不大。
//
// watch 而不是 onMounted：同一个会话里连点两条通知（只改 query 不改 tab）
// 页面不会重新挂载，只有 watch 才接得住。
watch(
  () => route.query.inc,
  async (id) => {
    if (!id || tab.value !== 'incidents') return;
    await loadIncidentsOnce();
    await openIncident(String(id));
  },
  { immediate: true },
);

onMounted(() => {
  // 阈值配置只在进「分诊与升级」子页时才需要，但这里一并加载：
  // 活跃告警页的「维度健康度」要读 metrics.quality 才能决定标不标红，
  // 而那个字段随度量接口一起回来 —— 所以 qPolicies 的加载是给配置卡片用的，
  // 不是给健康度行用的（健康度行读的是 metrics.quality，不读 qPolicies）。
  load(); loadRules(); loadSilences(); loadFaultMap(); loadMetrics(); loadPolicies();
  loadTemplate(); loadShifts(); loadRosters(); loadQuality();
});
// 切事件/严重度立刻重取，不用手动刷新
watch([tplKind, tplSeverity], loadTemplate);
</script>

<template>
  <div class="page">
    <SubNav site="alert" :pages="PAGES.alert" :current="tab" />

    <!-- ============ 活跃告警 ============ -->
    <template v-if="tab === 'active'">
      <PageHead title="告警" sub="按应用聚合 —— 每个 Pod 的 catalog 身份由 platform.io/app-id 标签带出来">
        <span class="tiny">
          当前 {{ totalFiring }} 条 · 涉及 {{ totalApps }} 个应用<template v-if="unlabeled"> · {{ unlabeled }} 条未标记</template>
        </span>
      </PageHead>

      <!-- 降噪漏斗：PRD 02 US-701。数字全部来自 core 的度量接口，不估算 -->
      <div class="card mb-3">
        <div class="sec">
          <h2>降噪漏斗</h2>
          <span class="tiny">
            近 {{ metrics?.window_days || 7 }} 天 · 来源 core 的告警事件与建单表
          </span>
        </div>

        <StateBlock v-if="mLoading" kind="loading" variant="card" :rows="1" />
        <StateBlock v-else-if="mErr" kind="error" title="降噪度量不可用" :desc="mErr">
          <button class="btn ghost sm" @click="loadMetrics">重试</button>
        </StateBlock>
        <template v-else-if="funnel">
          <div class="funnel">
            <div class="fstep">
              <div class="fk">告警总数</div>
              <div class="fv">{{ funnel.total }}</div>
              <div class="fd">窗口内触发事件数</div>
            </div>
            <span class="farrow" aria-hidden="true">→</span>
            <div class="fstep">
              <div class="fk">建单</div>
              <div class="fv">{{ funnel.ticketed }}</div>
              <div class="fd">不含证据孤儿单</div>
            </div>
            <span class="farrow" aria-hidden="true">→</span>
            <div class="fstep">
              <div class="fk">被抑制</div>
              <div class="fv">{{ funnel.silenced }}</div>
              <div class="fd">占触发 {{ (funnel.silencedRate * 100).toFixed(0) }}%</div>
            </div>
            <span class="farrow" aria-hidden="true">→</span>
            <div class="fstep">
              <div class="fk">被合并</div>
              <div class="fv">{{ funnel.merged }}</div>
              <div class="fd">
                <template v-if="funnel.merged">证据单并入宿主</template>
                <template v-else>窗口内没有合并</template>
              </div>
            </div>
          </div>
          <p class="tiny funnelnote">
            口径：被抑制按「事件发生时刻落在静默窗口内」判定（规则 glob + 团队 + 标签，与建单侧同口径）；
            被合并目前只算证据孤儿单并入宿主，incident 合并要看下面「合并准确率」的分母。
            <template v-if="metrics?.health">
              孤儿单未吸收 <b>{{ metrics.health.orphans_open }}</b> 张<template v-if="metrics.health.orphan_oldest_hours">（最久 {{ metrics.health.orphan_oldest_hours.toFixed(1) }} 小时）</template>
              · 触发事件里没打 app_id 的占 {{ (metrics.health.missing_app_rate * 100).toFixed(0) }}%。
            </template>
          </p>
          <!-- 健康度（US-205 / US-703）：维度缺失、低置信合并、锚点升级。
               这几项都是「静默失效」的可见化 —— 取不到维度时引擎会静默回退或不合并，
               不给这些数字，值班就不知道合并其实一直在降级。 -->
          <p v-if="metrics?.health" class="tiny funnelnote">
            维度健康度：缺 cluster 的触发事件占
            <!-- 是否标红由**后端**的 breaching 决定（US-205）。
                 原来这里写 `missing_dim_rate > 0.2` —— 阈值可以在下面那张卡片里改，
                 改完之后这行不会跟着变，于是页面说"没超"、通知却在发。 -->
            <b :class="qualityAlerting ? 'c-warn' : ''">{{ (metrics.health.missing_dim_rate * 100).toFixed(1) }}%</b>
            （cluster 是合并硬边界，缺失时引擎静默回退或不合并）
            · 低置信合并（按 namespace 兜底）<b>{{ metrics.health.low_confidence }}</b> 个活实例
            · 窗口内锚点升级 <b>{{ metrics.health.anchor_up_count }}</b> 次
            · 拆出实例 <b>{{ metrics.health.split_count }}</b> 张。
          </p>
          <!-- 阈值告警的判定结论（US-205）。三种显示必须能区分开：
               ① 没有配置 → 说明这件事**没人管**，不是"没问题"；
               ② 未判定（样本不足 / 规则关闭）→ 说明这一轮**没在判**；
               ③ 已判定 → 显示后端给的结论。 -->
          <p v-if="metrics && !qualityConfigured" class="tiny funnelnote">
            <span class="c-warn">阈值告警未配置</span>：上面这个百分比只是数字，
            没人在它越界时被告警。到下面「数据质量阈值告警」里配一条。
          </p>
          <p v-for="q in qualityRows" :key="q.metric" class="tiny funnelnote">
            <span class="pill" :class="q.state === 'alerting' ? 'warn' : 'idle'">
              {{ q.state === 'alerting' ? '超阈值' : q.state === 'disabled' ? '已关闭' : q.decided ? '正常' : '未判定' }}
            </span>
            {{ q.label }}：{{ q.reason }}
            <template v-if="q.alerted_ever">
              · 第 {{ q.round }} 轮告警<template v-if="q.notified_at">，最近一次 {{ q.notified_at }}</template>
            </template>
            <template v-if="q.state === 'alerting' && q.cooldown_seconds === 0">
              · 规则为「只在首次越界时告警」，持续超阈值不会再提醒
            </template>
          </p>
          <!-- 准确率（US-702）：靠人工标记算出来。**没有标记时显示「暂无标记」**
               而不是 0% / 100% —— 没人标记不等于没问题，这个区别是这组数字
               可信的前提（后端 rate 因此返回 null，前端不能顺手 || 0）。 -->
          <div v-if="metrics?.health" class="accrow">
            <div class="acccell">
              <div class="acclabel">合并准确率</div>
              <div class="accval"
                   :class="accWarn(metrics.health.merge_accuracy.rate, 0.9)">
                {{ accText(metrics.health.merge_accuracy) }}
              </div>
              <div class="accsub">
                <template v-if="metrics.health.merge_accuracy.samples">
                  标记「并错了」{{ metrics.health.merge_accuracy.wrong }} 张
                  / 被并入实例 {{ metrics.health.merge_accuracy.samples }} 张
                </template>
                <template v-else>
                  窗口内没有被并入实例的单，暂无可评价对象
                </template>
              </div>
            </div>
            <div class="acccell">
              <div class="acclabel">误抑制率</div>
              <div class="accval"
                   :class="accWarn(metrics.health.silence_accuracy.rate, 0.1, true)">
                {{ accText(metrics.health.silence_accuracy) }}
              </div>
              <div class="accsub">
                <template v-if="metrics.health.silence_accuracy.effective">
                  标记「不该抑制」{{ metrics.health.silence_accuracy.flagged }} 条
                  / 压住过事件 {{ metrics.health.silence_accuracy.effective }} 条静默
                </template>
                <template v-else>
                  窗口内没有压住过事件的静默，暂无可评价对象
                </template>
                <template v-if="metrics.health.silence_accuracy.orphaned">
                  <br />
                  <span class="c-warn">另有 {{ metrics.health.silence_accuracy.orphaned }} 条标记指向已删除的静默</span>
                </template>
              </div>
            </div>
          </div>
          <p v-if="metrics?.health" class="tiny funnelnote">
            标记在工单详情里点（「并错了」会同时把单拆出实例）。
            准确率只在有标记时才算 —— 没有标记显示「暂无标记」，不是 0% 也不是 100%。
          </p>
        </template>
      </div>

      <div class="filterbar">
        <!-- #13：不再给团队筛选。团队不是路由单位（PRD 02 §0 #9），
             一线只有一个值班面；这里筛了会让值班以为别的团队没事。
             但不能因此就说"看的是全部"：没有全局 alert:read 的人仍被收窄，
             所以按 global_view 分两种说法，别把收窄说成全量。 -->
        <span v-if="globalView" class="pill run" title="团队不是路由单位，所有告警进同一个运维值班面">
          单值班面 · 不看团队
        </span>
        <span v-else class="pill warn" title="你没有全局 alert:read，只看得到可见团队内的告警；这里没筛，但不是全部">
          仅可见团队内 · 不是全部
        </span>
        <input v-model="keyword" class="input" placeholder="搜索规则 / 应用 / 对象…" aria-label="搜索告警" />
        <span class="cnt">共 {{ filteredActive.length }} 条</span>
      </div>

      <div v-if="err" class="card mb-3">
        <StateBlock kind="error" title="告警加载失败" :desc="err">
          <button class="btn ghost sm" @click="load">重试</button>
        </StateBlock>
      </div>

      <template v-else-if="loading">
        <div class="card"><StateBlock kind="loading" :rows="4" /></div>
      </template>

      <template v-else-if="!apps.length">
        <div class="card">
          <StateBlock
            kind="empty"
            title="当前没有告警"
            desc="alertd 在运行，规则已加载；没有事件说明指标都在阈值内。最近一次评估的结果会在下面「最近事件」里出现。"
          />
        </div>
      </template>

      <template v-else-if="!visibleApps.length">
        <div class="card">
          <StateBlock kind="empty" title="没有匹配的告警" desc="换个团队或清空搜索词再试。" />
        </div>
      </template>

      <template v-else>
        <div v-for="a in visibleApps" :key="a.app_id || '_unlabeled'" class="card mb-3">
          <button
            class="apphead"
            :aria-expanded="expanded === a.app_id"
            @click="expanded = expanded === a.app_id ? '' : a.app_id"
          >
            <div class="mid">
              <div class="cell-main inline">
                <span class="mono">{{ a.app_id || '未标记应用' }}</span>
                <span v-if="a.app_tier" class="pill" :class="a.app_tier === 'P0' ? 'bad' : a.app_tier === 'P1' ? 'warn' : 'idle'">{{ a.app_tier }}</span>
                <span v-if="a.app_owner" class="tiny">· {{ a.app_owner }}</span>
              </div>
              <div class="cell-sub">
                <span v-for="s in a.services || []" :key="s" class="capchip">{{ s }}</span>
                <span v-if="!(a.services || []).length" class="tiny">—</span>
              </div>
            </div>
            <div class="right">
              <span v-for="t in a.tickets" :key="t" class="pill run">{{ t }}</span>
              <span class="pill bad">{{ a.firing }} 条告警</span>
              <span class="chev">{{ expanded === a.app_id ? '收起' : '展开' }}</span>
            </div>
          </button>

          <div v-if="expanded === a.app_id" class="tablewrap">
            <table>
              <thead>
                <tr>
                  <th style="width:64px">级别</th>
                  <th>规则</th>
                  <th style="width:130px">对象</th>
                  <th style="width:90px" class="num">触发值</th>
                  <th style="width:96px">持续</th>
                  <th style="width:150px">开始</th>
                  <th style="width:110px">团队</th>
                  <th style="width:96px"></th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="x in detailOf(a.app_id)" :key="x.fingerprint">
                  <td>
                    <span v-if="sevOf(x)" class="tag" :class="sevCls(sevOf(x))">{{ sevOf(x) }}</span>
                    <span v-else class="tiny">—</span>
                  </td>
                  <td>
                    <div class="cell-main">{{ x.rule_name || x.rule_id }}</div>
                    <div class="cell-sub">{{ x.labels?.summary || x.labels?.name || '' }}</div>
                  </td>
                  <td class="mono dim nowrap">{{ x.target || '—' }}</td>
                  <td class="mono num nowrap">{{ x.value.toFixed(2) }}</td>
                  <td class="dim nowrap">{{ since(x.firing_since) }}</td>
                  <td class="mono dim nowrap">{{ fmt(x.firing_since) }}</td>
                  <td class="dim nowrap">{{ x.team_name }}</td>
                  <td class="num">
                    <span v-if="isSilenced(x)" class="pill idle" title="命中静默，不会建单">已静默</span>
                    <button v-else class="btn ghost sm" @click="openSilence(x)">静默</button>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
        </div>
      </template>

      <!-- 最近事件 -->
      <div v-if="!loading && !err" class="card">
        <div class="sec"><h2>最近事件</h2><span class="tiny">firing / resolved，最近 50 条</span></div>
        <div class="tablewrap">
          <table>
            <thead>
              <tr><th style="width:170px">时间</th><th style="width:80px">状态</th><th style="width:150px">应用</th><th>规则</th><th style="width:160px">对象</th></tr>
            </thead>
            <tbody>
              <tr v-for="(e, i) in recent" :key="i">
                <td class="mono dim nowrap">{{ fmt(e.at) }}</td>
                <td><span class="pill" :class="e.status === 'firing' ? 'bad' : 'ok'">{{ e.status === 'firing' ? '触发' : '恢复' }}</span></td>
                <td class="mono dim nowrap">{{ e.app_id || '—' }}</td>
                <td>
                  <div class="cell-main">{{ e.rule_name || e.rule_id }}</div>
                  <div v-if="e.rule_id && e.rule_name" class="cell-sub mono">{{ e.rule_id }}</div>
                </td>
                <td class="mono dim nowrap">{{ e.target || '—' }}</td>
              </tr>
            </tbody>
          </table>
        </div>
        <StateBlock v-if="!recent.length" kind="empty" title="还没有任何告警事件" />
      </div>
    </template>

    <!-- ============ 故障实例 ============ -->
    <!-- 一次故障一个实例：告警并进来、工单挂在下面（方案 B）。
         排序由后端给（急的在前），这里只展示 —— 前端再排一遍就是两套口径。 -->
    <template v-else-if="tab === 'incidents'">
      <PageHead title="故障实例" sub="一次故障一个实例：同类告警并进来、工单挂在下面 —— 点开看合并依据与同实例工单">
        <span class="tiny">
          <template v-if="incSummary">
            共 {{ incSummary.total }} 个<template v-if="incSummary.open"> · 进行中 {{ incSummary.open }}</template>
            <template v-if="incSummary.escalated"> · <b class="c-bad">已升级 {{ incSummary.escalated }}</b></template>
            <template v-if="incSummary.unacked"> · 未确认 {{ incSummary.unacked }}</template>
            <template v-if="incSummary.low_confidence"> · 弱兜底 {{ incSummary.low_confidence }}</template>
          </template>
        </span>
      </PageHead>

      <div class="filterbar">
        <select v-model="incStatus" aria-label="按状态筛选">
          <option value="open">进行中</option>
          <option value="resolved">已恢复</option>
          <option value="closed">已关闭</option>
          <option value="">全部状态</option>
        </select>
        <button class="btn ghost sm" :disabled="incLoading" @click="loadIncidents">刷新</button>
        <span class="cnt">{{ incList.length }} 个</span>
      </div>

      <div v-if="incErr" class="card mb-3">
        <StateBlock kind="error" title="故障实例加载失败" :desc="incErr">
          <button class="btn ghost sm" @click="loadIncidents">重试</button>
        </StateBlock>
      </div>
      <template v-else-if="incLoading && !incList.length">
        <StateBlock kind="loading" variant="card" :rows="4" />
      </template>
      <StateBlock v-else-if="!incList.length" kind="empty"
                  :title="incStatus ? '这个状态下没有故障实例' : '还没有任何故障实例'"
                  desc="实例由告警自动归并产生；同类告警会并进同一个实例" />
      <div v-else class="card inc-table">
        <table>
          <thead>
            <tr>
              <th>状态</th>
              <th>故障类别</th>
              <th>锚点</th>
              <th>共同根因</th>
              <th class="num">告警</th>
              <th class="num">工单</th>
              <th>升级</th>
              <th>最近活动</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="inc in incList" :key="inc.id" class="clickable" @click="openIncident(inc.id)">
              <td>
                <span v-if="incUrgent(inc)" class="pill bad">需处理</span>
                <span v-else class="pill" :class="inc.status === 'open' ? 'run' : 'idle'">
                  {{ incStatusLabel(inc.status) }}
                </span>
                <div v-if="inc.split_count" class="tiny c-warn" :title="`被人工拆走 ${inc.split_count} 张单`">
                  拆过 {{ inc.split_count }}
                </div>
              </td>
              <td>
                <span class="cell-main">{{ inc.fault_class_label || inc.fault_class || '未判定' }}</span>
                <div v-if="inc.scope" class="tiny">{{ inc.scope }}</div>
              </td>
              <td>
                <!-- 锚点越弱越要看得见：namespace 与空锚点是"同 namespace 就当同故障"的来源 -->
                <span class="pill" :class="anchorWeak(inc) ? 'warn' : 'idle'"
                      :title="anchorWeak(inc) ? '弱兜底：这类合并最容易误判' : '硬边界锚点'">
                  {{ anchorName(inc) }}
                </span>
                <div v-if="inc.anchor_up_count" class="tiny">升过 {{ inc.anchor_up_count }} 次</div>
              </td>
              <td>
                <!-- 父子（PRD 05 §#2）：这一列回答"这行是不是一次更大故障的一部分"。
                     判据由后端下发（is_resource / parent_count / child_count），
                     前端不按 anchor_level 自己推 —— 那会和引擎的 scope=global 分支漂移。 -->
                <template v-if="inc.is_resource && inc.child_count">
                  <span class="pill warn" :title="`这是共享资源故障：${inc.child_count} 个业务实例受影响`">
                    覆盖 {{ inc.child_count }} 个症状
                  </span>
                  <div v-if="inc.impacted_apps" class="tiny">影响 {{ inc.impacted_apps }} 个应用</div>
                </template>
                <template v-else-if="inc.parent_count">
                  <span class="pill idle" title="这个实例是某个共享资源故障的症状">属共同根因</span>
                </template>
                <span v-else class="tiny dim">—</span>
              </td>
              <td class="num">{{ inc.alert_count }}</td>
              <td class="num">
                {{ inc.ticket_count || 0 }}<template v-if="inc.firing_count"> / {{ inc.firing_count }} 在响</template>
              </td>
              <td>
                <template v-if="inc.escalation">
                  <span v-if="inc.escalation.escalated" class="pill bad">已升级研发</span>
                  <span v-else-if="inc.escalation.acked" class="pill ok">已确认</span>
                  <span v-else-if="inc.escalation.after_minutes === 0" class="tiny dim">该级别不升级</span>
                  <span v-else class="pill warn">约 {{ fmtRemaining(inc.escalation.remaining_seconds) }}后</span>
                </template>
                <span v-else class="tiny dim">—</span>
              </td>
              <td class="tiny">{{ fmtAgo(inc.updated_at) }}</td>
            </tr>
          </tbody>
        </table>
        <p v-if="incSummary" class="tiny funnelnote">
          排序规则：已升级 → 升级倒计时已到（未确认）→ 告警数多的在前。
          刻意<b>不按告警数打头</b> —— 那个数字大可能只是同一探针刷得勤，值班应先看"有没有人管"。
          「弱兜底」= 靠命名空间或没拿到维度合并的，最容易误并（US-703 的低置信）。
        </p>
      </div>
    </template>

    <!-- ============ 规则 ============ -->
    <template v-else-if="tab === 'rules'">
      <PageHead title="告警规则" sub="来自 gitops 的 alertd-rules ConfigMap；改规则走 PR，alertd 60 秒内热加载" />

      <div class="filterbar">
        <span class="lbl">响应级别</span>
        <select v-model="notifyFilter" aria-label="按响应级别过滤规则">
          <option value="">全部</option>
          <option value="ticket">ticket（建单）</option>
          <option value="evidence">evidence（只做证据）</option>
        </select>
        <span class="cnt">共 {{ rules.length }} 条</span>
      </div>

      <p v-if="ftMapErr" class="tiny mapwarn">
        类别与响应级别读不到（{{ ftMapErr }}），下面的「类别 / 通知」列会显示 —。
        <button class="btn ghost sm" @click="loadFaultMap">重试</button>
      </p>
      <p v-else class="tiny maphint">
        类别与响应级别来自故障树的「规则 → 类别映射」（glob 匹配、长模式优先）。
        一条规则最近 7 天的触发次数与误报标记需要 alertd 的历史统计接口，暂缺。
      </p>

      <div v-if="rulesErr" class="card">
        <StateBlock kind="error" title="规则加载失败" :desc="rulesErr">
          <button class="btn ghost sm" @click="loadRules">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="rulesLoading" class="card"><StateBlock kind="loading" :rows="4" /></div>
      <div v-else-if="!rules.length" class="card">
        <StateBlock
          kind="empty"
          title="没有读到规则"
          desc="core 需要挂载 alertd-rules ConfigMap 到 /etc/alerts。如果 ConfigMap 不存在，这里会是空的。"
        />
      </div>
      <div v-else-if="!ruleGroupNames.length" class="card">
        <StateBlock kind="empty" title="没有符合筛选的规则" desc="换个团队或把响应级别改回「全部」。" />
      </div>
      <template v-else>
        <div v-for="g in ruleGroupNames" :key="g" class="card mb-3">
          <div class="sec">
            <h2>{{ g }}</h2>
            <span class="tiny">{{ ruleGroups[g].length }} 条 · 按类别分组</span>
          </div>
          <div class="tablewrap">
            <table>
              <thead>
                <tr>
                  <th>规则</th><th style="width:110px">类别</th><th style="width:96px">通知</th>
                  <th style="width:70px">级别</th><th style="width:70px" class="num">for</th>
                  <th style="width:116px" class="num">当前在响</th><th style="width:70px">状态</th>
                </tr>
              </thead>
              <tbody>
                <template v-for="r in ruleGroups[g]" :key="r.id">
                  <tr class="clickable" @click="openExpr = openExpr === r.id ? '' : r.id">
                    <td>
                      <div class="cell-main">{{ r.name || r.id }}</div>
                      <div v-if="r.summary" class="cell-sub">{{ r.summary }}</div>
                    </td>
                    <td>
                      <span v-if="ruleMapOf(r).class" class="capchip">{{ classNameOf(ruleMapOf(r).class) || ruleMapOf(r).class }}</span>
                      <span v-else class="tiny">—</span>
                    </td>
                    <td>
                      <span v-if="NOTIFY_META[ruleMapOf(r).notify]" class="pill"
                            :class="NOTIFY_META[ruleMapOf(r).notify].cls"
                            :title="NOTIFY_META[ruleMapOf(r).notify].tip">
                        {{ NOTIFY_META[ruleMapOf(r).notify].label }}
                      </span>
                      <span v-else class="tiny">—</span>
                    </td>
                    <td><span class="pill" :class="r.severity === 'S1' ? 'bad' : r.severity === 'S2' ? 'warn' : 'idle'">{{ r.severity }}</span></td>
                    <td class="mono dim num">{{ r.for_sec ? r.for_sec + 's' : '—' }}</td>
                    <td class="num">
                      <span class="mono">{{ firingOf(r) }}</span>
                      <div v-if="silencedOf(r)" class="tiny">静默 {{ silencedOf(r) }}</div>
                    </td>
                    <td><span class="pill" :class="r.enabled ? 'ok' : 'idle'">{{ r.enabled ? '启用' : '停用' }}</span></td>
                  </tr>
                  <tr v-if="openExpr === r.id">
                    <td colspan="7" class="expr">
                      <pre class="mono">{{ r.expr }}</pre>
                      <div class="tiny">id={{ r.id }} · 数据源 {{ r.datasource || 'vm' }} · 团队 {{ r.team_name || '—' }}</div>
                    </td>
                  </tr>
                </template>
              </tbody>
            </table>
          </div>
        </div>
      </template>
    </template>

    <!-- ============ 通知模板 ============ -->
    <template v-else-if="tab === 'template'">
      <PageHead title="通知模板" sub="飞书卡片与邮件模板的实时预览；配色按严重度走同一口径">
        <button class="btn ghost sm" @click="loadTemplate">刷新</button>
      </PageHead>

      <div class="filterbar">
        <span class="lbl">事件</span>
        <select v-model="tplKind" aria-label="选择事件类型">
          <option v-for="k in TPL_KINDS" :key="k.k" :value="k.k">{{ k.n }}</option>
        </select>
        <span class="lbl">严重度</span>
        <select v-model="tplSeverity" aria-label="选择严重度">
          <option v-for="s in TPL_SEVERITIES" :key="s" :value="s">{{ s }}</option>
        </select>
        <div class="seg" role="group" aria-label="预览渠道">
          <button class="segbtn" :class="{ on: tplView === 'email' }" @click="tplView = 'email'">邮件</button>
          <button class="segbtn" :class="{ on: tplView === 'feishu' }" @click="tplView = 'feishu'">飞书卡片</button>
        </div>
        <span class="cnt">配色：S1/S2 红 · S3 橙 · 恢复绿 · 升级橙 · 更新黄</span>
      </div>

      <div v-if="tplErr" class="card">
        <StateBlock kind="error" title="模板预览加载失败" :desc="tplErr">
          <button class="btn ghost sm" @click="loadTemplate">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="tplLoading" class="card"><StateBlock kind="loading" :rows="4" /></div>
      <template v-else-if="tpl">
        <!-- 邮件：直接渲染返回的 HTML（服务端已做转义） -->
        <div v-if="tplView === 'email'" class="card tplwrap">
          <div class="sec"><h2>邮件预览</h2><span class="tiny">HTML 自包含、内联样式、不用 flex（Outlook 兼容）</span></div>
          <div class="mailpreview" v-html="tpl.email"></div>
        </div>

        <!-- 飞书：给卡片 JSON，可直接粘到机器人调试工具 -->
        <div v-else class="card">
          <div class="sec">
            <h2>飞书卡片</h2>
            <span class="tiny">msg_type=interactive；粘贴到群机器人调试工具即可看效果</span>
            <button class="btn ghost sm" @click="copyCard">复制 JSON</button>
          </div>
          <pre class="mono tpljson">{{ tpl.feishu }}</pre>
        </div>

        <div class="card">
          <div class="sec"><h2>纯文本兜底</h2><span class="tiny">任何渠道都必须能只用标题 + 正文送达</span></div>
          <dl class="dl">
            <dt class="dim">标题</dt><dd>{{ tpl.title }}</dd>
            <dt class="dim">正文</dt><dd class="tplbody">{{ tpl.body }}</dd>
          </dl>
        </div>
      </template>
    </template>

    <!-- ============ 分诊与升级 ============ -->
    <template v-else-if="tab === 'policy'">
      <PageHead title="分诊与升级" sub="一线多久没确认就把研发叫起来；数据质量阈值超了也会主动告警">
        <button class="btn ghost sm" @click="loadPolicies(); loadQuality()">刷新</button>
        <button class="btn sm" :disabled="pSaving || pLoading" @click="savePolicies">保存升级策略</button>
        <button class="btn sm" :disabled="qSaving || qLoading" @click="saveQuality">保存阈值告警</button>
      </PageHead>

      <div v-if="pErr" class="card">
        <StateBlock kind="error" title="策略加载失败" :desc="pErr">
          <button class="btn ghost sm" @click="loadPolicies">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="pLoading" class="card"><StateBlock kind="loading" :rows="3" /></div>
      <template v-else>
        <div class="card mb-3">
          <div class="sec">
            <h2>升级策略</h2>
            <span class="tiny">判据是「未确认」（工单 acknowledged_at 为空），不是「未解决」</span>
          </div>
          <div class="tablewrap">
          <table class="policytbl">
            <thead>
              <tr>
                <th style="width:90px">级别</th>
                <th style="width:150px">升级时长（分钟，0 = 不升级）</th>
                <th style="width:180px">渠道</th>
                <th>说明</th>
                <th style="width:140px">最后修改</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="p in policies" :key="p.severity">
                <td><span class="pill" :class="p.severity === 'S1' ? 'bad' : p.severity === 'S2' ? 'warn' : 'idle'">{{ p.severity }}</span></td>
                <td>
                  <input v-model.number="p.minutes" type="number" min="0" max="1440" class="input minw90" />
                </td>
                <td>
                  <label class="check inlinecheck"><input type="checkbox" v-model="p.im" /> IM</label>
                  <label class="check inlinecheck"><input type="checkbox" v-model="p.phone" /> 电话</label>
                </td>
                <td class="dim">{{ p.note || '—' }}</td>
                <td class="mono tiny dim">{{ p.updated_at || '默认值' }}<template v-if="p.updated_by"> · {{ p.updated_by }}</template></td>
              </tr>
              <tr v-if="!policies.length">
                <td colspan="5"><StateBlock kind="empty" title="还没有策略" desc="core_escalation_policy 表为空；迁移 0037 会写入 S1/S2/S3 默认值。" /></td>
              </tr>
            </tbody>
          </table>
          </div>
          <p class="tiny policy-note">
            升级时长只影响「研发什么时候被叫」，不影响建单。改完立刻生效——core 每轮扫描读库，不缓存。
          </p>
        </div>

        <div class="card mb-3">
          <div class="sec">
            <h2>重启类告警分档</h2>
            <span class="tiny">只读 · 阈值按「同一实例 <template v-if="restartWinText">{{ restartWinText }}</template><template v-else>事件窗</template>内的重启次数」，规则里显式配了 notify 则以规则为准</span>
          </div>
          <table>
            <thead><tr><th style="width:230px">重启次数</th><th style="width:150px">分诊</th><th>含义</th></tr></thead>
            <tbody>
              <tr v-for="(t, i) in restartTiers" :key="i">
                <td class="mono">{{ t.range }}</td>
                <td><span class="pill" :class="t.notify === 'ticket' ? 'warn' : 'idle'">{{ t.notify }}<template v-if="t.severity"> · {{ t.severity }}</template></span></td>
                <td class="dim">{{ t.why }}</td>
              </tr>
            </tbody>
          </table>
        </div>

        <div class="card mb-3">
          <div class="sec">
            <h2>数据质量阈值告警</h2>
            <span class="tiny">超阈值会主动通知一线值班；不是故障实例，没有工单可认领</span>
          </div>

          <div v-if="qErr" class="pad">
            <StateBlock kind="error" title="阈值配置加载失败" :desc="qErr">
              <button class="btn ghost sm" @click="loadQuality">重试</button>
            </StateBlock>
          </div>
          <div v-else-if="qLoading" class="pad"><StateBlock kind="loading" :rows="2" /></div>
          <template v-else>
            <div class="tablewrap">
              <table class="policytbl">
                <thead>
                  <tr>
                    <th style="width:76px">启用</th>
                    <th style="width:190px">指标</th>
                    <th style="width:130px">阈值（%）</th>
                    <th style="width:150px">样本门槛（条）</th>
                    <th style="width:130px">窗口（天）</th>
                    <th style="width:170px">再提醒间隔（分钟）</th>
                    <th style="width:140px">最后修改</th>
                  </tr>
                </thead>
                <tbody>
                  <tr v-for="p in qPolicies" :key="p.metric">
                    <td><label class="check inlinecheck"><input type="checkbox" v-model="p.enabled" /></label></td>
                    <td>{{ p.label || p.metric }}</td>
                    <td><input v-model.number="p.percent" type="number" min="0" max="100" step="0.1" class="input minw90" /></td>
                    <td><input v-model.number="p.min_events" type="number" min="0" class="input minw90" /></td>
                    <td><input v-model.number="p.window_days" type="number" min="1" max="90" class="input minw90" /></td>
                    <td>
                      <input v-model.number="p.cooldown_minutes" type="number" min="0" class="input minw90" />
                      <!-- 0 是个特殊值（只在首次越界时告警），必须显式说清 ——
                           不然运维看到 0 会以为"不提醒"，实际是"只提醒一次"。 -->
                      <div v-if="p.cooldown_minutes === 0" class="tiny dim">只在首次越界时告警</div>
                    </td>
                    <td class="mono tiny dim">{{ p.updated_at || '默认值' }}<template v-if="p.updated_by"> · {{ p.updated_by }}</template></td>
                  </tr>
                  <tr v-if="!qPolicies.length">
                    <td colspan="7"><StateBlock kind="empty" title="还没有阈值规则" desc="core_quality_alert_policy 表为空；迁移 0049 会写入 missing_dim_rate 的默认值。" /></td>
                  </tr>
                </tbody>
              </table>
            </div>

            <!-- 当前判定：**由后端给出**（PRD 02 §0 #11）。页面不自己比阈值。 -->
            <div v-for="p in qPolicies" :key="'st-' + p.metric" class="qstatus">
              <span class="pill" :class="qStatusOf(p.metric)?.state === 'alerting' ? 'warn' : 'idle'">
                {{ qStatusText(qStatusOf(p.metric)) }}
              </span>
              <span class="tiny">{{ qStatusOf(p.metric)?.reason || '尚无判定结论' }}</span>
              <span v-if="qStatusOf(p.metric)?.state_since" class="tiny dim">
                · 状态自 {{ qStatusOf(p.metric).state_since }}
              </span>
              <span v-if="qStatusOf(p.metric)?.alerted_ever" class="tiny dim">
                · 已告警 {{ qStatusOf(p.metric).round }} 轮<template v-if="qStatusOf(p.metric).notified_at">，最近 {{ qStatusOf(p.metric).notified_at }}</template>
              </span>
            </div>

            <p class="tiny policy-note">
              <template v-for="(n, i) in qNotes" :key="i">{{ n }}<br /></template>
              这一项<b>不是故障实例</b>：没有工单可以认领。收到通知的正确动作是
              补齐 cluster 标签，或者把阈值调到与本环境实际相符。
              通知只发一线值班、不走电话 —— 缺失率超阈值是"该安排人修"的信号，不是"系统在烧"。
            </p>
          </template>
        </div>

        <div class="card">
          <div class="sec"><h2>抖动冷却</h2><span class="tiny">只读 · 建单侧行为</span></div>
          <dl class="dl">
            <dt class="dim">冷却期</dt>
            <dd>{{ flapSec / 60 }} 分钟</dd>
            <dt class="dim">适用范围</dt>
            <dd>同一 fingerprint resolved 后再次 firing；同一个故障实例下的新增告警不受限制</dd>
            <dt class="dim">抖动标记</dt>
            <dd>同一告警 1 小时内复发 ≥3 次 → 标 flapping，提示调阈值或加 for</dd>
          </dl>
        </div>
      </template>
    </template>

    <!-- ============ 静默 ============ -->
    <template v-else-if="tab === 'silence'">
      <PageHead title="告警静默" sub="命中静默的告警只记事件、不建单；到期自动失效">
        <button class="btn ghost sm" @click="loadSilences">刷新</button>
      </PageHead>

      <div v-if="silencesErr" class="card">
        <StateBlock kind="error" title="静默加载失败" :desc="silencesErr">
          <button class="btn ghost sm" @click="loadSilences">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="silencesLoading" class="card"><StateBlock kind="loading" :rows="3" /></div>
      <div v-else-if="!silences.length" class="card">
        <StateBlock kind="empty" title="没有静默规则" desc="在「活跃告警」里展开任一应用，点某条告警的「静默」就能建一条。" />
      </div>
      <div v-else class="card">
        <div class="tablewrap">
          <table>
            <thead>
              <tr>
                <th style="width:90px">状态</th><th>规则模式</th><th style="width:110px">团队</th>
                <th style="width:150px">标签</th><th style="width:160px">到期</th>
                <th style="width:96px" class="num">当前命中</th><th>原因</th>
                <th style="width:110px">创建人</th><th style="width:80px"></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="sn in silences" :key="sn.id" :class="{ umuted: !sn.active }">
                <td><span class="pill" :class="sn.active ? 'run' : 'idle'">{{ sn.active ? '生效中' : '已过期' }}</span></td>
                <td class="mono">{{ sn.rule_pattern || '（不限）' }}</td>
                <td class="dim">{{ sn.team || '—' }}</td>
                <td class="mono dim">{{ sn.label_key ? sn.label_key + '=' + sn.label_value : '—' }}</td>
                <td class="dim mono">{{ fmtTime(sn.ends_at) }}</td>
                <td class="num">
                  <span v-if="silenceHits(sn) !== null" class="mono" :title="`当前有 ${silenceHits(sn)} 条活跃告警落在本静默内`">
                    {{ silenceHits(sn) }}
                  </span>
                  <span v-else class="tiny">—</span>
                </td>
                <td class="dim">{{ sn.reason || '—' }}</td>
                <td class="dim">{{ sn.created_by }}</td>
                <td class="num">
                  <button v-if="sn.active" class="btn ghost sm" @click="removeSilence(sn)">解除</button>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <p class="tiny silnote">
          「当前命中」是此刻落在该静默内的活跃告警数（按规则 glob + 团队 + 标签判定，与后端抑制口径一致）；
          静默期间累计吞掉多少条要后端按静默 id 统计历史事件，接口还没有。
        </p>
      </div>
    </template>

    <!-- ============ 通知与值班 ============ -->
    <template v-else-if="tab === 'notify'">
      <PageHead title="通知与值班" sub="告警通知先发给当班的人，再兜底发到群；出了问题要能叫到具体的人">
        <button class="btn ghost sm" @click="loadShifts">刷新</button>
        <button class="btn sm" @click="openShiftForm">排班</button>
      </PageHead>

      <div v-if="shiftsErr" class="card">
        <StateBlock kind="error" title="值班表加载失败" :desc="shiftsErr">
          <button class="btn ghost sm" @click="loadShifts">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="shiftsLoading" class="card"><StateBlock kind="loading" :rows="3" /></div>
      <template v-else>
        <!-- 现在谁在班：这一页最需要一眼看到的东西，放最上面 -->
        <div class="card mb-3">
          <div class="onduty">
            <div class="odk">此刻在班</div>
            <template v-if="onDuty.length">
              <div class="odlist">
                <div v-for="s in onDuty" :key="s.id" class="odperson">
                  <span class="odname">{{ s.person }}</span>
                  <span class="pill" :class="s.role === 'oncall' ? 'run' : 'idle'">{{ s.role === 'oncall' ? '值班' : '研发' }}</span>
                  <span class="odch tiny">{{ shiftChannels(s).join(' · ') || '渠道未填' }}</span>
                </div>
              </div>
              <div class="odhand">
                下一次交接 <b>{{ fmtTime(nextHandover) }}</b>
                <template v-if="handoverLeft"> · {{ handoverLeft }}</template>
              </div>
            </template>
            <div v-else class="odnone">
              当前没有排班 —— 通知会退回到群兜底（ops-oncall / dev-group），不会漏，但叫不到具体的人。
            </div>
          </div>
        </div>

        <!-- 轮换规则（#7 后半）：写一条规则，平台按间隔把班次铺出来。
             放在班次表之前 —— 这一页真正要回答的是"现在是谁、下一班是谁"，
             而那是规则算出来的；班次表是产物，排在后面。
             当前/下一班一律读后端下发的 current/next，前端不自己算轮次。 -->
        <div class="card mb-3">
          <div class="rhead">
            <div>
              <b>轮换规则</b>
              <span class="tiny">写一条规则（起点 + 每人值多久 + 成员顺序），平台按固定间隔自动铺班</span>
            </div>
            <button class="btn ghost sm" @click="openRosterForm(null)">新建规则</button>
          </div>

          <div v-if="rosterErr" class="pad">
            <StateBlock kind="error" title="轮换规则加载失败" :desc="rosterErr">
              <button class="btn ghost sm" @click="loadRosters">重试</button>
            </StateBlock>
          </div>
          <div v-else-if="rosterLoading" class="pad"><StateBlock kind="loading" :rows="2" /></div>
          <div v-else-if="!rosters.length" class="pad">
            <p class="tiny">
              还没有轮换规则 —— 现在只能一班班手排。配一条规则后，平台会按固定间隔把班次铺出来，
              并且每刷一次页面都能看到"此刻该谁、下一班是谁"。
            </p>
          </div>
          <div v-else class="tablewrap">
            <table>
              <thead>
                <tr>
                  <th style="width:64px">状态</th><th style="width:72px">角色</th><th>规则名</th>
                  <th style="width:78px">周期</th><th style="width:88px">成员</th>
                  <th style="width:150px">此刻该谁</th><th style="width:150px">下一班</th>
                  <th style="width:72px">已铺</th><th style="width:160px"></th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="r in rosters" :key="r.id">
                  <td>
                    <span v-if="!r.enabled" class="pill idle">未启用</span>
                    <span v-else-if="rosterNowOf(r) && rosterNowOf(r).skipped" class="pill warn">今日跳过</span>
                    <span v-else-if="rosterNowOf(r)" class="pill run">生效中</span>
                    <span v-else class="pill idle">无成员</span>
                  </td>
                  <td>{{ r.role === 'oncall' ? '值班' : '研发' }}</td>
                  <td>
                    <b>{{ r.name }}</b>
                    <div class="cell-sub mono">{{ fmtTime(r.anchor_at) }} 起 · 每次铺 {{ r.horizon_days }} 天</div>
                  </td>
                  <td class="tiny">{{ unitLabel(r.unit_seconds) }}</td>
                  <td class="tiny">
                    {{ (r.members || []).map((m) => m.person).join(' → ') || '—' }}
                  </td>
                  <td>
                    <!-- 被跳过的槽位**也显示**（后端标了 skipped）：规则表里写着
                         "现在该轮到张三"、页面上却是空的，看的人只会以为规则没生效。 -->
                    <template v-if="r.current">
                      <b>{{ r.current.person }}</b>
                      <div class="cell-sub">
                        {{ r.current.skipped ? '今天被跳过，不排班' : '轮到第 ' + (r.current.idx + 1) + " 位" }}
                      </div>
                    </template>
                    <span v-else class="dim tiny">—</span>
                  </td>
                  <td>
                    <template v-if="r.next">
                      <b>{{ r.next.person }}</b>
                      <div class="cell-sub mono">{{ fmtTime(r.next.starts_at) }}</div>
                    </template>
                    <!-- 没有下一班要照实说清是哪一种：全被跳过、还是压根没成员。
                         写成一个短横线的话，读的人分不清"没配"与"跳完了"。 -->
                    <span v-else class="dim tiny">后续全被跳过</span>
                  </td>
                  <td class="num tiny">{{ r.slot_count || 0 }}</td>
                  <td class="num">
                    <button class="btn ghost sm" @click="applyRoster(r)">续铺</button>
                    <button class="btn ghost sm" @click="openRosterForm(r)">编辑</button>
                    <button class="btn ghost sm" @click="removeRoster(r)">删除</button>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
          <p v-if="rosters.length" class="tiny notifynote">
            轮换判据只有三个数：<b>起点</b>（同时是交接时刻）、<b>每人值多久</b>、<b>第几轮</b>。
            所以"今天该谁"随时可复算。「跳过日期」只让那天不排班，<b>不改变轮次下标</b> ——
            否则"今天该谁"会取决于历史上跳过过哪几天，事后没人算得出来。
            自动铺的班次带规则名；人工排的班次不受规则管辖，续铺与删除都不会碰它们。
          </p>
        </div>

        <!-- 全部班次（含历史）：交接记录要能回查，所以不隐藏过去 -->
        <div v-if="!shifts.length" class="card">
          <StateBlock kind="empty" title="还没有排班" desc="点右上角「排班」建第一班；排上之后，告警升级会优先通知当班的人。" />
        </div>
        <div v-else class="card">
          <div class="tablewrap">
            <table>
              <thead>
                <tr>
                  <th style="width:80px">状态</th><th style="width:72px">角色</th><th>值班人</th>
                  <th style="width:150px">渠道</th><th style="width:170px">开始</th><th style="width:170px">结束</th>
                  <th>备注</th><th style="width:110px">创建人</th><th style="width:72px"></th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="s in shifts" :key="s.id" :class="{ umuted: !s.active_now }">
                  <td>
                    <span v-if="s.active_now" class="pill run">在班</span>
                    <span v-else class="pill idle">未生效</span>
                  </td>
                  <td>{{ s.role === 'oncall' ? '值班' : '研发' }}</td>
                  <td>
                    <b>{{ s.person }}</b>
                    <div v-if="s.email" class="cell-sub mono">{{ s.email }}</div>
                  </td>
                  <td class="tiny">{{ shiftChannels(s).join(' · ') || '—' }}</td>
                  <td class="mono dim">{{ fmtTime(s.starts_at) }}</td>
                  <td class="mono dim">{{ fmtTime(s.ends_at) }}</td>
                  <td class="dim">{{ s.note || '—' }}</td>
                  <td class="dim">{{ s.created_by || '—' }}</td>
                  <td class="num">
                    <button class="btn ghost sm" @click="removeShift(s)">删除</button>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
          <p class="tiny notifynote">
            通知的接收者 = 群兜底（ops-oncall / dev-group）+ 此刻在班的人。同一个故障对多个人只发一次
            （按「故障 + 收件人 + 渠道 + 事件类型」去重），所以多排一个人不会让通知翻倍；
            但交接后换了人，新当班人会重新收到一次 —— 这是故意的，交接就是为了让接手的人知道。
          </p>
        </div>
      </template>
    </template>

    <!-- ============ 建静默弹窗 ============ -->
    <Transition name="md">
      <div v-if="silenceFor" class="modal-bg" @click.self="silenceFor = null">
        <div class="modal" role="dialog" aria-modal="true">
          <h3>静默告警</h3>
          <div class="mb">
            <div class="fld">
              <label>规则</label>
              <div class="mono readonly">{{ silenceFor.rule_name || silenceFor.rule_id }}</div>
            </div>
            <div class="fld">
              <label>团队</label>
              <div class="dim readonly">{{ silenceFor.team_name || '（不限）' }}</div>
            </div>
            <div class="fld">
              <label for="silence-duration">时长</label>
              <select id="silence-duration" v-model="silenceForm.duration">
                <option value="1h">1 小时</option>
                <option value="4h">4 小时</option>
                <option value="24h">24 小时</option>
                <option value="7d">7 天</option>
              </select>
            </div>
            <div class="fld">
              <label for="silence-reason">原因（给自己和别人留个交代）</label>
              <input id="silence-reason" v-model="silenceForm.reason" placeholder="如：正在发布 serving v2，5xx 预期内" />
            </div>
            <p class="tiny">命中范围内同名规则的告警不再建单，但事件仍记录；到期自动失效。</p>
          </div>
          <div class="mf">
            <button class="btn ghost sm" @click="silenceFor = null">取消</button>
            <button class="btn sm" @click="submitSilence">静默</button>
          </div>
        </div>
      </div>
    </Transition>

    <!-- ============ 排班弹窗 ============ -->
    <Transition name="md">
      <div v-if="showShiftForm" class="modal-bg" @click.self="showShiftForm = false">
        <div class="modal" role="dialog" aria-modal="true">
          <h3>排一班</h3>
          <div class="mb">
            <div class="fld">
              <label for="shift-role">角色</label>
              <select id="shift-role" v-model="shiftForm.role">
                <option value="oncall">值班（一线，可收电话）</option>
                <option value="dev">研发（二线，升级才找）</option>
              </select>
            </div>
            <div class="fld">
              <label for="shift-person">值班人</label>
              <input id="shift-person" v-model="shiftForm.person" placeholder="如：费皓斌" />
            </div>
            <div class="fld">
              <label for="shift-email">邮箱</label>
              <input id="shift-email" v-model="shiftForm.email" placeholder="fei.haobin@example.com" />
            </div>
            <div class="fld">
              <label for="shift-im">IM webhook</label>
              <input id="shift-im" v-model="shiftForm.im_webhook" placeholder="留空则用群 webhook 兜底" />
            </div>
            <div class="fld">
              <label for="shift-phone">电话</label>
              <input id="shift-phone" v-model="shiftForm.phone" placeholder="只用于值班角色的电话升级" />
            </div>
            <div class="fld">
              <label for="shift-start">开始</label>
              <input id="shift-start" type="datetime-local" v-model="shiftForm.starts_at" />
            </div>
            <div class="fld">
              <label for="shift-end">结束（不含）</label>
              <input id="shift-end" type="datetime-local" v-model="shiftForm.ends_at" />
            </div>
            <div class="fld">
              <label for="shift-note">备注</label>
              <input id="shift-note" v-model="shiftForm.note" placeholder="如：本周值班 / 替李维的班" />
            </div>
            <p class="tiny">
              结束时间不含（半开区间）：后一班在结束那一刻接手，不会出现两人都算在班或都不在班。
              至少要填一个联系方式，否则这一班叫不到人。与已有同角色班次重叠时允许保存（双人值班），但会提示。
            </p>
          </div>
          <div class="mf">
            <button class="btn ghost sm" @click="showShiftForm = false">取消</button>
            <button class="btn sm" @click="submitShift">保存</button>
          </div>
        </div>
      </div>
    </Transition>

    <!-- ============ 轮换规则弹窗 ============ -->
    <Transition name="md">
      <div v-if="showRosterForm" class="modal-bg" @click.self="showRosterForm = false">
        <div class="modal wide" role="dialog" aria-modal="true">
          <h3>{{ rosterForm.id ? '编辑轮换规则' : '新建轮换规则' }}</h3>
          <div class="mb">
            <div class="fld">
              <label for="roster-role">角色</label>
              <select id="roster-role" v-model="rosterForm.role">
                <option value="oncall">值班（一线，可收电话）</option>
                <option value="dev">研发（二线，升级才找）</option>
              </select>
            </div>
            <div class="fld">
              <label for="roster-name">规则名</label>
              <input id="roster-name" v-model="rosterForm.name" placeholder="如：一线运维值班" />
            </div>
            <div class="fld">
              <label for="roster-unit">每人值多久</label>
              <select id="roster-unit" v-model.number="rosterForm.unit_seconds">
                <option v-for="u in UNIT_OPTIONS" :key="u.seconds" :value="u.seconds">{{ u.label }}</option>
              </select>
            </div>
            <div class="fld">
              <label for="roster-anchor">轮换起点（同时是交接时刻）</label>
              <input id="roster-anchor" type="datetime-local" v-model="rosterForm.anchor_at" />
            </div>
            <div class="fld">
              <label for="roster-horizon">每次铺多少天</label>
              <input id="roster-horizon" type="number" min="1" max="366" v-model.number="rosterForm.horizon_days" />
            </div>
            <div class="fld">
              <label for="roster-skip">跳过日期</label>
              <input id="roster-skip" v-model="rosterForm.skip_dates" placeholder="YYYY-MM-DD，多个用逗号分隔（如 2027-01-01, 2027-02-17）" />
            </div>
            <div class="fld">
              <label for="roster-note">备注</label>
              <input id="roster-note" v-model="rosterForm.note" placeholder="如：大小周，节假日在「跳过日期」里排" />
            </div>
            <label class="rosterchk">
              <input type="checkbox" v-model="rosterForm.enabled" />
              <span>启用（保存后立即按上述规则铺班）</span>
            </label>

            <div class="rostermembers">
              <div class="rmhead">
                <b>轮换成员</b>
                <span class="tiny">顺序即轮次：第 1 个人值第 1 班，依次轮。可上下调整。</span>
                <button class="btn ghost sm" @click="addRosterMember">加一个人</button>
              </div>
              <div v-for="(m, i) in rosterForm.members" :key="i" class="rmrow">
                <div class="rmidx">{{ i + 1 }}</div>
                <input v-model="m.person" placeholder="姓名" aria-label="成员姓名" />
                <input v-model="m.email" placeholder="邮箱" aria-label="成员邮箱" />
                <input v-model="m.im_webhook" placeholder="IM webhook（留空用群兜底）" aria-label="成员 IM webhook" />
                <input v-model="m.phone" placeholder="电话（只值班角色用）" aria-label="成员电话" />
                <div class="rmops">
                  <button class="btn ghost sm" @click="moveRosterMember(i, -1)" :disabled="i === 0" title="上移">↑</button>
                  <button class="btn ghost sm" @click="moveRosterMember(i, 1)" :disabled="i === rosterForm.members.length - 1" title="下移">↓</button>
                  <button class="btn ghost sm" @click="removeRosterMember(i)">删</button>
                </div>
              </div>
            </div>

            <p class="tiny">
              保存后会**立刻铺一次班**（从现在起，铺 {{ rosterForm.horizon_days }} 天），
              不铺的话规则看着配好了、通知却叫不到人。之后点「续铺」可以接着往后铺。
              「跳过日期」只让那些天不排班，不改变轮次 —— 所以"今天该谁"随时能复算。
              每个成员至少要有一个联系方式，否则轮到他那班叫不到人。
            </p>
          </div>
          <div class="mf">
            <button class="btn ghost sm" @click="showRosterForm = false">取消</button>
            <button class="btn sm" :disabled="rosterSaving" @click="submitRoster">
              {{ rosterSaving ? '保存中…' : '保存并铺班' }}
            </button>
          </div>
        </div>
      </div>
    </Transition>

    <!-- 实例详情抽屉：合并依据 + 同实例工单。
         工单用路由跳过去（不在这里改状态）—— 工单的操作都在工单页，
         两个地方都能改状态的话，权限与「谁改的」很快就说不清了。 -->
    <UiDrawer :open="!!incOpen || incOpenLoading" @close="closeIncidentDrawer">
      <template v-if="incOpenLoading">
        <StateBlock kind="loading" variant="card" :rows="3" />
      </template>
      <template v-else-if="incOpen">
        <h3 class="mb-2">故障实例</h3>
        <div class="inline mb-2">
          <span class="pill" :class="incOpen.status === 'open' ? 'run' : 'idle'">{{ incStatusLabel(incOpen.status) }}</span>
          <span class="pill" :class="anchorWeak(incOpen) ? 'warn' : 'idle'">{{ anchorName(incOpen) }}</span>
          <span class="pill idle">{{ incOpen.fault_class_label || incOpen.fault_class || '未判定' }}</span>
          <span class="pill idle">{{ incOpen.alert_count }} 条告警</span>
          <span v-if="incOpen.split_count" class="pill warn">被拆走过 {{ incOpen.split_count }} 张</span>
          <span v-if="incOpen.anchor_up_count" class="pill idle">锚点升过 {{ incOpen.anchor_up_count }} 次</span>
          <!-- 复发代际（ADR 0002 Q3）：recur_count=0 时不显示 —— 没复发过的实例
               写「第 1 轮」等于没说，还会让人误以为这是每条实例都有的字段。 -->
          <span v-if="incOpen.recur_count" class="pill warn">已复发 {{ incOpen.recur_count }} 次 · 第 {{ incOpen.round || 2 }} 轮</span>
          <span v-if="incOpen.merge_back_count" class="pill idle">被并回 {{ incOpen.merge_back_count }} 张</span>
        </div>

        <div class="dsec">
          <h3>锚点维度<span class="tiny">合并靠这些维度定位；缺失的那几级引擎会静默回退</span></h3>
          <div v-if="Object.keys(incOpen.dims || {}).length" class="inline">
            <span v-for="(v, k) in incOpen.dims" :key="k" class="pill idle">{{ k }}: {{ v }}</span>
          </div>
          <div v-else class="tiny c-warn">没有拿到任何维度 —— 这类实例的合并依据最弱，请重点核对</div>
          <div v-if="incOpen.scope" class="tiny">作用域：{{ incOpen.scope }}</div>
        </div>

        <div class="dsec">
          <h3>升级</h3>
          <div v-if="incOpen.escalation" class="escbox" :class="incOpen.escalation.escalated ? 'bad' : incOpen.escalation.acked ? 'ok' : 'warn'">
            <div class="escline">
              <span v-if="incOpen.escalation.escalated" class="pill bad">已升级研发</span>
              <span v-else-if="incOpen.escalation.acked" class="pill ok">已确认接手，不会升级</span>
              <span v-else-if="incOpen.escalation.after_minutes === 0" class="pill idle">该级别不升级</span>
              <span v-else class="pill warn">未确认 · 约 {{ fmtRemaining(incOpen.escalation.remaining_seconds) }}后升级研发</span>
            </div>
          </div>
          <div v-else class="tiny dim">暂无升级策略信息</div>
        </div>

        <!-- 父子关联（PRD 05 §#2 / US-304）：核心是"10 个症状 = 1 个共同根因"。
             父与子分两块：运维顺着"共同根因"往上找该修什么，顺"受影响实例"
             往下看这次波及了谁。两个方向都从后端下发，不由前端互推。 -->
        <div class="dsec">
          <h3>
            共同根因
            <span class="tiny">共享资源出问题时，下面这些症状其实是一次故障</span>
          </h3>
          <template v-if="(incOpen.parents || []).length">
            <div class="linkrow" v-for="p in incOpen.parents" :key="p.id" @click="openIncident(p.id)">
              <span class="pill" :class="p.status === 'open' ? 'run' : 'idle'">共同根因</span>
              <span class="linkrow-title">{{ p.fault_class_label || p.fault_class || '未判定' }}</span>
              <span class="pill idle">{{ p.anchor_label || p.anchor_level || '无锚点' }}</span>
              <span class="tiny dim">{{ p.alert_count }} 条告警</span>
              <span class="tiny dim">{{ p.status === 'open' ? '仍在进行' : '已恢复' }}</span>
            </div>
            <p class="tiny">
              这个实例是上面那次共享资源故障的<b>症状</b>。修根因比修症状有用 ——
              根因恢复后，这里的告警通常会跟着退。
            </p>
          </template>
          <div v-else-if="incOpen.is_resource" class="tiny dim">
            这本身就是共享资源实例（共同根因），不是谁的症状。
          </div>
          <div v-else class="tiny dim">
            没有上游共同根因。这是一次独立的故障 —— 也可能只是资源告警还没到。
          </div>
        </div>

        <div class="dsec">
          <h3>
            受影响实例
            <span class="tiny">
              <template v-if="incOpen.is_resource">共 {{ (incOpen.children || []).length }} 个</template>
              <template v-else>共享资源故障才会往下挂症状实例</template>
            </span>
          </h3>
          <template v-if="(incOpen.children || []).length">
            <div class="linkrow" v-for="c in incOpen.children" :key="c.id" @click="openIncident(c.id)">
              <span class="pill idle">症状</span>
              <span class="linkrow-title">{{ c.fault_class_label || c.fault_class || '未判定' }}</span>
              <span class="pill" :class="anchorWeak(c) ? 'warn' : 'idle'">{{ c.anchor_label || c.anchor_level || '无锚点' }}</span>
              <span class="tiny dim">{{ c.alert_count }} 条告警 · {{ c.ticket_count || 0 }} 张单</span>
              <span class="tiny" :class="c.status === 'open' ? 'c-warn' : 'dim'">
                {{ c.status === 'open' ? '仍在响' : '已恢复' }}
              </span>
            </div>
            <p class="tiny">
              这些实例各自保留自己的锚点、工单与订阅者 —— 父子只是"同一次故障"的记法，
              不是把它们并成一张单。通知父子各自按状态变化发（ADR 0002 Q3：
              取消父子抑制），只是每条都归并成一条、不按成员重复叫人。
              <template v-if="incOpen.impacted_apps">
                本次影响 <b>{{ incOpen.impacted_apps }}</b> 个应用。
              </template>
            </p>
          </template>
          <div v-else-if="incOpen.is_resource" class="tiny dim">
            还没关联到症状实例 —— 可能是这些业务告警还没到，或证据门没查到依赖关系。
          </div>
          <div v-else class="tiny dim">
            这是业务实例：受影响的是它自己，不往下挂实例。
          </div>
        </div>

        <!-- 重启次数与时间分布（US-204）：验收要求就是"incident 上有重启次数
             与时间分布"，所以这块挂在**实例**上而不是只挂在工单上。
             不是重启类故障时后端不下发 restart，这里整块不出现。 -->
        <RestartBlock :restart="incOpen.restart" />

        <div class="dsec">
          <h3>合并依据<span class="tiny">并错了这是唯一能复盘的东西</span></h3>
          <div v-if="incMergeReason(incOpen.merge_decision)" class="mergebody tiny">
            {{ incMergeReason(incOpen.merge_decision) }}
            <div v-if="incOpen.merge_decision && incOpen.merge_decision.candidates" class="dim">
              候选实例数：{{ incOpen.merge_decision.candidates }}
            </div>
          </div>
          <div v-else class="tiny dim">没有合并决策记录</div>
        </div>

        <div class="dsec">
          <h3>实例下的工单<span class="tiny">{{ (incOpen.tickets || []).length }} 张</span></h3>
          <div v-if="(incOpen.tickets || []).length" class="inc_tickets">
            <div v-for="t in incOpen.tickets" :key="t.id" class="incrow">
              <span class="mono tiny">{{ t.code }}</span>
              <span class="incrow-title">{{ t.title }}</span>
              <span class="pill" :class="t.severity === 'S1' ? 'bad' : t.severity === 'S2' ? 'warn' : 'idle'">{{ t.severity }}</span>
              <button class="btn ghost sm" @click="gotoTicket(t.id)">打开</button>
            </div>
            <div v-if="incOpen.tickets.some(t => t.status === 'open')" class="inline" style="margin-top: 8px">
              <button class="btn sm" :disabled="incAcking" @click="ackIncidentGroup">
                {{ incAcking ? '确认中…' : '确认接手整组' }}
              </button>
              <span class="tiny">一次把本实例下待处理的工单都变成处理中，并停掉升级倒计时</span>
            </div>
          </div>
          <div v-else class="tiny dim">这个实例下还没有工单</div>
          <p class="tiny">
            告警先归并成实例，工单挂在实例下面。要拆单 / 标「并错了」请在工单详情里操作 ——
            那是跟着具体某张单的判断，不是对整个实例的。
          </p>
        </div>

        <!-- 实例级根因分析（ADR 0002 Q6）：一次调查覆盖整个实例的成员告警，
             采纳后根因写回整组未关闭的工单 —— 所以入口在实例上，不是某一张单上。 -->
        <div v-if="incRCAEnabled || incRCA.length" class="dsec">
          <h3>
            AI 实例级根因分析
            <span v-if="incRCA.length" class="tiny">{{ incRCA.length }} 次调查</span>
            <button
              v-if="incRCAEnabled"
              class="btn ghost sm push"
              :disabled="incRCABusy || incRCA.some(f => f.status === 'pending' || f.status === 'running')"
              @click="runIncidentRCA"
            >
              {{ incRCA.length ? '重新分析整组' : '分析整个实例' }}
            </button>
          </h3>
          <div v-if="!incRCA.length" class="tiny">
            还没有分析结果。点「分析整个实例」后，模型会拿本实例下全部告警去查指标、日志和链路。
          </div>
          <div v-for="f in incRCA" :key="f.id" class="finding">
            <div class="tiny inline">
              <span>{{ fmt(f.started_at) }}</span>
              <span class="mono">{{ f.model }}</span>
              <span>{{ f.trigger === 'manual' ? '手动触发' : '自动触发' }}</span>
              <span class="pill" :class="incRCAStatus(f.status).cls">{{ incRCAStatus(f.status).label }}</span>
              <span v-if="f.accepted_at" class="pill ok">已采纳</span>
              <span v-if="f.stale" class="pill warn" title="本次调查开始后证据又变了，跑完会自动补一次">
                证据已变化
              </span>
              <span v-if="f.incident_id" class="pill idle" title="这条调查覆盖整个故障实例">整组</span>
            </div>
            <div v-if="f.needs_review" class="review">
              <b>这条结论待复核</b>
              <div class="tiny">
                采纳之后锚点升级了（根因类别变了），结论可能不再成立。
                系统<strong>没有</strong>自动覆盖 —— 需要你确认是否重新分析。
              </div>
              <button v-if="incRCAEnabled" class="btn ghost sm" :disabled="incRCABusy" @click="runIncidentRCA">
                重新分析
              </button>
            </div>
            <div v-else-if="f.review_skip_reason" class="review exempt">
              <b>这次锚点升级已评估，无需复核</b>
              <div class="tiny">{{ f.review_skip_reason }}</div>
            </div>
            <div v-if="f.status === 'failed'" class="tiny err">{{ f.error }}</div>
            <template v-else-if="f.analysis">
              <div class="pre">{{ incPlain(f.summary) }}</div>
              <details v-if="f.summary !== f.analysis" class="fold">
                <summary class="tiny">展开完整分析（含证据与验证方法）</summary>
                <div class="pre quote">{{ incPlain(f.analysis) }}</div>
              </details>
              <div v-if="(f.alert_snapshot || []).length" class="tiny">
                本次结论基于整组 {{ f.alert_snapshot.length }} 条告警
              </div>
              <div v-if="!f.accepted_at && f.status === 'done'" class="inline">
                <button class="btn ghost sm" :disabled="incRCABusy" @click="acceptIncidentRCA(f)">
                  采纳为整组根因
                </button>
                <span class="tiny">写回本实例下所有未关闭工单的根因字段</span>
              </div>
            </template>
            <div v-else class="tiny">
              {{ f.status === 'pending' ? '排队中（等并列告警到齐）' : '调查中，稍后自动刷新' }}
            </div>
            <!-- 影子引擎（多 Agent）结论：只读对照，不参与采纳 / 自愈 / 通知 -->
            <div v-if="f.shadow" class="shadowbox">
              <div class="tiny inline">
                <span class="pill idle" title="影子引擎只入库对照，不改正式结论">影子引擎 · {{ f.shadow.engine }}</span>
                <span class="pill" :class="incRCAStatus(f.shadow.status).cls">{{ incRCAStatus(f.shadow.status).label }}</span>
                <span v-if="INC_VERDICT[f.shadow.verdict]" class="pill" :class="INC_VERDICT[f.shadow.verdict].cls">{{ INC_VERDICT[f.shadow.verdict].label }}</span>
                <span v-if="f.shadow.duration_ms" class="tiny">耗时 {{ (f.shadow.duration_ms / 1000).toFixed(0) }}s</span>
                <span v-if="f.shadow.agent_trace && f.shadow.agent_trace.total_tokens" class="tiny">{{ f.shadow.agent_trace.total_tokens }} tokens</span>
              </div>
              <div v-if="f.shadow.status === 'failed'" class="tiny err">{{ f.shadow.error }}</div>
              <template v-else-if="f.shadow.analysis">
                <div class="pre">{{ incPlain(f.shadow.summary) }}</div>
                <details v-if="f.shadow.summary !== f.shadow.analysis" class="fold">
                  <summary class="tiny">展开影子完整分析</summary>
                  <div class="pre quote">{{ incPlain(f.shadow.analysis) }}</div>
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
      </template>
    </UiDrawer>
  </div>
</template>

<style scoped>
/* 降噪漏斗：4 段 + 箭头。窄屏隐藏箭头（纯装饰），卡片自动换行 */.funnel { display: flex; align-items: stretch; gap: 10px; padding: 14px 18px 0; flex-wrap: wrap; }
.fstep {
  flex: 1 1 150px; min-width: 0;
  border: 1px solid var(--border); border-radius: var(--r-md);
  padding: 10px 12px; background: var(--surface);
}
.fstep .fk { font-size: var(--fs-micro); color: var(--text-3); display: flex; align-items: center; gap: 6px; }
.fstep .fv { font-size: 22px; font-weight: 600; line-height: 1.3; margin: 4px 0 2px; letter-spacing: -.3px; }
.fstep .fd { font-size: var(--fs-micro); color: var(--text-3); line-height: 1.5; }
/* 待接的一段：虚线 + 降调，避免被误读成「0」 */
.fstep.pending { border-style: dashed; background: var(--surface-2); }
.fstep.pending .fv { color: var(--text-3); }
.farrow { align-self: center; color: var(--text-3); font-size: 14px; flex: 0 0 auto; }
.funnelnote { padding: 10px 18px 14px; line-height: 1.6; }
/* 准确率两格（US-702）：无标记时数值位置显示「暂无标记」，用 idle 色而不是红/绿 ——
   它不是"好"也不是"坏"，是"还不知道"，用评价色会误导。 */
.accrow { display: flex; gap: 12px; padding: 0 18px 12px; flex-wrap: wrap; }
.acccell { flex: 1 1 200px; min-width: 180px; padding: 10px 12px; border: 1px solid var(--line, #e5e7eb); border-radius: 8px; }
.acclabel { font-size: 12px; color: var(--dim, #6b7280); }
.accval { font-size: 22px; font-weight: 600; line-height: 1.4; }
.accsub { font-size: 11px; color: var(--dim, #6b7280); line-height: 1.5; margin-top: 2px; }
/* 故障实例列表（US-105 可视化）：行可点（进详情抽屉），数字列右对齐便于竖着比。
   锚点列特意留出第二行放"升过 N 次"/"拆过 N 张" —— 这两个是"引擎在这儿
   出过问题"的信号，塞进 pill 里会太长，单独一行才看得见。 */
.inc-table table td:first-child { min-width: 92px; }
.inc-table table .num { text-align: right; font-variant-numeric: tabular-nums; }
.inc-table table tbody tr:hover { background: var(--surface-2); }
/* 规则页的映射说明：正常态低调，读不到映射时才显眼 */
.maphint { margin: -6px 0 12px; line-height: 1.6; }
.mapwarn { margin: -6px 0 12px; color: var(--warn); display: flex; align-items: center; gap: 8px; flex-wrap: wrap; }
.silnote { padding: 10px 18px 14px; line-height: 1.6; }
.notifynote { padding: 10px 18px 14px; line-height: 1.6; }
/* 轮换规则块（#7 后半）：标题行与工具栏同一条，右侧放「新建规则」 */
.rhead { display: flex; align-items: center; justify-content: space-between; gap: 12px; padding: 14px 18px; border-bottom: 1px solid var(--border); }
.rhead .tiny { margin-left: 8px; }
.rosterchk { display: flex; align-items: center; gap: 8px; margin: 4px 0 10px; font-size: var(--fs-cap); color: var(--text-2); }
.rostermembers { border-top: 1px solid var(--border); padding-top: 12px; margin-top: 4px; }
.rmhead { display: flex; align-items: center; gap: 10px; margin-bottom: 8px; }
.rmhead .tiny { flex: 1; }
/* 成员一行四列：姓名 / 邮箱 / IM / 电话 + 拖不动就上下移与删除。
   窄屏挤不下时横向滚动，而不是把某一列压成 0 宽（那样等于这个渠道没法填）。 */
.rmrow { display: flex; align-items: center; gap: 6px; margin-bottom: 6px; }
.rmrow input { flex: 1 1 0; min-width: 96px; }
.rmidx { width: 22px; text-align: center; font-size: var(--fs-micro); color: var(--text-3); }
.rmops { display: flex; gap: 2px; }
/* 此刻在班：一行人 + 交接时间。值班人加粗，一眼扫到名字 */
.onduty { padding: 14px 18px; }
.odk { font-size: var(--fs-micro); color: var(--text-3); margin-bottom: 8px; }
.odlist { display: flex; flex-wrap: wrap; gap: 8px 22px; }
.odperson { display: flex; align-items: baseline; gap: 8px; }
.odname { font-size: 15px; font-weight: 600; }
.odch { color: var(--text-3); }
.odhand { margin-top: 10px; font-size: var(--fs-cap); color: var(--text-2); }
.odnone { font-size: var(--fs-cap); color: var(--warn); line-height: 1.7; }
.policy-note { padding: 10px 18px 14px; line-height: 1.6; }
.tplwrap { overflow: hidden; }
.mailpreview { padding: 0 18px 18px; }
.tpljson { padding: 0 18px 18px; white-space: pre-wrap; word-break: break-all; max-height: 520px; overflow: auto; font-size: 12px; line-height: 1.5; }
.tplbody { white-space: pre-wrap; }
.seg { display: inline-flex; border: 1px solid var(--border-2); border-radius: var(--r-sm); overflow: hidden; }
.segbtn { background: transparent; border: 0; padding: 5px 12px; font-size: 13px; color: var(--text-2); cursor: pointer; }
.segbtn.on { background: var(--brand); color: #fff; }
.inlinecheck { display: inline-flex; margin: 0 12px 0 0; }
.minw90 { width: 90px; }
/* 窄屏不压列，改为卡片内横向滚动 */
.policytbl { min-width: 720px; }
/* 阈值告警：卡片内的状态行与加载/错误态的内边距 */
.pad { padding: 14px 18px; }
/* 父子关联行（PRD 05 §#2）：可点进对端实例，所以要有 hover 与手型 ——
   纯展示行做成可点的样子，是"点了一下没反应"的来源。 */
.linkrow {
  display: flex; align-items: center; gap: 8px; flex-wrap: wrap;
  padding: 6px 8px; border-radius: var(--r-sm);
  border-bottom: 1px dashed var(--divider); cursor: pointer;
}
.linkrow:last-of-type { border-bottom: 0; }
.linkrow:hover { background: var(--surface-2); }
.linkrow .linkrow-title { flex: 1 1 120px; min-width: 0; font-size: 13px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.dsec h3 .tiny b { font-weight: 600; }
.qstatus {
  display: flex; align-items: center; gap: 8px; flex-wrap: wrap;
  padding: 10px 18px 0;
}
@media (max-width: 1279px) {
  .farrow { display: none; }
}
</style>
