<script setup>
import { computed, onMounted, reactive, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import StateBlock from '../components/StateBlock.vue';
import { api } from '../lib/api';
import { store, can, toast } from '../lib/store';
import { DOMAINS, CAP_DOMAIN } from '../data/mock';
import { useEsc } from '../lib/useEsc';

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


// ---------- 团队（core ListTeams：成员 + (集群, namespace) 归属） ----------
// 团队与角色共用一次 loadAccess：accessLoading / accessErr 也是两处共用
// 每个团队一份「加成员 / 挂资源作用域」输入状态，避免多个团队块共用同一选择框
const teamInputs = reactive({});

function inputOf(team) {
  if (!teamInputs[team.id]) {
    teamInputs[team.id] = { userId: '', role: 'member', cluster: '', namespace: '' };
  }
  return teamInputs[team.id];
}

// 可选成员：还没在这个团队里的人（下拉选择，不再手输搜索）
function availableUsers(team) {
  const ids = new Set((team.members || []).map((m) => m.user_id));
  return (users.value || []).filter((u) => !ids.has(u.id));
}

async function submitAddMember(team) {
  const inp = inputOf(team);
  if (!inp.userId) {
    toast('先在下拉里选一个用户', 'bad');
    return;
  }
  try {
    await api.addTeamMember(team.id, inp.userId, inp.role);
    inp.userId = '';
    await loadAccess();
    toast('已添加成员');
  } catch (e) {
    toast(e.message || '添加失败', 'bad');
  }
}

async function setRole(team, member, role) {
  try {
    await api.addTeamMember(team.id, member.user_id, role);
    await loadAccess();
    toast(role === 'owner' ? '已设为负责人' : '已改为成员');
  } catch (e) {
    toast(e.message || '操作失败', 'bad');
  }
}

async function removeMember(team, member) {
  if (!confirm(`把 ${member.name || member.email} 移出「${team.name}」？`)) return;
  try {
    await api.removeTeamMember(team.id, member.user_id);
    await loadAccess();
    toast('已移除');
  } catch (e) {
    toast(e.message || '移除失败', 'bad');
  }
}

// 新建团队弹窗：只填 name + description；成员与 namespace 建好后在团队块里加
const newTeam = ref(null);
const newTeamNameErr = ref('');
const TEAM_NAME_RE = /^[a-z0-9_-]{1,64}$/;

function openTeam() {
  newTeamNameErr.value = '';
  newTeam.value = { name: '', description: '' };
}

async function createTeam() {
  const f = newTeam.value;
  const name = f.name.trim();
  if (!TEAM_NAME_RE.test(name)) {
    newTeamNameErr.value = '只能用 1–64 位小写字母、数字和 - _';
    return;
  }
  newTeamNameErr.value = '';
  try {
    await api.createGroup({ name, description: f.description.trim() });
    newTeam.value = null;
    await loadAccess();
    toast(`已创建团队 ${name}`);
  } catch (e) {
    if (e.status === 409) {
      newTeamNameErr.value = e.message || '团队已存在';
      return;
    }
    toast(e.message || '创建失败', 'bad');
  }
}

// ---------- 用户（authd） ----------
const users = ref([]);
const loading = ref(false);
const usersErr = ref('');
const creating = ref(false);
const form = reactive({ email: '', name: '', password: '', role: 'user' });

async function loadUsers() {
  loading.value = true;
  usersErr.value = '';
  try {
    const d = await api.listUsers();
    users.value = d.users || [];
  } catch (e) {
    usersErr.value = e.message || '加载用户失败';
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

// 飞书绑定（ADR 0009）：手动把 open_id 挪到指定账号上。典型场景是
// 飞书首次登录自动建了个成员号，管理员把绑定挪到自己账号后停用那个自动号。
async function bindFeishu(u) {
  const openId = window.prompt(`为 ${u.email} 绑定飞书账号：粘贴 open_id（ou_ 开头，可在已绑定用户的「飞书」列悬浮复制）`, '');
  if (!openId) return;
  await patchUser(u, { feishu_open_id: openId.trim() });
}

async function unbindFeishu(u) {
  if (!window.confirm(`解绑 ${u.email} 的飞书账号？解绑后将无法再扫码登录`)) return;
  await patchUser(u, { feishu_open_id: '' });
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
const access = ref({ roles: {}, groups: [], bindings: [], scopeClusters: [], wildcardNamespaces: [] });
const accessLoading = ref(false);
const accessErr = ref('');
const roleId = ref('');
const newBinding = ref(null);

async function loadAccess() {
  accessLoading.value = true;
  accessErr.value = '';
  try {
    // 后端可能把空数组序列化成 null（Go nil slice）：这里统一归一化，
    // 避免模板里 access.groups.length / t.members.length / t.namespaces.length 抛
    // "Cannot read properties of null (reading 'length')"。
    const d = (await api.access()) || {};
    const groups = Array.isArray(d.groups) ? d.groups : [];
    const clusters = Array.isArray(d.scope_options?.clusters) ? d.scope_options.clusters : [];
    access.value = {
      roles: d.roles && typeof d.roles === 'object' ? d.roles : {},
      groups: groups.map((t) => ({
        ...t,
        members: Array.isArray(t.members) ? t.members : [],
        namespaces: Array.isArray(t.namespaces) ? t.namespaces : [],
      })),
      bindings: Array.isArray(d.bindings) ? d.bindings : [],
      scopeClusters: clusters.map((c) => ({
        ...c,
        namespaces: Array.isArray(c.namespaces) ? c.namespaces : [],
      })),
      wildcardNamespaces: Array.isArray(d.scope_options?.wildcard_namespaces)
        ? d.scope_options.wildcard_namespaces
        : [],
    };
    const names = Object.keys(access.value.roles);
    if (!roleId.value && names.length) roleId.value = names[0];
  } catch (e) {
    accessErr.value = e.message || '加载权限失败';
  } finally {
    accessLoading.value = false;
  }
}

// 资源作用域下拉：集群 → 命名空间。
// '*' 是所有集群（命名空间取全集群并集）；已挂载的集群/命名空间也要留在选项里
// （指标后端不可用或 namespace 已不存在时，管理员仍能看到并解除它）。
function clusterChoices(team) {
  const set = new Set((access.value.scopeClusters || []).map((c) => c.cluster));
  for (const sc of team?.namespaces || []) {
    if (sc.cluster) set.add(sc.cluster);
  }
  return [...set].sort();
}

function namespaceChoices(team, cluster) {
  if (!cluster) return [];
  const set = new Set();
  if (cluster === '*') {
    for (const c of access.value.scopeClusters || []) {
      for (const n of c.namespaces || []) set.add(n);
    }
    for (const n of access.value.wildcardNamespaces || []) set.add(n);
    for (const sc of team?.namespaces || []) {
      if (sc.cluster === '*') set.add(sc.namespace);
    }
  } else {
    const hit = (access.value.scopeClusters || []).find((c) => c.cluster === cluster);
    for (const n of hit?.namespaces || []) set.add(n);
    for (const sc of team?.namespaces || []) {
      if (sc.cluster === cluster) set.add(sc.namespace);
    }
  }
  return [...set].sort();
}

// 切换集群时，已选 namespace 不在新集群的选项里就清空，避免提交出「集群 A + 集群 B 的 ns」
function onClusterChange(team) {
  const inp = inputOf(team);
  if (!namespaceChoices(team, inp.cluster).includes(inp.namespace)) {
    inp.namespace = '';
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
      scope_id: f.scopeType === 'team' ? f.scopeId : '',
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

async function attachNs(team) {
  const inp = inputOf(team);
  if (!inp.cluster || !inp.namespace) {
    toast('先选集群和命名空间', 'bad');
    return;
  }
  const { cluster, namespace } = inp;
  try {
    await api.attachNamespace(team.name, cluster, namespace);
    inp.namespace = '';
    await loadAccess();
    toast(`已把 ${cluster} / ${namespace} 挂到团队 ${team.name}`);
  } catch (e) {
    toast(e.message || '挂载失败', 'bad');
  }
}

async function detachNs(team, sc) {
  try {
    await api.detachNamespace(team.name, sc.cluster, sc.namespace);
    await loadAccess();
  } catch (e) {
    toast(e.message || '解除失败', 'bad');
  }
}

// ---------- 变更记录（core_audit） ----------
const audit = ref([]);
const auditLoading = ref(false);
const auditErr = ref('');

const ACTION_META = {
  'rbac.grant': { label: '授权', cls: 'ok' },
  'rbac.revoke': { label: '撤销', cls: 'bad' },
  'approval.approve': { label: '审批通过', cls: 'ok' },
  'approval.reject': { label: '审批驳回', cls: 'bad' },
  'team.create': { label: '新建团队', cls: 'run' },
  'team.attach_ns': { label: '挂载命名空间', cls: 'run' },
  'team.detach_ns': { label: '解除命名空间', cls: 'idle' },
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
  auditErr.value = '';
  try {
    const d = await api.listAudit(50);
    audit.value = d.events || [];
  } catch (e) {
    auditErr.value = e.message || '加载变更记录失败';
  } finally {
    auditLoading.value = false;
  }
}

// ---------- OIDC 客户端（authd） ----------
const clients = ref([]);
const clientsLoading = ref(false);
const clientsErr = ref('');
const newClient = ref(null);
const issuedSecret = ref('');

async function loadClients() {
  clientsLoading.value = true;
  clientsErr.value = '';
  try {
    const d = await api.listClients();
    clients.value = d.clients || [];
  } catch (e) {
    clientsErr.value = e.message || '加载客户端失败';
  } finally {
    clientsLoading.value = false;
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
    scopeId: groupOptions.value[0]?.name || '',
  };
}

onMounted(async () => {
  if (tab.value === 'users' || tab.value === 'roles') await loadUsers();
  if (tab.value === 'teams') {
    await loadUsers();
    await loadAccess();
  }
  if (tab.value === 'roles') await loadAccess();
  if (tab.value === 'clients') await loadClients();
  if (tab.value === 'log') await loadAudit();
});
watch(tab, async (t) => {
  if (t === 'users') await loadUsers();
  if (t === 'teams') {
    await loadUsers();
    await loadAccess();
  }
  if (t === 'roles') {
    await loadUsers();
    await loadAccess();
  }
  if (t === 'clients') await loadClients();
  if (t === 'log') await loadAudit();
});

// 五个弹窗统一 Esc 关闭（原先只能点遮罩）
useEsc(() => !!creating.value, () => { creating.value = false; });
useEsc(() => !!newTeam.value, () => { newTeam.value = null; });
useEsc(() => !!newClient.value, () => { newClient.value = null; });
useEsc(() => !!issuedSecret.value, () => { issuedSecret.value = ''; });
useEsc(() => !!newBinding.value, () => { newBinding.value = null; });

</script>

<template>
  <div class="page">
    <PageHead title="用户与权限" sub="身份来自 authd，能力由 core 按「角色 + 团队」判定">
      <span class="dtag">角色定义在 roles.yaml</span>
    </PageHead>

    <div v-if="!can('iam:manage')" class="card tpanel">
      <div class="np-title">你没有 iam:manage</div>
      <p class="tiny np-desc">导航里也不会出现这一项。壳只做可见性，接口侧独立校验。</p>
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
              <tr><th>成员</th><th>平台角色</th><th>状态</th><th>飞书</th><th>最近登录</th><th></th></tr>
            </thead>
            <tbody>
              <tr v-for="u in users" :key="u.id" :class="{ umuted: u.status !== 'active' }">
                <td>
                  <div class="inline">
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
                <td>
                  <span v-if="u.feishu_open_id" class="mono tiny" :title="u.feishu_open_id">已绑定</span>
                  <span v-else class="dim">—</span>
                </td>
                <td class="dim">{{ u.last_login_at ? new Date(u.last_login_at).toLocaleString() : '从未登录' }}</td>
                <td class="num">
                  <button v-if="!u.feishu_open_id" class="btn ghost sm" @click="bindFeishu(u)">绑飞书</button>
                  <button v-else class="btn ghost sm" @click="unbindFeishu(u)">解绑</button>
                  <button class="btn ghost sm" @click="resetPassword(u)">重置密码</button>
                </td>
              </tr>
              <tr v-if="usersErr">
                <td colspan="6">
                  <StateBlock kind="error" title="用户列表加载失败" :desc="usersErr">
                    <button class="btn ghost sm" @click="loadUsers">重试</button>
                  </StateBlock>
                </td>
              </tr>
              <tr v-else-if="loading">
                <td colspan="6"><StateBlock kind="loading" :rows="3" /></td>
              </tr>
              <tr v-else-if="!users.length">
                <td colspan="6">
                  <StateBlock kind="empty" title="还没有用户" desc="先建一个管理员。" />
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <p class="tiny mt-3">
          这张表来自 authd 的 <span class="mono">/api/v1/users</span>。这里的「平台角色」只管能不能进认证控制台，
          真正的业务权限在下面的「角色与权限」里。
          「飞书」是扫码登录的绑定关系（ADR 0009）：首次扫码按邮箱自动绑定或自动建号，
          也可以在这里手动绑定 / 解绑（把 open_id 挪到另一个账号上）。
        </p>
      </template>

      <!-- 团队 -->
      <template v-else-if="tab === 'teams'">
        <div class="card">
          <div class="sec">
            <h2>团队</h2>
            <div class="inline">
              <span class="tiny">成员多对多：一个人可属多个团队，负责人是成员的一种角色</span>
              <button class="btn sm" @click="openTeam">新建团队</button>
            </div>
          </div>
          <div v-if="accessErr">
            <StateBlock kind="error" title="团队加载失败" :desc="accessErr">
              <button class="btn ghost sm" @click="loadAccess">重试</button>
            </StateBlock>
          </div>
          <StateBlock v-else-if="accessLoading" kind="loading" variant="card" :rows="2" />
          <StateBlock
            v-else-if="!access.groups.length" kind="empty" title="还没有团队"
            desc="团队是唯一的身份单元：先建团队，再把人和命名空间挂上去。"
          >
            <button class="btn sm" @click="openTeam">新建团队</button>
          </StateBlock>

          <div v-for="t in access.groups" :key="t.name" class="team-block">
            <div class="team-head">
              <span class="team-name">{{ t.name }}</span>
              <span class="pill idle">{{ t.source }}</span>
              <span class="tiny" v-if="t.description">{{ t.description }}</span>
            </div>

            <!-- 成员列表 -->
            <div class="member-list">
              <div v-for="m in t.members" :key="m.user_id" class="member-row">
                <span class="avatar avatar-lg">{{ (m.name || m.email).charAt(0) }}</span>
                <div class="member-mid">
                  <div class="member-name">{{ m.name || m.email }}</div>
                  <div class="mono member-mail">{{ m.email }}</div>
                </div>
                <select class="sel sel-role" :id="'team-member-role-' + t.id + '-' + m.user_id"
                        name="team-member-role" aria-label="成员角色"
                        :value="m.role" @change="setRole(t, m, $event.target.value)">
                  <option value="owner">负责人</option>
                  <option value="member">成员</option>
                </select>
                <button class="btn ghost sm" @click="removeMember(t, m)">移除</button>
              </div>
              <div v-if="!t.members.length" class="tiny member-none">还没有成员</div>
            </div>

            <!-- 加成员：下拉选择用户（每个团队独立选择框） -->
            <div class="team-add">
              <select v-model="inputOf(t).userId" :id="'team-member-select-' + t.id"
                      name="team-member-select" aria-label="选择要添加的成员" class="sel team-select">
                <option value="" disabled>选择成员…</option>
                <option v-for="u in availableUsers(t)" :key="u.id" :value="u.id">
                  {{ u.name || u.email }}（{{ u.email }}）
                </option>
              </select>
              <select v-model="inputOf(t).role" :id="'team-add-role-' + t.id" name="team-add-role"
                      aria-label="新成员角色" class="sel sel-add">
                <option value="member">成员</option>
                <option value="owner">负责人</option>
              </select>
              <button class="btn" :disabled="!inputOf(t).userId"
                      @click="submitAddMember(t)">加成员</button>
            </div>

            <!-- 资源作用域（集群 + 命名空间归属） -->
            <div class="ns-block">
              <div class="tiny mb-6">资源作用域（集群 + 命名空间）</div>
              <div v-if="t.namespaces.length" class="ns-list">
                <span v-for="sc in t.namespaces" :key="sc.cluster + '/' + sc.namespace"
                      class="capchip ns-chip"
                      :title="'点击解除'" @click="detachNs(t, sc)">{{ sc.cluster }} / {{ sc.namespace }} ×</span>
              </div>
              <div v-else class="tiny c-3">尚未挂载命名空间</div>
              <div class="ns-add">
                <select v-model="inputOf(t).cluster" :id="'team-cluster-' + t.id" name="team-cluster"
                        aria-label="选择集群" class="sel ns-select" @change="onClusterChange(t)">
                  <option value="" disabled>选择集群…</option>
                  <option value="*">所有集群（*）</option>
                  <option v-for="c in clusterChoices(t)" :key="c" :value="c">{{ c }}</option>
                </select>
                <select v-model="inputOf(t).namespace" :id="'team-namespace-' + t.id" name="team-namespace"
                        aria-label="选择命名空间" class="sel ns-select" :disabled="!inputOf(t).cluster">
                  <option value="" disabled>选择命名空间…</option>
                  <option v-for="ns in namespaceChoices(t, inputOf(t).cluster)" :key="ns" :value="ns">{{ ns }}</option>
                </select>
                <button class="btn ghost sm" :disabled="!inputOf(t).cluster || !inputOf(t).namespace"
                        @click="attachNs(t)">挂载</button>
              </div>
            </div>
          </div>
        </div>
        <p class="tiny mt-10">
          团队是唯一身份：成员（<span class="mono">group_members</span>，负责人是 role=owner 的成员）
          与资源作用域（namespace 归属）都在这里管理。
        </p>
      </template>

      <!-- 角色与权限 -->
      <template v-else-if="tab === 'roles'">
        <div v-if="accessErr" class="card mb-3">
          <StateBlock kind="error" title="角色与权限加载失败" :desc="accessErr">
            <button class="btn ghost sm" @click="loadAccess">重试</button>
          </StateBlock>
        </div>

        <!-- 角色 -->
        <div v-else class="card mb-3">
          <div class="sec">
            <h2>角色</h2>
            <span class="tiny">只读 —— 定义在 internal/core/authz/roles.yaml，改它走 PR</span>
          </div>
          <StateBlock v-if="accessLoading" kind="loading" variant="card" :rows="2" />
          <div v-else class="pmwrap">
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
                <td class="ta-r">
                  <button class="btn ghost sm" @click="removeBinding(b)">撤销</button>
                </td>
              </tr>
              <tr v-if="accessLoading">
                <td colspan="6"><StateBlock kind="loading" :rows="3" /></td>
              </tr>
              <tr v-else-if="!access.bindings.length">
                <td colspan="6">
                  <StateBlock kind="empty" title="还没有任何授权"
                              desc="没有绑定的人登录后什么都看不见。" />
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>

      <!-- 应用接入 -->
      <template v-else-if="tab === 'clients'">
        <div class="card pad-2 mb-3">
          <div class="inline">
            <span class="fs-125 fw-5">authd 自己是 OIDC Provider</span>
            <span class="dtag">issuer</span>
          </div>
          <p class="tiny mt-1">接一个新系统要三件事：这里注册 → 对方配 issuer/clientID/clientSecret → 回调地址对得上。</p>
          <div class="mono issuer">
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
                <td class="dim mono redirect">
                  {{ c.redirect_uris.join('  ') }}
                </td>
                <td class="scopes">
                  <span v-for="sc in c.scopes" :key="sc" class="capchip">{{ sc }}</span>
                </td>
                <td class="ta-r">
                  <button class="btn ghost sm" @click="removeClient(c)">删除</button>
                </td>
              </tr>
              <tr v-if="clientsLoading">
                <td colspan="5"><StateBlock kind="loading" :rows="3" /></td>
              </tr>
              <tr v-else-if="clientsErr">
                <td colspan="5">
                  <StateBlock kind="error" title="客户端列表加载失败" :desc="clientsErr">
                    <button class="btn ghost sm" @click="loadClients">重试</button>
                  </StateBlock>
                </td>
              </tr>
              <tr v-else-if="!clients.length">
                <td colspan="5">
                  <StateBlock kind="empty" title="还没有客户端"
                              desc="接第一个系统时在这里注册。" />
                </td>
              </tr>
            </tbody>
          </table>
          <div class="capnote note-pad">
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
                <td class="mono dim fs-115">{{ e.at }}</td>
                <td><span class="pill" :class="actionCls(e.action)">{{ actionLabel(e.action) }}</span></td>
                <td class="dim">{{ e.actor }}</td>
                <td>
                  <div class="cell-main fs-125">{{ e.object }}</div>
                  <div class="cell-sub mono">{{ e.object_id ? e.object_id.slice(0, 8) : '—' }}</div>
                </td>
                <td class="dim mono fs-11">{{ detailText(e.detail) }}</td>
              </tr>
              <tr v-if="auditLoading">
                <td colspan="5"><StateBlock kind="loading" :rows="4" /></td>
              </tr>
              <tr v-else-if="auditErr">
                <td colspan="5">
                  <StateBlock kind="error" title="变更记录加载失败" :desc="auditErr">
                    <button class="btn ghost sm" @click="loadAudit">重试</button>
                  </StateBlock>
                </td>
              </tr>
              <tr v-else-if="!audit.length">
                <td colspan="5">
                  <StateBlock kind="empty" title="还没有记录"
                              desc="授权、撤销、审批都会写进这里。" />
                </td>
              </tr>
            </tbody>
          </table>
          <div class="capnote note-pad">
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

    <!-- 新建团队 -->
    <div v-if="newTeam" class="modal-bg" @click.self="newTeam = null">
      <div class="modal">
        <h3>新建团队</h3>
        <div class="mb">
          <div class="fld">
            <label>团队名</label>
            <input id="team-name" name="team-name" v-model="newTeam.name" autocomplete="off"
                   placeholder="serving" @input="newTeamNameErr = ''" />
            <div v-if="newTeamNameErr" class="err">{{ newTeamNameErr }}</div>
            <div v-else class="tiny mt-1">只能用 1–64 位小写字母、数字和 - _；建好后不可改名。</div>
          </div>
          <div class="fld">
            <label>描述</label>
            <input id="team-description" name="team-description" v-model="newTeam.description"
                   autocomplete="off" placeholder="这个团队管什么" />
          </div>
          <p class="tiny">成员和资源作用域（namespace）建好后在这个团队块里加。</p>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="newTeam = null">取消</button>
          <button class="btn sm" @click="createTeam">创建</button>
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
            <textarea v-model="newClient.redirect_uris" rows="2" class="code"
                      placeholder="https://grafana.ss-vip.cn/login/generic_oauth"></textarea>
          </div>
          <div class="fld">
            <label>scopes（空格分隔）</label>
            <input v-model="newClient.scopes" />
          </div>
          <label class="check">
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
          <p class="tiny mb-2">关掉这个框就再也看不到了，库里只有 bcrypt 哈希。现在复制给对接方。</p>
          <div class="mono codeblock">{{ issuedSecret }}</div>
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
              <option value="team">团队</option>
            </select>
          </div>
          <div v-if="newBinding.scopeType === 'team'" class="fld">
            <label>团队</label>
            <select v-model="newBinding.scopeId">
              <option v-for="g in groupOptions" :key="g.name" :value="g.name">{{ g.name }}</option>
            </select>
          </div>
          <p class="tiny">全局 = 所有资源；团队 = 只在这个团队覆盖的 namespace 上生效。</p>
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
/* 团队块：一个团队一张卡内的一段，块间用底线分隔（左右留白与 .sec 对齐） */
.team-block { border-bottom: 1px solid var(--border-2); padding: 16px 18px; }
.team-block:last-child { border-bottom: none; padding-bottom: 4px; }
.team-head { display: flex; align-items: center; gap: 10px; margin-bottom: 14px; }
.team-name { font-size: 15px; font-weight: 600; }

.member-list { display: flex; flex-direction: column; gap: 8px; margin-bottom: 14px; }
.member-row {
  display: flex; align-items: center; gap: 12px; padding: 8px 12px;
  border: 1px solid var(--border-2); border-radius: var(--r-sm);
}
.member-none { padding: 6px 0; }
.member-mid { flex: 1; min-width: 0; }
.member-name { font-size: 14px; font-weight: 500; }
.member-mail { font-size: 12px; }

.avatar-lg { width: 32px; height: 32px; font-size: 14px; flex: 0 0 auto; }
.avatar-sm { width: 24px; height: 24px; font-size: 12px; }

.sel-role { width: 96px; height: 30px; font-size: 13px; }
.sel-add { width: 96px; }

.team-add { display: flex; gap: 10px; align-items: center; }
.team-select { flex: 1; min-width: 0; }

/* 资源作用域 */
.ns-block { margin-top: 14px; padding-top: 12px; border-top: 1px dashed var(--border-2); }
.ns-list { display: flex; flex-wrap: wrap; gap: 6px; margin-bottom: 8px; }
.ns-chip { cursor: pointer; }
.ns-add { display: flex; gap: 6px; margin-top: 6px; align-items: center; }
.ns-select { flex: 1; min-width: 0; }

/* 应用接入：issuer 三行、回调地址会被长 URL 撑开 */
.issuer { font-size: 11px; line-height: 1.95; margin-top: 8px; color: var(--text-2); }
.redirect { font-size: 11px; word-break: break-all; max-width: 260px; }
.scopes .capchip { margin: 0 4px 4px 0; }
.note-pad { padding: 10px 16px; }

/* 无权限占位 */
.np-title { font-size: 13px; font-weight: 500; }
.np-desc { margin-top: 6px; }
</style>
