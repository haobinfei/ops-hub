<script setup>
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import { api } from '../lib/api';
import { store, toast } from '../lib/store';

const route = useRoute();
const router = useRouter();

const tickets = ref([]);
const total = ref(0);
const PAGE = 50;
const groups = ref([]);
const loading = ref(false);
const statusFilter = ref('');
const teamFilter = ref('');   // '' = 全部；否则只看该团队
const myTeams = ref([]);     // 我所属的团队
const allGroups = ref([]);   // 全部可见团队（新建工单下拉用）
let teamInit = false;        // 首次加载时把 teamFilter 默认设为我的第一个团队
let suppressWatch = false;   // init 期间设 teamFilter 不重复触发 load
const me = computed(() => store.me);
const detail = ref(null);
const linkedAlerts = ref([]);
const events = ref([]);
const creating = ref(null);
const action = ref('');      // '' | 'resolve' | 'close'
const actionText = ref('');
const commentText = ref('');
const busy = ref(false);

const STATUS = {
  open: { label: '待处理', cls: 'bad' },
  in_progress: { label: '处理中', cls: 'run' },
  resolved: { label: '已解决', cls: 'ok' },
  closed: { label: '已关闭', cls: 'idle' },
};
const SEVERITY_CLS = { S1: 'bad', S2: 'warn', S3: 'idle', S4: 'idle' };

const statusOf = (s) => STATUS[s] || { label: s, cls: 'idle' };

async function load() {
  loading.value = true;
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
    toast(e.message || '加载工单失败', 'bad');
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

async function open(id) {
  try {
    const d = await api.getTicket(id);
    detail.value = d.ticket || d;
    linkedAlerts.value = d.alerts || [];
    events.value = (await api.ticketEvents(id)).events || [];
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
};
const kindOf = (k) => KIND_META[k] || { label: k, cls: 'idle' };

function close() {
  detail.value = null;
  if (route.params.id) router.replace('/ticket');
}

const fmt = (s) => (s ? s.replace('T', ' ').slice(0, 16) : '—');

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

    <!-- 团队筛选：默认「我的团队」，值班只看自己的活。用下拉而不是 tab ——
         团队多了 tab 会撑爆一行，而且「全部」总是垫在最右，不合阅读顺序。 -->
    <div class="filterbar" v-if="allGroups.length">
      <span class="lbl">团队</span>
      <select v-model="teamFilter">
        <option value="">全部</option>
        <option v-for="t in allGroups" :key="t" :value="t">
          {{ t }}{{ myTeams.includes(t) ? '（我）' : '' }}
        </option>
      </select>
    </div>

    <div class="tabs" style="margin-bottom:12px">
      <span v-for="s in [['', '全部'], ['open', '待处理'], ['in_progress', '处理中'], ['resolved', '已解决'], ['closed', '已关闭']]"
            :key="s[0]" class="tab" :class="{ on: statusFilter === s[0] }" @click="statusFilter = s[0]">
        {{ s[1] }}
      </span>
    </div>

    <div class="card">
      <table>
        <thead>
          <tr><th style="width:140px">编号</th><th>标题</th><th style="width:70px">级别</th><th style="width:92px">状态</th><th style="width:120px">应用</th><th style="width:74px">告警</th><th style="width:110px">团队</th><th style="width:100px">创建人</th><th style="width:130px">创建时间</th></tr>
        </thead>
        <tbody>
          <tr v-for="t in tickets" :key="t.id" style="cursor:pointer" @click="open(t.id)">
            <td class="mono dim" style="font-size:11.5px">{{ t.code }}</td>
            <td><div class="cell-main">{{ t.title }}</div></td>
            <td><span class="pill" :class="SEVERITY_CLS[t.severity] || 'idle'">{{ t.severity }}</span></td>
            <td><span class="pill" :class="statusOf(t.status).cls">{{ statusOf(t.status).label }}</span></td>
            <td>
              <span v-if="t.app_id" class="mono" style="font-size:11.5px">{{ t.app_id }}</span>
              <span v-else class="tiny">—</span>
              <div v-if="t.app_service" class="cell-sub">{{ t.app_service }}</div>
            </td>
            <td>
              <span v-if="t.alert_total" class="pill" :class="t.alert_firing ? 'bad' : 'idle'">
                {{ t.alert_firing }}/{{ t.alert_total }}
              </span>
              <span v-else class="tiny">—</span>
            </td>
            <td class="dim mono" style="font-size:11.5px">{{ t.team_name }}</td>
            <td class="dim">{{ t.creator_name || t.creator_email || '—' }}</td>
            <td class="dim mono" style="font-size:11px">{{ fmt(t.created_at) }}</td>
          </tr>
          <tr v-if="!tickets.length && !loading">
            <td colspan="9"><div class="empty">没有工单。要么还没迁移数据，要么你能看的团队里确实没有。</div></td>
          </tr>
        </tbody>
      </table>
      <div v-if="tickets.length < total" style="padding:12px;text-align:center;border-top:1px solid var(--border)">
        <button class="btn ghost sm" :disabled="loading" @click="loadMore">
          {{ loading ? '加载中…' : `加载更多（还有 ${total - tickets.length} 条）` }}
        </button>
      </div>
    </div>

    <!-- 详情抽屉 -->
    <template v-if="detail">
      <div class="dr-bg" @click="close" />
      <aside class="drawer" @click.stop>
        <header>
          <div style="display:flex;align-items:center;gap:8px;margin-bottom:5px">
            <span class="pill" :class="statusOf(detail.status).cls">{{ statusOf(detail.status).label }}</span>
            <span class="pill" :class="SEVERITY_CLS[detail.severity] || 'idle'">{{ detail.severity }}</span>
            <span class="tiny mono">{{ detail.code }}</span>
          </div>
          <h2>{{ detail.title }}</h2>
          <p>
            <span v-if="detail.app_id">{{ detail.app_id }}<template v-if="detail.app_tier">（{{ detail.app_tier }}）</template> · </span>
            {{ detail.team_name }} · {{ detail.creator_name || detail.creator_email }} 创建于 {{ fmt(detail.created_at) }}
          </p>
        </header>
        <div class="dbody">
          <div class="dsec">
            <h3>描述</h3>
            <div :class="{ mono: (detail.description || '').startsWith('监控表达式') }"
                 :style="{ fontSize: (detail.description || '').startsWith('监控表达式') ? '11.5px' : '12.5px', lineHeight: 1.75, whiteSpace: 'pre-wrap' }">{{ detail.description || '（空）' }}</div>
          </div>
          <div class="dsec">
            <h3>处理人</h3>
            <div style="font-size:12.5px;display:flex;align-items:center;gap:6px">
              <span>{{ detail.assignee_name || detail.assignee_email || '未指派' }}</span>
              <span v-if="detail.assignee_email && detail.assigned_at && !detail.acknowledged_at" class="pill warn">待确认接手</span>
              <span v-else-if="detail.acknowledged_at" class="pill ok">已接手</span>
            </div>
            <div v-if="detail.reopen_count" class="tiny" style="margin-top:4px">重开过 {{ detail.reopen_count }} 次</div>
          </div>
          <div class="dsec" v-if="linkedAlerts.length">
            <h3>关联告警<span class="tiny">{{ linkedAlerts.filter(a => a.status === 'firing').length }}/{{ linkedAlerts.length }} 在响</span></h3>
            <div v-for="a in linkedAlerts" :key="a.fingerprint" style="display:flex;gap:8px;align-items:center;padding:6px 0;border-bottom:1px dashed #F1EFEA">
              <span class="pill" :class="a.status === 'firing' ? 'bad' : 'ok'" style="flex:0 0 auto">
                {{ a.status === 'firing' ? '在响' : '已恢复' }}
              </span>
              <div style="min-width:0;flex:1">
                <div style="font-size:12.5px">{{ a.rule_name || a.rule_id }}</div>
                <div class="tiny" v-if="a.app_service">{{ a.app_service }} · {{ fmt(a.last_seen) }}</div>
              </div>
              <span v-if="a.role === 'evidence'" class="pill idle" style="flex:0 0 auto" title="连锁症状：由根因触发，不是根因本身">症状</span>
              <span v-else-if="a.role === 'root'" class="pill bad" style="flex:0 0 auto" title="根因">根因</span>
              <span class="mono tiny">{{ a.value.toFixed(2) }}</span>
            </div>
          </div>

          <div class="dsec">
            <h3>活动流<span class="tiny">{{ events.length }} 条</span></h3>
            <div v-for="(e, i) in events" :key="i" style="display:flex;gap:9px;padding:7px 0;border-bottom:1px dashed #F1EFEA">
              <span class="pill" :class="kindOf(e.kind).cls" style="flex:0 0 auto;height:18px;line-height:18px">{{ kindOf(e.kind).label }}</span>
              <div style="min-width:0">
                <div class="tiny" style="color:var(--text-3)">
                  {{ e.actor_name || e.actor_email }} · {{ fmt(e.at) }}
                  <span v-if="e.from_status && e.from_status !== e.to_status">（{{ e.from_status }} → {{ e.to_status }}）</span>
                </div>
                <div v-if="e.body" style="font-size:12.5px;line-height:1.7;white-space:pre-wrap;margin-top:2px">{{ e.body }}</div>
              </div>
            </div>
            <div v-if="!events.length" class="tiny">暂无记录</div>
          </div>

          <div class="dsec">
            <h3>加一条评论</h3>
            <textarea v-model="commentText" rows="2" placeholder="补充信息、排查过程…"
                      style="width:100%;padding:7px 10px;font-family:inherit;font-size:12.5px;border:1px solid var(--border-2);border-radius:8px;resize:vertical"></textarea>
            <div style="margin-top:6px;text-align:right">
              <button class="btn sm" :disabled="busy || !commentText.trim()" @click="submitComment">发表</button>
            </div>
          </div>
          <div v-if="detail.root_cause" class="dsec">
            <h3>根因</h3>
            <div class="dnote ok">{{ detail.root_cause }}</div>
          </div>
          <div v-if="detail.resolution" class="dsec">
            <h3>处理过程</h3>
            <div style="font-size:12.5px;line-height:1.75;white-space:pre-wrap">{{ detail.resolution }}</div>
          </div>
          <div v-if="detail.review" class="dsec">
            <h3>复盘</h3>
            <div style="font-size:12.5px;line-height:1.75;white-space:pre-wrap">{{ detail.review }}</div>
          </div>
        </div>
        <footer style="flex-wrap:wrap;gap:8px">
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
          <div v-if="action === 'assign'" style="flex:1 0 100%;display:flex;gap:8px;align-items:center;margin-top:4px">
            <input v-model="assignee.email" placeholder="被指派人邮箱" style="flex:1;padding:6px 10px;font-size:12.5px;border:1px solid var(--border-2);border-radius:8px" />
            <input v-model="assignee.name" placeholder="显示名（可选）" style="width:130px;padding:6px 10px;font-size:12.5px;border:1px solid var(--border-2);border-radius:8px" />
            <button class="btn sm" :disabled="busy || !assignee.email.trim()" @click="submitAction">确定</button>
            <button class="btn ghost sm" @click="action = ''">取消</button>
          </div>

          <!-- 解决：根因 + 处理过程 -->
          <div v-if="action === 'resolve'" style="flex:1 0 100%;display:flex;flex-direction:column;gap:6px;margin-top:4px">
            <textarea v-model="rootCause" rows="2" placeholder="根因分析：为什么会发生（至少 4 个字）"
                      style="width:100%;padding:7px 10px;font-family:inherit;font-size:12.5px;border:1px solid var(--border-2);border-radius:8px;resize:vertical"></textarea>
            <div style="display:flex;gap:8px;align-items:flex-start">
              <textarea v-model="actionText" rows="2" placeholder="处理过程：做了什么让它恢复"
                        style="flex:1;padding:7px 10px;font-family:inherit;font-size:12.5px;border:1px solid var(--border-2);border-radius:8px;resize:vertical"></textarea>
              <button class="btn sm" :disabled="busy || !rootCause.trim() || !actionText.trim()" @click="submitAction">确认</button>
              <button class="btn ghost sm" @click="action = ''">取消</button>
            </div>
          </div>

          <!-- 关闭（复盘）/ 重开（原因） -->
          <div v-if="action === 'close' || action === 'reopen'" style="flex:1 0 100%;display:flex;gap:8px;align-items:flex-start;margin-top:4px">
            <textarea v-model="actionText" rows="2"
                      :placeholder="action === 'close' ? '复盘：下次怎么避免（可选）' : '重开原因（至少 4 个字）'"
                      style="flex:1;padding:7px 10px;font-family:inherit;font-size:12.5px;border:1px solid var(--border-2);border-radius:8px;resize:vertical"></textarea>
            <button class="btn sm" :disabled="busy || (action === 'reopen' && !actionText.trim())" @click="submitAction">确认</button>
            <button class="btn ghost sm" @click="action = ''">取消</button>
          </div>
        </footer>
      </aside>
    </template>

    <!-- 新建工单 -->
    <div v-if="creating" class="modal-bg" @click.self="creating = null">
      <div class="modal">
        <h3>新建工单</h3>
        <div class="mb">
          <div class="fld"><label>标题</label><input v-model="creating.title" placeholder="一句话说清现象（至少 4 个字）" /></div>
          <div class="fld">
            <label>团队</label>
            <select v-model="creating.team_name">
              <option v-for="g in allGroups" :key="g" :value="g">{{ g }}</option>
            </select>
          </div>
          <div class="fld">
            <label>级别</label>
            <select v-model="creating.severity">
              <option value="S1">S1（最高）</option>
              <option value="S2">S2</option>
              <option value="S3">S3</option>
            </select>
          </div>
          <div class="fld">
            <label>描述</label>
            <textarea v-model="creating.description" rows="3" placeholder="现象、影响面、已经试过什么"
                      style="width:100%;padding:7px 10px;font-family:inherit;font-size:12.5px;border:1px solid var(--border-2);border-radius:8px;resize:vertical"></textarea>
          </div>
          <p class="tiny">只有在你具备该团队 ticket:write 权限时才能建单。</p>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="creating = null">取消</button>
          <button class="btn sm" :disabled="busy" @click="doCreate">建立</button>
        </div>
      </div>
    </div>
  </div>
</template>
