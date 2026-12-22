<script setup>
// 「我受影响的故障」（US-301~302）—— 研发/业务侧的只读订阅视图。
//
// 为什么单独一页而不是塞进工单页：
//   - 视角不同。工单页是**运维**的面（所有单、按团队过滤、能改状态）；
//     这里是**研发**的面（只看我团队名下的 app 受影响的、只读）。
//   - 权限不同。这里只需要 ticket:read + ticket:comment，不需要 alert:read。
//     塞进工单页的话，没有 alert:read 的人根本进不了那个域。
//
// 判据一律由后端下发（PRD 02 §0 #11），前端只负责显示：
//   incident_id / anchor_rule_name / status_label / duration_text /
//   my_affected / actions / my_teams / scope_note
// 前端**不重算**"哪些算我的""持续多久""能不能操作"—— 那三件事都出过漂移。
import { computed, onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import StateBlock from '../components/StateBlock.vue';
import { api } from '../lib/api';
import { can, toast } from '../lib/store';

const router = useRouter();

// 实例详情（合并依据 / 同实例工单）在**告警域**的「故障实例」子页里。
// 所以只有具备 alert:read 的人才点得进去 —— 而这一页存在的前提恰恰是
// "研发没有告警域权限也能看自己的故障"（本域 cap 是 ticket:read）。
// 不做这个判断的话，没有告警权限的研发点一下类别名就被送到一个 403 页面，
// 看起来像"平台坏了"。不能点的时候就不做成链接。
const canOpenIncident = computed(() => can('alert:read'));

const rows = ref([]);
const myTeams = ref([]);
const scopeNote = ref('');
const loading = ref(true);
const err = ref('');
const busyId = ref('');        // 正在提交"申请接手"的那一行
const claimBody = ref({});     // 每行的申请留言（可选）
const claimOpen = ref('');     // 展开留言框的行

// 状态 → 胶囊配色。文案（status_label）由后端下发，这里只管颜色 ——
// 颜色是纯展示，不牵涉业务判据，放前端没有漂移风险。
const STATUS_CLS = { open: 'warn', resolved: 'ok', closed: 'idle' };

async function load() {
  loading.value = true;
  err.value = '';
  try {
    const d = await api.myIncidents();
    rows.value = d.incidents || [];
    myTeams.value = d.my_teams || [];
    scopeNote.value = d.scope_note || '';
  } catch (e) {
    err.value = e.message || '加载失败';
    rows.value = [];
    myTeams.value = [];
    scopeNote.value = '';
  } finally {
    loading.value = false;
  }
}

// 申请接手（US-302）：后端**只记一条事件、不改状态、不停升级倒计时**，
// 并通知当班运维。成功提示必须把这一点说出来 ——
// 否则研发会以为"我接手了"，而单子其实还在运维手里。
async function claimRequest(row) {
  const id = row.ticket_id;
  if (!id) return;
  busyId.value = row.incident_id;
  try {
    await api.claimRequestTicket(id, (claimBody.value[row.incident_id] || '').trim());
    claimBody.value[row.incident_id] = '';
    claimOpen.value = '';
    toast('已申请接手，当班运维会收到通知；工单状态未变');
  } catch (e) {
    toast(e.message || '申请失败', 'bad');
  } finally {
    busyId.value = '';
  }
}

// 去看时间线：跳到工单详情页（US-301 的「只读时间线」就是那边的活动流）。
// 落点单由后端挑好（我团队的那张开着的单），前端不再自己挑 ——
// 前端挑要重跑一遍"哪张算我的"，必然与后端漂移。
function openTimeline(row) {
  if (!row.ticket_id) return;
  router.push(`/ticket/${row.ticket_id}`);
}
function goIncident(id) {
  // 实例详情在告警页的「故障实例」子页里（抽屉），带 ?inc= 自动打开
  router.push(`/alert/incidents?inc=${encodeURIComponent(id)}`);
}

const fmt = (s) => (s ? s.replace('T', ' ').slice(0, 16) : '—');

onMounted(load);
</script>

<template>
  <div class="page">
    <PageHead title="我受影响的故障" sub="只读：你所属团队名下的 app 正在受影响 / 已恢复的故障">
      <button class="btn ghost" :disabled="loading" @click="load">刷新</button>
    </PageHead>

    <!-- 口径说明由后端拼（scope_note），前端只显示。
         必须显示的理由：研发看到空列表时，第一个问题是"是没故障，
         还是我被算成没团队" —— 这两种情况不回显就长得一模一样。 -->
    <div v-if="scopeNote" class="card tiny" style="padding: 10px 14px">
      {{ scopeNote }}
      <template v-if="myTeams.length">
        <span class="lbl" style="margin-left: 8px">我的团队</span>
        <span v-for="t in myTeams" :key="t" class="pill run" style="margin-right: 4px">{{ t }}</span>
      </template>
    </div>

    <div v-if="err" class="card">
      <StateBlock kind="error" title="加载失败" :desc="err">
        <button class="btn ghost sm" @click="load">重试</button>
      </StateBlock>
    </div>
    <div v-else-if="loading && !rows.length" class="card">
      <StateBlock kind="loading" variant="table" :rows="4" />
    </div>
    <!-- 没有团队 != 没有故障。空列表必须按"我有没有团队"给两种说法，
         否则新同事会以为"平台一切正常"。 -->
    <div v-else-if="!rows.length" class="card">
      <StateBlock
        v-if="!myTeams.length"
        kind="empty"
        title="你还不属于任何团队"
        desc="所以这里没有内容。先让管理员把你加进团队（用户与权限页），或确认你的团队归属。"
      />
      <StateBlock
        v-else
        kind="empty"
        title="你的 app 目前没有受影响"
        desc="你所属团队名下的 app 都没有挂着的故障。有新的会在这里出现。"
      />
    </div>
    <div v-else class="card">
      <div class="tablewrap">
        <table>
          <thead>
            <tr>
              <th>根因类别</th>
              <th>状态</th>
              <th>持续</th>
              <th>我的受影响对象</th>
              <th>开始</th>
              <th>操作</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="r in rows" :key="r.incident_id">
              <td>
                <!-- 能进告警域才做成链接；进不去就只是文字。
                     做成死链接比不做更糟：点一下落到 403，看着像平台坏了。 -->
                <a v-if="canOpenIncident" class="link" @click="goIncident(r.incident_id)">
                  {{ r.anchor_rule_name || r.anchor_rule_id || '未判定规则' }}
                </a>
                <span v-else>{{ r.anchor_rule_name || r.anchor_rule_id || '未判定规则' }}</span>
                <span v-if="r.severity" class="pill" :class="r.severity === 'S1' ? 'bad' : 'idle'">
                  {{ r.severity }}
                </span>
              </td>
              <td>
                <span class="pill" :class="STATUS_CLS[r.status] || 'idle'">{{ r.status_label || r.status }}</span>
              </td>
              <td class="mono">{{ r.duration_text }}</td>
              <td>
                <!-- 只列**我的**受影响对象。把别人的也列出来，研发会以为自己受影响、
                     跑过去发现不是 —— 这正是"一条通知说影响 10 个 app"最易被误解的地方。 -->
                <span v-if="!(r.my_affected || []).length" class="tiny">—</span>
                <span
                  v-for="a in r.my_affected"
                  :key="a.kind + a.value"
                  class="pill idle"
                  style="margin-right: 4px"
                >{{ a.kind === 'namespace' ? 'ns:' : '' }}{{ a.value }}</span>
              </td>
              <td class="mono">{{ fmt(r.opened_at) }}</td>
              <td>
                <div class="row" style="gap: 6px; flex-wrap: wrap">
                  <button
                    v-if="r.actions && r.actions.can_claim"
                    class="btn ghost sm"
                    :disabled="busyId === r.incident_id"
                    @click="claimOpen = claimOpen === r.incident_id ? '' : r.incident_id"
                  >
                    申请接手
                  </button>
                  <button
                    v-if="r.ticket_id"
                    class="btn ghost sm"
                    @click="openTimeline(r)"
                  >
                    看时间线
                  </button>
                  <!-- 不能操作要说清原因，不要留空 —— 留空会让人以为是坏了。
                       理由由后端拼（actions_note）：三种原因（与我无关 / 没有落点单 /
                       我没有权限）前端自己推不出来，特别是权限那条 —— 权限是按团队判的，
                       全局 caps 说不准。 -->
                  <span v-if="!(r.actions && r.actions.can_claim)" class="tiny">
                    {{ r.actions_note || '当前不能操作' }}
                  </span>
                </div>
                <!-- 留言框：申请可以带一句"为什么想接"，也可以直接点（空申请也允许） -->
                <div v-if="claimOpen === r.incident_id" style="margin-top: 6px">
                  <textarea
                    v-model="claimBody[r.incident_id]"
                    rows="2"
                    placeholder="为什么想接手（可不填）"
                  />
                  <div class="row" style="gap: 6px; margin-top: 4px">
                    <button
                      class="btn sm"
                      :disabled="busyId === r.incident_id"
                      @click="claimRequest(r)"
                    >
                      提交申请
                    </button>
                    <button class="btn ghost sm" @click="claimOpen = ''">取消</button>
                  </div>
                  <p class="tiny" style="margin: 6px 0 0">
                    申请不会改状态、不会停掉升级倒计时 —— 是否转给你由值班决定。
                  </p>
                </div>
              </td>
            </tr>
          </tbody>
        </table>
      </div>
    </div>
  </div>
</template>
