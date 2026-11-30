<script setup>
import { computed, onMounted, reactive, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import { api } from '../lib/api';
import { store, can, toast } from '../lib/store';
import { DOMAINS, CAP_DOMAIN } from '../data/mock';

const route = useRoute();
const tabs = [
  ['users', '用户'],
  ['teams', '团队'],
  ['roles', '角色与权限'],
  ['clients', '应用接入'],
  ['log', '变更记录'],
];
const tab = computed(() => route.params.tab || 'users');
const origin = window.location.origin;

// ---------- 团队（authd groups，成员多对多） ----------
const teams = ref([]);
const teamLoading = ref(false);
// 每个团队一份「加成员」输入状态，避免两个团队块共用同一输入框
const teamInputs = reactive({});
let memberSearchTimer = null;

function inputOf(team) {
  if (!teamInputs[team.id]) {
    teamInputs[team.id] = { query: '', candidates: [], role: 'member', pickedId: '' };
  }
  return teamInputs[team.id];
}

// 输入防抖搜用户（email/name），不按 uuid 找人
function onMemberQuery(team) {
  const inp = inputOf(team);
  clearTimeout(memberSearchTimer);
  const q = inp.query.trim();
  if (!q) {
    inp.candidates = [];
    return;
  }
  const teamId = team.id;
  memberSearchTimer = setTimeout(async () => {
    try {
      const d = await api.searchUsers(q);
      if (teamInputs[teamId]) teamInputs[teamId].candidates = d.users || [];
    } catch (e) {
      if (teamInputs[teamId]) teamInputs[teamId].candidates = [];
    }
  }, 250);
}

function pickMember(team, u) {
  const inp = inputOf(team);
  inp.pickedId = u.id;
  inp.query = u.email;
  inp.candidates = [];
}

async function loadTeams() {
  teamLoading.value = true;
  try {
    const d = await api.listTeams();
    teams.value = d.teams || [];
  } catch (e) {
    toast(e.message || '加载团队失败', 'bad');
  } finally {
    teamLoading.value = false;
  }
}

async function submitAddMember(team) {
  const inp = inputOf(team);
  if (!inp.pickedId) {
    toast('先在输入框里选一个用户', 'bad');
    return;
  }
  try {
    await api.addTeamMember(team.id, inp.pickedId, inp.role);
    inp.pickedId = '';
    inp.query = '';
    inp.candidates = [];
    await loadTeams();
    toast('已添加成员');
  } catch (e) {
    toast(e.message || '添加失败', 'bad');
  }
}

async function setRole(team, member, role) {
  try {
    await api.addTeamMember(team.id, member.user_id, role);
    await loadTeams();
    toast(role === 'owner' ? '已设为负责人' : '已改为成员');
  } catch (e) {
    toast(e.message || '操作失败', 'bad');
  }
}

async function removeMember(team, member) {
  if (!confirm(`把 ${member.name || member.email} 移出「${team.name}」？`)) return;
  try {
    await api.removeTeamMember(team.id, member.user_id);
    await loadTeams();
    toast('已移除');
  } catch (e) {
    toast(e.message || '移除失败', 'bad');
  }
}

// ---------- 用户（authd） ----------
const users = ref([]);
const loading = ref(false);
const creating = ref(false);
const form = reactive({ email: '', name: '', password: '', role: 'user' });

async function loadUsers() {
  loading.value = true;
  try {
    const d = await api.listUsers();
    users.value = d.users || [];
  } catch (e) {
    toast(e.message || '加载用户失败', 'bad');
  } finally {
    loading.value = false;
  }
}

async function createUser() {
  try {
    await api.createUser({ ...form });
    creating.value = false;
    form.email = '';
    form.name = '';
    form.password = '';
    form.role = 'user';
    await loadUsers();
    toast('已创建');
  } catch (e) {
    toast(e.message || '创建失败', 'bad');
  }
}

async function patchUser(u, payload) {
  try {
    await api.updateUser(u.id, payload);
    await loadUsers();
    toast('已更新');
  } catch (e) {
    toast(e.message || '更新失败', 'bad');
    await loadUsers();
  }
}

async function resetPassword(u) {
  const pw = window.prompt(`为 ${u.email} 设置新密码（至少 12 位，不能是纯数字）`);
  if (!pw) return;
  try {
    await api.setPassword(u.id, pw);
    toast('密码已重置');
  } catch (e) {
    toast(e.message || '重置失败', 'bad');
  }
}

// ---------- 权限（core） ----------
const access = ref({ roles: {}, groups: [], bindings: [] });
const accessLoading = ref(false);
const roleId = ref('');
const newGroup = ref(null); // null=关闭
const newBinding = ref(null);
const nsDraft = reactive({});

async function loadAccess() {
  accessLoading.value = true;
  try {
    access.value = await api.access();
    const names = Object.keys(access.value.roles || {});
    if (!roleId.value && names.length) roleId.value = names[0];
  } catch (e) {
    toast(e.message || '加载权限失败', 'bad');
  } finally {
    accessLoading.value = false;
  }
}

const roleNames = computed(() => Object.keys(access.value.roles || {}));
const currentRole = computed(() => access.value.roles[roleId.value] || null);
const roleCaps = computed(() => currentRole.value?.caps || []);
const hasCap = (c) => roleCaps.value.includes('*') || roleCaps.value.includes(c);

const groupOptions = computed(() => access.value.groups || []);

function subjectLabel(b) {
  if (b.subject_type === 'group') return b.subject_id;
  const u = users.value.find((x) => x.id === b.subject_id);
  return u ? `${u.name || u.email}` : b.subject_id.slice(0, 8);
}

async function addBinding() {
  const f = newBinding.value;
  try {
    await api.addBinding({
      subject_type: f.subjectType,
      subject_id: f.subjectId,
      role: f.role,
      scope_type: f.scopeType,
      scope_id: f.scopeType === 'busi_group' ? f.scopeId : '',
    });
    newBinding.value = null;
    await loadAccess();
    toast('已授权');
  } catch (e) {
    toast(e.message || '授权失败', 'bad');
  }
}

async function removeBinding(b) {
  if (!window.confirm(`撤销「${subjectLabel(b)}」的 ${b.role}？`)) return;
  try {
    await api.deleteBinding(b.id);
    await loadAccess();
    toast('已撤销');
  } catch (e) {
    toast(e.message || '撤销失败', 'bad');
  }
}

async function createGroup() {
  const g = newGroup.value;
  try {
    await api.createGroup({ id: g.id, name: g.name, description: g.description });
    newGroup.value = null;
    await loadAccess();
    toast('业务组已创建');
  } catch (e) {
    toast(e.message || '创建失败', 'bad');
  }
}

async function attachNs(group) {
  const ns = (nsDraft[group.id] || '').trim();
  if (!ns) return;
  try {
    await api.attachNamespace(group.id, ns);
    nsDraft[group.id] = '';
    await loadAccess();
    toast(`已把 ${ns} 挂到 ${group.id}`);
  } catch (e) {
    toast(e.message || '挂载失败', 'bad');
  }
}

async function detachNs(group, ns) {
  try {
    await api.detachNamespace(group.id, ns);
    await loadAccess();
  } catch (e) {
    toast(e.message || '解除失败', 'bad');
  }
}

// ---------- 变更记录（core_audit） ----------
const audit = ref([]);
const auditLoading = ref(false);

const ACTION_META = {
  'rbac.grant': { label: '授权', cls: 'ok' },
  'rbac.revoke': { label: '撤销', cls: 'bad' },
  'approval.approve': { label: '审批通过', cls: 'ok' },
  'approval.reject': { label: '审批驳回', cls: 'bad' },
  'busigroup.create': { label: '新建业务组', cls: 'run' },
  'busigroup.attach_ns': { label: '挂载命名空间', cls: 'run' },
  'busigroup.detach_ns': { label: '解除命名空间', cls: 'idle' },
};

function actionLabel(a) {
  return ACTION_META[a]?.label || a;
}
function actionCls(a) {
  return ACTION_META[a]?.cls || 'idle';
}

// detail 是个 map，压成一行 key=value，空的跳过
function detailText(d) {
  if (!d) return '';
  return Object.entries(d)
    .filter(([, v]) => v !== '' && v !== null && v !== undefined)
    .map(([k, v]) => `${k}=${v}`)
    .join('  ');
}

async function loadAudit() {
  auditLoading.value = true;
  try {
    const d = await api.listAudit(50);
    audit.value = d.events || [];
  } catch (e) {
    toast(e.message || '加载变更记录失败', 'bad');
  } finally {
    auditLoading.value = false;
  }
}

// ---------- OIDC 客户端（authd） ----------
const clients = ref([]);
const newClient = ref(null);
const issuedSecret = ref('');

async function loadClients() {
  try {
    const d = await api.listClients();
    clients.value = d.clients || [];
  } catch (e) {
    toast(e.message || '加载客户端失败', 'bad');
  }
}

function openClient() {
  newClient.value = {
    client_id: '',
    name: '',
    public: false,
    redirect_uris: '',
    scopes: 'openid profile email groups',
  };
}

async function createClient() {
  const f = newClient.value;
  const redirects = f.redirect_uris.split(/\s+/).map((x) => x.trim()).filter(Boolean);
  const scopes = f.scopes.split(/[\s,]+/).map((x) => x.trim()).filter(Boolean);
  try {
    const res = await api.createClient({
      client_id: f.client_id.trim(),
      name: f.name.trim() || f.client_id.trim(),
      public: f.public,
      redirect_uris: redirects,
      scopes,
    });
    newClient.value = null;
    await loadClients();
    if (res.client_secret) {
      issuedSecret.value = res.client_secret; // 只在这里出现一次
    } else {
      toast('已创建（public 客户端无 secret）');
    }
  } catch (e) {
    toast(e.message || '创建失败', 'bad');
  }
}

async function removeClient(c) {
  if (!window.confirm(`删除客户端「${c.client_id}」？\n用它登录的系统会立刻无法登录。`)) return;
  try {
    await api.deleteClient(c.client_id);
    await loadClients();
    toast('已删除');
  } catch (e) {
    toast(e.message || '删除失败', 'bad');
  }
}

function openBinding() {
  newBinding.value = {
    subjectType: 'user',
    subjectId: users.value[0]?.id || '',
    role: roleNames.value[0] || 'sre',
    scopeType: 'global',
    scopeId: groupOptions.value[0]?.id || '',
  };
}

onMounted(async () => {
  if (tab.value === 'users' || tab.value === 'roles') await loadUsers();
  if (tab.value === 'teams') await loadTeams();
  if (tab.value === 'roles') await loadAccess();
  if (tab.value === 'clients') await loadClients();
  if (tab.value === 'log') await loadAudit();
});
watch(tab, async (t) => {
  if (t === 'users') await loadUsers();
  if (t === 'roles') {
    await loadUsers();
    await loadAccess();
  }
  if (t === 'clients') await loadClients();
  if (t === 'log') await loadAudit();
});
</script>

<template>
  <div class="page">
    <PageHead title="用户与权限" sub="身份来自 authd，能力由 core 按「角色 + 业务组」判定">
      <span class="dtag">角色定义在 roles.yaml</span>
    </PageHead>

    <div v-if="!can('iam:manage')" class="card tpanel">
      <div style="font-size:13px;font-weight:500">你没有 iam:manage</div>
      <p class="tiny" style="margin-top:6px">导航里也不会出现这一项。壳只做可见性，接口侧独立校验。</p>
    </div>

    <template v-else>
      <div class="tabs">
        <RouterLink
          v-for="t in tabs"
          :key="t[0]"
          :to="'/iam/' + t[0]"
          class="tab"
          :class="{ on: tab === t[0] }"
        >{{ t[1] }}</RouterLink>
      </div>

      <!-- 用户 -->
      <template v-if="tab === 'users'">
        <div class="card">
          <div class="sec">
            <h2>用户</h2>
            <button class="btn sm" @click="creating = true">新建用户</button>
          </div>
          <table>
            <thead>
              <tr><th>成员</th><th>平台角色</th><th>状态</th><th>最近登录</th><th></th></tr>
            </thead>
            <tbody>
              <tr v-for="u in users" :key="u.id" :class="{ umuted: u.status !== 'active' }">
                <td>
                  <div style="display:flex;align-items:center;gap:8px">
                    <span class="avatar">{{ (u.name || u.email).charAt(0) }}</span>
                    <div>
                      <div class="cell-main">{{ u.name || '—' }}<span v-if="u.id === store.me?.id" class="tiny"> 当前登录</span></div>
                      <div class="cell-sub mono">{{ u.email }}</div>
                    </div>
                  </div>
                </td>
                <td>
                  <select class="sel" :value="u.role" @change="patchUser(u, { role: $event.target.value })">
                    <option value="admin">管理员</option>
                    <option value="user">成员</option>
                  </select>
                </td>
                <td>
                  <span
                    class="sw"
                    :class="{ on: u.status === 'active' }"
                    :title="u.status === 'active' ? '点击停用' : '点击启用'"
                    @click="patchUser(u, { status: u.status === 'active' ? 'disabled' : 'active' })"
                  />
                </td>
                <td class="dim">{{ u.last_login_at ? new Date(u.last_login_at).toLocaleString() : '从未登录' }}</td>
                <td style="text-align:right">
                  <button class="btn ghost sm" @click="resetPassword(u)">重置密码</button>
                </td>
              </tr>
              <tr v-if="!users.length && !loading">
                <td colspan="5"><div class="empty">还没有用户。先建一个管理员。</div></td>
              </tr>
            </tbody>
          </table>
        </div>
        <p class="tiny" style="margin-top:10px">
          这张表来自 authd 的 <span class="mono">/api/v1/users</span>。这里的「平台角色」只管能不能进认证控制台，
          真正的业务权限在下面的「角色与权限」里。
        </p>
      </template>

      <!-- 团队 -->
      <template v-else-if="tab === 'teams'">
        <div class="card">
          <div class="sec">
            <h2>团队</h2>
            <span class="tiny">成员多对多：一个人可属多个团队，负责人是成员的一种角色</span>
          </div>
          <div v-if="!teams.length && !teamLoading" class="empty">还没有团队。业务组创建时会自动建同名团队。</div>

          <div v-for="t in teams" :key="t.id" style="border-bottom:1px solid var(--border-2);padding:16px 0">
            <div style="display:flex;align-items:center;gap:10px;margin-bottom:14px">
              <span style="font-size:15px;font-weight:600">{{ t.name }}</span>
              <span class="pill idle">{{ t.source }}</span>
              <span class="tiny" v-if="t.description">{{ t.description }}</span>
            </div>

            <!-- 成员列表 -->
            <div style="display:flex;flex-direction:column;gap:8px;margin-bottom:14px">
              <div v-for="m in t.members" :key="m.user_id"
                   style="display:flex;align-items:center;gap:12px;padding:8px 12px;border:1px solid var(--border-2);border-radius:8px">
                <span class="avatar" style="width:32px;height:32px;font-size:14px;flex:0 0 auto">{{ (m.name || m.email).charAt(0) }}</span>
                <div style="flex:1;min-width:0">
                  <div style="font-size:14px;font-weight:500">{{ m.name || m.email }}</div>
                  <div class="mono" style="font-size:12px;color:var(--text-3)">{{ m.email }}</div>
                </div>
                <select class="sel" :value="m.role" @change="setRole(t, m, $event.target.value)"
                        style="width:96px;height:30px;font-size:13px">
                  <option value="owner">负责人</option>
                  <option value="member">成员</option>
                </select>
                <button class="btn ghost sm" @click="removeMember(t, m)">移除</button>
              </div>
              <div v-if="!t.members.length" class="tiny" style="padding:6px 0">还没有成员</div>
            </div>

            <!-- 加成员：按 email/name 搜索（每个团队独立输入） -->
            <div style="display:flex;gap:10px;align-items:flex-start">
              <div style="flex:1;position:relative">
                <input v-model="inputOf(t).query" placeholder="输入姓名或邮箱搜索用户…"
                       @input="onMemberQuery(t)"
                       style="width:100%;height:34px;padding:0 12px;font-size:13px;border:1px solid var(--border-2);border-radius:8px" />
                <div v-if="inputOf(t).candidates.length" class="member-dropdown">
                  <div v-for="u in inputOf(t).candidates" :key="u.id" class="member-option"
                       @click="pickMember(t, u)">
                    <span class="avatar" style="width:24px;height:24px;font-size:12px">{{ (u.name || u.email).charAt(0) }}</span>
                    <span style="font-weight:500">{{ u.name || u.email }}</span>
                    <span class="mono" style="color:var(--text-3);font-size:12px">{{ u.email }}</span>
                  </div>
                </div>
              </div>
              <select v-model="inputOf(t).role" class="sel" style="width:96px;height:34px;font-size:13px">
                <option value="member">成员</option>
                <option value="owner">负责人</option>
              </select>
              <button class="btn" :disabled="!inputOf(t).pickedId"
                      @click="submitAddMember(t)">加成员</button>
            </div>
          </div>
        </div>
        <p class="tiny" style="margin-top:10px">
          团队来自 authd 的 <span class="mono">groups</span> 表。成员关系多对多（<span class="mono">group_members</span>），
          负责人只是 role=owner 的成员。团队对应的资源作用域（命名空间）在「角色与权限」里配。
        </p>
      </template>

      <!-- 角色与权限 -->
      <template v-else-if="tab === 'roles'">
        <!-- 角色 -->
        <div class="card" style="margin-bottom:12px">
          <div class="sec">
            <h2>角色</h2>
            <span class="tiny">只读 —— 定义在 internal/core/authz/roles.yaml，改它走 PR</span>
          </div>
          <div class="pmwrap">
            <div class="rolelist">
              <div
                v-for="name in roleNames"
                :key="name"
                class="roleitem"
                :class="{ on: name === roleId }"
                @click="roleId = name"
              >
                <div class="rn">{{ access.roles[name].name }}</div>
                <div class="rm">{{ (access.roles[name].caps || []).length === 1 && access.roles[name].caps[0] === '*' ? '全部能力' : (access.roles[name].caps || []).length + ' 项' }}</div>
              </div>
            </div>
            <div>
              <div class="rolehead">
                <div>
                  <h2>{{ currentRole?.name }}</h2>
                  <p>{{ currentRole?.description }}</p>
                </div>
              </div>
              <div class="matrix">
                <div v-for="d in DOMAINS" :key="d.key" class="dom">
                  <div class="dh">
                    {{ d.name }}
                    <span>{{ d.caps.filter((x) => hasCap(x.c)).length }}/{{ d.caps.length }}</span>
                  </div>
                  <label v-for="x in d.caps" :key="x.c" class="caprow" style="cursor:default">
                    <input type="checkbox" :checked="hasCap(x.c)" disabled />
                    <div>
                      <div class="cn">{{ x.c }}</div>
                      <div class="cd">{{ x.d }}</div>
                    </div>
                  </label>
                </div>
              </div>
            </div>
          </div>
        </div>

        <!-- 业务组 -->
        <div class="card" style="margin-bottom:12px">
          <div class="sec">
            <h2>业务组</h2>
            <button class="btn sm" @click="newGroup = { id: '', name: '', description: '' }">
              新建业务组
            </button>
          </div>
          <table>
            <thead><tr><th>业务组</th><th>团队</th><th>命名空间</th><th>挂载</th></tr></thead>
            <tbody>
              <tr v-for="g in access.groups" :key="g.id">
                <td>
                  <div class="cell-main">{{ g.name }}</div>
                  <div class="cell-sub mono">{{ g.id }}</div>
                </td>
                <td class="dim mono" style="font-size:11px">{{ g.team_id ? '已关联' : '—' }}</td>
                <td>
                  <span v-for="ns in g.namespaces" :key="ns" class="capchip" style="margin:0 4px 4px 0;cursor:pointer"
                        :title="'点击解除'" @click="detachNs(g, ns)">{{ ns }} ×</span>
                  <span v-if="!g.namespaces.length" class="tiny">尚未挂载</span>
                </td>
                <td>
                  <div style="display:flex;gap:6px">
                    <input v-model="nsDraft[g.id]" class="sel" style="width:130px" placeholder="namespace"
                           @keyup.enter="attachNs(g)" />
                    <button class="btn ghost sm" @click="attachNs(g)">挂上</button>
                  </div>
                </td>
              </tr>
            </tbody>
          </table>
          <div class="capnote" style="padding:10px 16px">
            一个 namespace 只能属于一个业务组。这张映射在 CMDB 落地前是资源归属的唯一来源，刻意做成一张能整体替换的表。
          </div>
        </div>

        <!-- 授权 -->
        <div class="card">
          <div class="sec">
            <h2>授权（谁 · 什么角色 · 什么范围）</h2>
            <button class="btn sm" @click="openBinding">新增授权</button>
          </div>
          <table>
            <thead>
              <tr><th>主体</th><th>角色</th><th>范围</th><th>授予人</th><th>时间</th><th></th></tr>
            </thead>
            <tbody>
              <tr v-for="b in access.bindings" :key="b.id">
                <td>
                  <div class="cell-main">{{ subjectLabel(b) }}</div>
                  <div class="cell-sub">{{ b.subject_type === 'group' ? '用户组' : '个人' }}</div>
                </td>
                <td><span class="capchip">{{ access.roles[b.role]?.name || b.role }}</span></td>
                <td class="dim">
                  <span v-if="b.scope_type === 'global'">全局</span>
                  <span v-else class="mono">{{ b.scope_id }}</span>
                </td>
                <td class="dim">{{ b.granted_by }}</td>
                <td class="dim">{{ b.granted_at }}</td>
                <td style="text-align:right">
                  <button class="btn ghost sm" @click="removeBinding(b)">撤销</button>
                </td>
              </tr>
              <tr v-if="!access.bindings.length && !accessLoading">
                <td colspan="6"><div class="empty">还没有任何授权。没有绑定的人登录后什么都看不见。</div></td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>

      <!-- 应用接入 -->
      <template v-else-if="tab === 'clients'">
        <div class="card" style="padding:14px 16px;margin-bottom:12px">
          <div style="display:flex;align-items:center;gap:8px">
            <span style="font-size:12.5px;font-weight:500">authd 自己是 OIDC Provider</span>
            <span class="dtag">issuer</span>
          </div>
          <p class="tiny" style="margin-top:4px">接一个新系统要三件事：这里注册 → 对方配 issuer/clientID/clientSecret → 回调地址对得上。</p>
          <div class="mono" style="font-size:11px;line-height:1.95;margin-top:8px;color:var(--text-2)">
            issuer&nbsp;&nbsp;&nbsp;&nbsp;{{ origin }}<br />
            discovery&nbsp;{{ origin }}/.well-known/openid-configuration<br />
            jwks&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;{{ origin }}/.well-known/jwks.json
          </div>
        </div>

        <div class="card">
          <div class="sec">
            <h2>OIDC 客户端</h2>
            <button class="btn sm" @click="openClient">注册客户端</button>
          </div>
          <table>
            <thead>
              <tr><th>应用</th><th>类型</th><th>回调地址</th><th>scopes</th><th></th></tr>
            </thead>
            <tbody>
              <tr v-for="c in clients" :key="c.client_id">
                <td>
                  <div class="cell-main">{{ c.name || c.client_id }}</div>
                  <div class="cell-sub mono">{{ c.client_id }}</div>
                </td>
                <td>
                  <span class="pill" :class="c.public ? 'warn' : 'ok'">{{ c.public ? 'public + PKCE' : 'confidential' }}</span>
                </td>
                <td class="dim mono" style="font-size:11px;word-break:break-all;max-width:260px">
                  {{ c.redirect_uris.join('  ') }}
                </td>
                <td>
                  <span v-for="sc in c.scopes" :key="sc" class="capchip" style="margin:0 4px 4px 0">{{ sc }}</span>
                </td>
                <td style="text-align:right">
                  <button class="btn ghost sm" @click="removeClient(c)">删除</button>
                </td>
              </tr>
              <tr v-if="!clients.length">
                <td colspan="5"><div class="empty">还没有客户端。接第一个系统时在这里注册。</div></td>
              </tr>
            </tbody>
          </table>
          <div class="capnote" style="padding:10px 16px">
            confidential 客户端的 secret 只在创建时返回一次，库里存 bcrypt，丢了只能删了重建。
            public 客户端（SPA/CLI）没有 secret，必须用 PKCE。
          </div>
        </div>
      </template>

      <!-- 变更记录 -->
      <template v-else>
        <div class="card">
          <div class="sec">
            <h2>变更记录</h2>
            <span class="tiny">来自 core_audit，只追加不修改</span>
          </div>
          <table>
            <thead>
              <tr><th style="width:130px">时间</th><th style="width:110px">动作</th><th style="width:170px">操作人</th><th>对象</th><th>详情</th></tr>
            </thead>
            <tbody>
              <tr v-for="(e, i) in audit" :key="i">
                <td class="mono dim" style="font-size:11.5px">{{ e.at }}</td>
                <td><span class="pill" :class="actionCls(e.action)">{{ actionLabel(e.action) }}</span></td>
                <td class="dim">{{ e.actor }}</td>
                <td>
                  <div class="cell-main" style="font-size:12.5px">{{ e.object }}</div>
                  <div class="cell-sub mono">{{ e.object_id ? e.object_id.slice(0, 8) : '—' }}</div>
                </td>
                <td class="dim mono" style="font-size:11px">{{ detailText(e.detail) }}</td>
              </tr>
              <tr v-if="!audit.length && !auditLoading">
                <td colspan="5"><div class="empty">还没有记录。授权、撤销、审批都会写进这里。</div></td>
              </tr>
            </tbody>
          </table>
          <div class="capnote" style="padding:10px 16px">
            权限变更和审批决策共用这一张表。登录事件不在这里 —— 它们归 authd 的 login_events。
          </div>
        </div>
      </template>
    </template>

    <!-- 新建用户 -->
    <div v-if="creating" class="modal-bg" @click.self="creating = false">
      <div class="modal">
        <h3>新建用户</h3>
        <div class="mb">
          <div class="fld"><label>邮箱</label><input v-model="form.email" placeholder="zhang.san@example.com" /></div>
          <div class="fld"><label>姓名</label><input v-model="form.name" placeholder="张三" /></div>
          <div class="fld"><label>初始密码</label><input v-model="form.password" type="password" placeholder="至少 12 位，非纯数字" /></div>
          <div class="fld">
            <label>平台角色</label>
            <select v-model="form.role">
              <option value="user">成员</option>
              <option value="admin">管理员</option>
            </select>
          </div>
          <p class="tiny">密码只输入一次，库里存 bcrypt。业务权限在「角色与权限」里另外授予。</p>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="creating = false">取消</button>
          <button class="btn sm" @click="createUser">创建</button>
        </div>
      </div>
    </div>

    <!-- 新建业务组 -->
    <div v-if="newGroup" class="modal-bg" @click.self="newGroup = null">
      <div class="modal">
        <h3>新建业务组</h3>
        <div class="mb">
          <div class="fld"><label>id</label><input v-model="newGroup.id" placeholder="pg-ha（小写字母、数字、- 和 _）" /></div>
          <div class="fld"><label>显示名</label><input v-model="newGroup.name" placeholder="PG 高可用集群" /></div>
          <p class="tiny">团队与负责人由团队管理维护（成员多对多，负责人是成员的一种角色）。</p>
          <div class="fld"><label>说明</label><input v-model="newGroup.description" placeholder="可选" /></div>
          <p class="tiny">id 会出现在 scope 里（日志、绑定、Token），建完不建议改。</p>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="newGroup = null">取消</button>
          <button class="btn sm" @click="createGroup">创建</button>
        </div>
      </div>
    </div>

    <!-- 注册客户端 -->
    <div v-if="newClient" class="modal-bg" @click.self="newClient = null">
      <div class="modal">
        <h3>注册 OIDC 客户端</h3>
        <div class="mb">
          <div class="fld"><label>client_id</label><input v-model="newClient.client_id" placeholder="grafana" /></div>
          <div class="fld"><label>显示名</label><input v-model="newClient.name" placeholder="Grafana" /></div>
          <div class="fld">
            <label>回调地址（一行一个，必须精确匹配）</label>
            <textarea v-model="newClient.redirect_uris" rows="2"
                      placeholder="https://grafana.ss-vip.cn/login/generic_oauth"
                      style="width:100%;padding:7px 10px;font-family:var(--mono);font-size:11.5px;border:1px solid var(--border-2);border-radius:8px"></textarea>
          </div>
          <div class="fld">
            <label>scopes（空格分隔）</label>
            <input v-model="newClient.scopes" />
          </div>
          <label style="display:flex;align-items:center;gap:8px;font-size:12.5px">
            <input type="checkbox" v-model="newClient.public" />
            public 客户端（无 secret，必须 PKCE；SPA / CLI 选这个）
          </label>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="newClient = null">取消</button>
          <button class="btn sm" @click="createClient">注册</button>
        </div>
      </div>
    </div>

    <!-- 一次性 secret -->
    <div v-if="issuedSecret" class="modal-bg" @click.self="issuedSecret = ''">
      <div class="modal">
        <h3>客户端密钥（只显示这一次）</h3>
        <div class="mb">
          <p class="tiny" style="margin-bottom:8px">关掉这个框就再也看不到了，库里只有 bcrypt 哈希。现在复制给对接方。</p>
          <div class="mono" style="padding:10px;background:#FAFAF7;border:1px solid var(--border);border-radius:8px;word-break:break-all;font-size:11.5px">{{ issuedSecret }}</div>
        </div>
        <div class="mf">
          <button class="btn sm" @click="issuedSecret = ''">我已复制</button>
        </div>
      </div>
    </div>

    <!-- 新增授权 -->
    <div v-if="newBinding" class="modal-bg" @click.self="newBinding = null">
      <div class="modal">
        <h3>新增授权</h3>
        <div class="mb">
          <div class="fld">
            <label>主体类型</label>
            <select v-model="newBinding.subjectType">
              <option value="user">个人</option>
              <option value="group">用户组</option>
            </select>
          </div>
          <div class="fld">
            <label>主体</label>
            <select v-if="newBinding.subjectType === 'user'" v-model="newBinding.subjectId">
              <option v-for="u in users" :key="u.id" :value="u.id">{{ u.name || u.email }}（{{ u.email }}）</option>
            </select>
            <input v-else v-model="newBinding.subjectId" placeholder="用户组名（飞书接入后才有数据）" />
          </div>
          <div class="fld">
            <label>角色</label>
            <select v-model="newBinding.role">
              <option v-for="name in roleNames" :key="name" :value="name">{{ access.roles[name].name }}</option>
            </select>
          </div>
          <div class="fld">
            <label>范围</label>
            <select v-model="newBinding.scopeType">
              <option value="global">全局</option>
              <option value="busi_group">业务组</option>
            </select>
          </div>
          <div v-if="newBinding.scopeType === 'busi_group'" class="fld">
            <label>业务组</label>
            <select v-model="newBinding.scopeId">
              <option v-for="g in groupOptions" :key="g.id" :value="g.id">{{ g.name }}（{{ g.id }}）</option>
            </select>
          </div>
          <p class="tiny">全局 = 所有资源；业务组 = 只在这个组覆盖的 namespace 上生效。</p>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="newBinding = null">取消</button>
          <button class="btn sm" @click="addBinding">授权</button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.member-dropdown {
  position: absolute;
  top: 38px;
  left: 0;
  right: 0;
  background: var(--bg-1);
  border: 1px solid var(--border-2);
  border-radius: 8px;
  box-shadow: 0 6px 20px rgba(0,0,0,0.08);
  z-index: 10;
  max-height: 240px;
  overflow-y: auto;
}
.member-option {
  display: flex;
  align-items: center;
  gap: 10px;
  padding: 8px 12px;
  cursor: pointer;
  font-size: 13px;
}
.member-option:hover { background: var(--bg-2); }
</style>
