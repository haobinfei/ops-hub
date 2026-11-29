<script setup>
import { computed, onMounted, reactive, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import { api } from '../lib/api';
import { store, can, toast } from '../lib/store';
import { ROLES, DOMAINS, CAP_DOMAIN, CLIENTS, CHANGES } from '../data/mock';

const route = useRoute();
const router = useRouter();
const tabs = [
  ['users', '用户'],
  ['roles', '角色与权限'],
  ['clients', '应用接入'],
  ['log', '变更记录'],
];
const tab = computed(() => route.params.tab || 'users');
const origin = window.location.origin;

// ---------- 用户（真实接口） ----------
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

// ---------- 角色（示例数据，能力矩阵可编辑） ----------
const roleId = ref('sre');
const role = computed(() => ROLES.find((r) => r.id === roleId.value) || ROLES[0]);
const draft = ref([...role.value.caps]);
watch(role, (r) => { draft.value = [...r.caps]; });

const diff = computed(() => ({
  add: draft.value.filter((c) => !role.value.caps.includes(c)),
  del: role.value.caps.filter((c) => !draft.value.includes(c)),
}));
const dirty = computed(() => diff.value.add.length > 0 || diff.value.del.length > 0);

function toggleCap(cap, on) {
  const dom = DOMAINS.find((d) => d.key === CAP_DOMAIN[cap]);
  const readCap = dom.caps[0].c;
  if (on) {
    if (!draft.value.includes(cap)) draft.value = [...draft.value, cap];
    if (cap !== readCap && !draft.value.includes(readCap)) {
      draft.value = [...draft.value, readCap];
      toast(`已自动勾选 ${readCap}，否则这项权限没有意义`);
    }
  } else {
    draft.value = draft.value.filter((c) => c !== cap);
    if (cap === readCap) {
      const others = dom.caps.map((x) => x.c).filter((c) => c !== readCap && draft.value.includes(c));
      if (others.length) {
        draft.value = draft.value.filter((c) => !others.includes(c));
        toast('已同时关闭该域下的其它动作');
      }
    }
  }
}

function saveRole() {
  role.value.caps = [...draft.value];
  const parts = [];
  if (diff.value.add.length) parts.push('新增 ' + diff.value.add.join('、'));
  if (diff.value.del.length) parts.push('移除 ' + diff.value.del.join('、'));
  CHANGES.unshift({ t: '刚刚', who: store.me?.name || '我', text: `给角色「${role.value.name}」${parts.join('，')}` });
  toast('已保存（示例数据，暂未落库）');
}

function resetRole() {
  draft.value = [...role.value.caps];
}

const chipCount = (r) => (r.caps.length ? `${r.caps.length} 项` : '0 项');

onMounted(() => { if (tab.value === 'users') loadUsers(); });
watch(tab, (t) => { if (t === 'users') loadUsers(); });
</script>

<template>
  <div class="page">
    <PageHead title="用户与权限" sub="运维系统的身份组件：对内管人与角色，对外用 OIDC 提供同一份身份">
      <span class="dtag">角色 / 客户端仍为示例</span>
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
              <tr><th>成员</th><th>角色</th><th>状态</th><th>最近登录</th><th></th></tr>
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
          这张表来自 authd 的 <span class="mono">/api/v1/users</span>，改角色与启停会立刻写库。
          停用只禁止登录，历史操作记录保留。
        </p>
      </template>

      <!-- 角色 -->
      <template v-else-if="tab === 'roles'">
        <div class="pmwrap">
          <div class="rolelist">
            <div
              v-for="r in ROLES"
              :key="r.id"
              class="roleitem"
              :class="{ on: r.id === roleId }"
              @click="roleId = r.id"
            >
              <div class="rn">{{ r.name }}</div>
              <div class="rm">{{ chipCount(r) }}</div>
            </div>
          </div>

          <div>
            <div class="card">
              <div class="rolehead">
                <div><h2>{{ role.name }}</h2><p>{{ role.desc }}</p></div>
                <div class="acts">
                  <span class="dtag">{{ role.builtin ? '内置' : '自定义' }}</span>
                </div>
              </div>
              <div class="matrix">
                <div v-for="d in DOMAINS" :key="d.key" class="dom">
                  <div class="dh">
                    {{ d.name }}
                    <span>{{ d.caps.filter((x) => draft.includes(x.c)).length }}/{{ d.caps.length }}</span>
                  </div>
                  <label v-for="x in d.caps" :key="x.c" class="caprow">
                    <input
                      type="checkbox"
                      :checked="draft.includes(x.c)"
                      @change="toggleCap(x.c, $event.target.checked)"
                    />
                    <div>
                      <div class="cn">{{ x.c }}</div>
                      <div class="cd">{{ x.d }}</div>
                    </div>
                  </label>
                </div>
              </div>
            </div>

            <div class="savebar" :class="{ off: !dirty }">
              <div class="si">
                未保存：
                <b v-if="diff.add.length" class="plus">+{{ diff.add.length }}</b>
                <b v-if="diff.del.length" class="minus">−{{ diff.del.length }}</b>
              </div>
              <div class="sa">
                <button class="btn ghost sm" @click="resetRole">放弃</button>
                <button class="btn sm" @click="saveRole">保存</button>
              </div>
            </div>
          </div>
        </div>
        <p class="tiny" style="margin-top:10px">
          角色与能力矩阵是示例数据，保存只改内存。接入后应落到 <span class="mono">iam/roles.yaml</span>，由 UI 提交 commit。
        </p>
      </template>

      <!-- 应用接入 -->
      <template v-else-if="tab === 'clients'">
        <div class="card" style="padding:14px 16px;margin-bottom:12px">
          <div style="display:flex;align-items:center;gap:8px">
            <span style="font-size:12.5px;font-weight:500">authd 自己是 OIDC Provider</span>
            <span class="dtag">issuer</span>
          </div>
          <p class="tiny" style="margin-top:4px">四个站、外部系统、CLI 全部走这一套。</p>
          <div class="mono" style="font-size:11px;line-height:1.95;margin-top:8px;color:var(--text-2)">
            issuer&nbsp;&nbsp;&nbsp;&nbsp;{{ origin }}<br />
            discovery&nbsp;{{ origin }}/.well-known/openid-configuration<br />
            jwks&nbsp;&nbsp;&nbsp;&nbsp;&nbsp;{{ origin }}/.well-known/jwks.json
          </div>
        </div>
        <div class="card">
          <div class="sec">
            <h2>OIDC 客户端</h2>
            <span class="tiny">示例数据，接口已就绪：GET/POST /api/v1/clients</span>
          </div>
          <table>
            <thead>
              <tr><th>应用</th><th>类型</th><th>回调地址</th><th>scopes</th><th>状态</th><th>最近使用</th></tr>
            </thead>
            <tbody>
              <tr v-for="c in CLIENTS" :key="c.clientId" :class="{ umuted: c.status !== 'active' }">
                <td><div class="cell-main">{{ c.name }}</div><div class="cell-sub mono">{{ c.clientId }}</div></td>
                <td class="dim" style="font-size:11.5px">{{ c.type }}</td>
                <td class="dim mono" style="font-size:11px;word-break:break-all;max-width:220px">{{ c.redirect }}</td>
                <td><span v-for="s in c.scopes" :key="s" class="capchip" style="margin-right:4px">{{ s }}</span></td>
                <td>
                  <span class="pill" :class="c.status === 'active' ? 'ok' : 'idle'">
                    {{ c.status === 'active' ? '启用' : '已停用' }}
                  </span>
                </td>
                <td class="dim">{{ c.last }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>

      <!-- 变更记录 -->
      <template v-else>
        <div class="card">
          <div v-for="(c, i) in CHANGES" :key="i" style="display:flex;gap:14px;padding:11px 16px;border-bottom:1px solid #F1EFEA">
            <span class="mono tiny" style="flex:0 0 86px;color:var(--text-3)">{{ c.t }}</span>
            <span style="flex:0 0 62px">{{ c.who }}</span>
            <span style="font-size:12.5px">{{ c.text }}</span>
          </div>
        </div>
        <p class="tiny" style="margin-top:10px">权限变更只追加不修改，和作业审计走同一套存储。</p>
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
            <label>角色</label>
            <select v-model="form.role">
              <option value="user">成员</option>
              <option value="admin">管理员</option>
            </select>
          </div>
          <p class="tiny">密码只在这里输入一次，库里存 bcrypt。用户首次登录后应自行修改。</p>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="creating = false">取消</button>
          <button class="btn sm" @click="createUser">创建</button>
        </div>
      </div>
    </div>
  </div>
</template>
