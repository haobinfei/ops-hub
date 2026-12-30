<script setup>
/**
 * 新建 / 编辑发布应用向导（PRD 07 §2A.3 / v0.10–v0.13）。
 *
 * 第 1 步 基本信息与 gitops 仓库（连接仓库 → 从仓库文件列表选生效文件 → 从仓库读取组件）
 * 第 2 步 组件与版本模式（versionMode）
 * 第 3 步 落点（key + Argo CD 应用；locked 多组件为 <component> 模板；independent 每组件一对）
 *   单侧应用（无 next 侧，ADR 0008）：扫描 nextKey 为空 → next 两格自动留空并禁用，只填主侧
 * 第 4 步 确认与落地检查（9 项，保存前必须除 owner 外全 ok）
 *
 * 约定：凭据明文只在保存请求里提交一次；编辑时留空 = 不改（服务端不会删凭据）。
 */
import { computed, onMounted, reactive, ref } from 'vue';
import { api } from '../lib/api';
import { toast } from '../lib/store';

const props = defineProps({ app: { type: Object, default: null } });
const emit = defineEmits(['close', 'saved']);

const editing = computed(() => !!(props.app && props.app.id));
const step = ref(0);
const STEPS = ['仓库连接与生效文件', '组件与版本模式', '落点（key + Argo CD 应用）', '确认与落地检查'];

const form = reactive({
  id: '',
  name: '',
  owner: '',
  versionMode: 'locked',
  repo: { url: '', branch: 'master', file: '', auth: { mode: 'ssh', username: '', source: 'db', envRef: '', secret: '' } },
  components: [],
  sides: { next: { key: '', argoApp: '' }, main: { key: '', argoApp: '' } },
  componentSides: [],
});

const connected = ref(false);
const repoFiles = ref([]);
const skipped = ref([]);
const scanned = ref(false);
const connMsg = ref('');
const scanMsg = ref('');
const busy = ref(false);
const saveErr = ref('');

// Argo CD Application 列表：两侧「Argo CD 应用」从列表选（不再手填猜名）。
// 读取失败时退回手填（不让 Argo CD 故障卡死向导）。
const argoApps = ref([]);
const argoAppsErr = ref('');
async function loadArgoApps() {
  argoAppsErr.value = '';
  try {
    const d = await api.deliveryArgoApps();
    argoApps.value = d.apps || [];
  } catch (e) {
    argoApps.value = [];
    argoAppsErr.value = e.message || '读取失败';
  }
}
// 当前值不在列表里时也放进选项（编辑老数据 / 手填回退），避免 select 显示成空
function argoNames(current) {
  const names = argoApps.value.map((a) => a.name);
  if (current && !names.includes(current)) names.unshift(current);
  return names;
}
function argoLabel(name) {
  const a = argoApps.value.find((x) => x.name === name);
  return a && a.releaseUnit ? `${a.name} · ${a.releaseUnit}` : name;
}
// 按注解 platform.io/release-unit 推荐同一发布单元的 next / main 两个 Application
function pickArgoApps(unit) {
  if (!unit) return null;
  const hits = argoApps.value.filter((a) => a.releaseUnit === unit);
  if (!hits.length) return null;
  const next = hits.find((a) => a.name.endsWith('-next'));
  const main = hits.find((a) => a !== next);
  return { next: next ? next.name : '', main: main ? main.name : '' };
}

// 版本源地址列：同一个 versionSource.chart 字段按类型承载不同含义（chart 名 / 镜像 repo / git 地址），
// 标签与占位随类型切换，免得以为没有地方填地址。
const SRC_LABEL = { helm: 'chart 名（Nexus）*', image: '镜像仓库（registry/ns/name）*', git: 'git 仓库地址 *' };
const SRC_PH = {
  helm: 'serving',
  image: 'registry.cn-hangzhou.aliyuncs.com/ss-vip/serving',
  git: 'https://gitlab.ss-vip.cn/haobinfei/serving.git',
};
function srcLabel(c) { return SRC_LABEL[c.versionSource.type] || 'chart / repo *'; }
function srcPlaceholder(c) { return SRC_PH[c.versionSource.type] || ''; }

onMounted(() => {
  loadArgoApps();
  const src = props.app;
  if (!src) return;
  form.id = src.id || '';
  form.name = src.name || '';
  form.owner = src.owner || '';
  form.versionMode = src.versionMode || 'locked';
  form.repo = {
    url: src.repo?.url || '',
    branch: src.repo?.branch || '',
    file: src.repo?.file || '',
    auth: {
      mode: src.repo?.auth?.mode || 'ssh',
      username: src.repo?.auth?.username || '',
      source: src.repo?.auth?.source || 'db',
      envRef: src.repo?.auth?.envRef || '',
      secret: '',
    },
  };
  form.components = JSON.parse(JSON.stringify(src.components || []));
  form.sides = JSON.parse(JSON.stringify(src.sides || { next: { key: '', argoApp: '' }, main: { key: '', argoApp: '' } }));
  form.componentSides = JSON.parse(JSON.stringify(src.componentSides || []));
  // 编辑已有：视为已连接（文件列表含当前生效文件），但组件仍需重新读取才可信
  connected.value = true;
  repoFiles.value = src.repo?.file ? [src.repo.file] : [];
  connMsg.value = '已连通（按已保存配置回填；改仓库/分支/凭据后需重连）';
  scanned.value = form.components.length > 0;
  if (scanned.value) scanMsg.value = `已保存 ${form.components.length} 个组件`;
});

function resetConn(why) {
  connected.value = false;
  repoFiles.value = [];
  skipped.value = [];
  scanned.value = false;
  form.repo.file = '';
  connMsg.value = why ? `${why} —— 需重新连接仓库` : '';
  scanMsg.value = '';
}

function onRepoInput() { resetConn('仓库/分支改了'); }
function onAuthInput(key, v) {
  form.repo.auth[key] = v;
  if (key === 'envRef' && v) form.repo.auth.source = 'env';
  if (key === 'secret' && v) form.repo.auth.source = 'db';
  resetConn('凭据改了');
}
function onFileChange() {
  scanned.value = false;
  scanMsg.value = form.repo.file ? '生效文件改了 —— 需重新读取组件' : '';
}

function repoPayload() {
  const a = form.repo.auth;
  const auth = { mode: a.mode || 'ssh' };
  if (a.username) auth.username = a.username;
  if (a.envRef) { auth.envRef = a.envRef; auth.source = 'env'; } else { auth.source = 'db'; }
  if (a.secret) auth.secret = a.secret;
  return {
    appId: editing.value ? form.id : undefined,
    repo: { url: form.repo.url, branch: form.repo.branch, file: form.repo.file, auth },
  };
}

async function connect() {
  if (!form.repo.url || !form.repo.branch) { toast('请先填 gitops 仓库地址与分支'); return; }
  busy.value = true;
  try {
    const d = await api.releaseRepoFiles(repoPayload());
    connected.value = true;
    repoFiles.value = d.files || [];
    skipped.value = d.skipped || [];
    connMsg.value = `已连通 ${form.repo.url}@${form.repo.branch}，读到 ${repoFiles.value.length} 个候选生效文件`;
    if (form.repo.file && !repoFiles.value.includes(form.repo.file)) form.repo.file = '';
    scanned.value = false;
  } catch (e) {
    connected.value = false;
    repoFiles.value = [];
    const reason = (e.data && e.data.reason) || e.message || '连接失败';
    connMsg.value = `连接失败：${reason}`;
    toast(connMsg.value);
  } finally {
    busy.value = false;
  }
}

async function scan() {
  if (!connected.value) { toast('还没连上仓库：先点「连接仓库」'); return; }
  if (!form.repo.file) { toast('先从仓库文件列表里选生效文件'); return; }
  // 读组件按应用 id 过滤 chartVersion 结构（防止把文件里别的应用的组件读进来）
  if (!form.id) { toast('先填「应用 id」：读组件按应用 id 过滤 chartVersion 结构'); return; }
  busy.value = true;
  try {
    const d = await api.releaseScan({ ...repoPayload(), id: form.id, file: form.repo.file });
    const comps = d.components || [];
    form.components = comps.map((c) => ({ id: c.id, versionSource: { type: 'helm', chart: c.id, constraint: '' } }));
    const hint = d.versionModeHint || 'locked';
    form.versionMode = hint;
    // 单侧判定（ADR 0008）：values 的 chartVersion 下没有 next 键 → 扫描器 nextKey 为空；
    // 本次扫描结果里没有任何组件有 next key = 单侧应用，向导把 next 两格留空并标「仅主侧」。
    const singleSide = comps.length > 0 && comps.every((c) => !c.nextKey);
    if (hint === 'independent') {
      form.componentSides = comps.map((c) => ({
        component: c.id,
        next: { key: c.nextKey, argoApp: `${form.id || c.id}-${c.id}-next` },
        main: { key: c.mainKey, argoApp: `${form.id || c.id}-${c.id}` },
      }));
      form.sides = { next: { key: '', argoApp: '' }, main: { key: '', argoApp: '' } };
    } else if (comps.length > 1) {
      const first = comps[0];
      const tpl = (k, cid) => (k && k.endsWith('.' + cid) ? k.slice(0, -cid.length) + '<component>' : k);
      const picked = pickArgoApps(form.id || 'app');
      form.sides = {
        next: singleSide
          ? { key: '', argoApp: '' }
          : { key: tpl(first.nextKey, first.id), argoApp: picked?.next || `${form.id || 'app'}-next` },
        main: { key: tpl(first.mainKey, first.id), argoApp: picked?.main || `${form.id || 'app'}` },
      };
      form.componentSides = [];
    } else if (comps.length === 1) {
      const picked = pickArgoApps(form.id || comps[0].id);
      form.sides = {
        next: singleSide
          ? { key: '', argoApp: '' }
          : { key: comps[0].nextKey, argoApp: picked?.next || `${form.id || comps[0].id}-next` },
        main: { key: comps[0].mainKey, argoApp: picked?.main || `${form.id || comps[0].id}` },
      };
      form.componentSides = [];
    }
    scanned.value = true;
    scanMsg.value = `已读取 ${comps.length} 个组件（${hint}${singleSide ? ' · 仅主侧（无 next 侧）' : ''}）`;
  } catch (e) {
    scanMsg.value = `读取组件失败：${e.message}`;
    toast(scanMsg.value);
  } finally {
    busy.value = false;
  }
}

function addComponent() {
  form.components.push({ id: '', versionSource: { type: 'helm', chart: '', constraint: '' } });
}
function removeComponent(i) {
  if (form.components.length <= 1) return;
  const cid = form.components[i].id;
  form.components.splice(i, 1);
  if (form.versionMode === 'independent') {
    form.componentSides = form.componentSides.filter((cs) => cs.component !== cid);
  }
}
function onVersionModeChange() {
  if (form.versionMode === 'independent') {
    form.componentSides = form.components.map((c) => {
      const hit = form.componentSides.find((cs) => cs.component === c.id);
      return hit || {
        component: c.id,
        next: { key: `${form.id || 'app'}.${c.id}.chartVersion.next`, argoApp: `${form.id || 'app'}-${c.id}-next` },
        main: { key: `${form.id || 'app'}.${c.id}.chartVersion.main`, argoApp: `${form.id || 'app'}-${c.id}` },
      };
    });
  }
}

const checks = computed(() => {
  const c = {};
  c.repo = form.repo.url && form.repo.branch ? 'ok' : 'bad';
  c.conn = connected.value ? 'ok' : 'bad';
  c.file = form.repo.file && repoFiles.value.includes(form.repo.file) ? 'ok' : 'bad';
  const a = form.repo.auth;
  const platformOk = a.mode === 'ssh' || a.mode === '';
  c.auth = editing.value && props.app?.hasCredential ? 'ok' : (a.secret || a.envRef || platformOk ? 'ok' : 'bad');
  c.id = /^[a-z0-9-]+$/.test(form.id) && form.id.length <= 32 && !form.id.startsWith('-') && !form.id.endsWith('-') ? 'ok' : 'bad';
  c.comps = form.components.length > 0 && form.components.every((x) => x.id) ? 'ok' : 'bad';
  // Argo CD 应用必须真实存在于列表里（列表读取成功时）；不能只判非空（手填错名运行期才 403）
  const knownArgo = argoApps.value.length ? new Set(argoApps.value.map((a) => a.name)) : null;
  const argoOKName = (n) => !!n && (!knownArgo || knownArgo.has(n));
  let argoOk = true, keysOk = true;
  if (form.versionMode === 'independent') {
    for (const comp of form.components) {
      const cs = form.componentSides.find((x) => x.component === comp.id);
      if (!cs || !argoOKName(cs.next.argoApp) || !argoOKName(cs.main.argoApp)) argoOk = false;
      if (!cs || !cs.next.key || !cs.main.key) keysOk = false;
    }
  } else {
    // 单侧（无 next 侧，ADR 0008）：next 两格全空 = 单侧，只校验 main；next 只能全空或全填，半填 bad。
    const nextEmpty = !form.sides.next.key && !form.sides.next.argoApp;
    const nextFull = !!form.sides.next.key && !!form.sides.next.argoApp;
    if (!argoOKName(form.sides.main.argoApp) || !(nextEmpty || nextFull)) argoOk = false;
    if (!form.sides.main.key || !(nextEmpty || nextFull)) keysOk = false;
    if (form.components.length > 1) {
      if (!form.sides.main.key.includes('<component>')) keysOk = false;
      if (nextFull && !form.sides.next.key.includes('<component>')) keysOk = false;
    }
  }
  c.argo = argoOk ? 'ok' : 'bad';
  c.keys = keysOk ? 'ok' : 'bad';
  c.owner = form.owner ? 'ok' : 'warn';
  return c;
});
const canSave = computed(() => Object.entries(checks.value).every(([k, v]) => k === 'owner' || v === 'ok'));
// 向导当前是否单侧（locked 且 next 两格全空）
const singleSideWizard = computed(() => form.versionMode !== 'independent' && !form.sides.next.key && !form.sides.next.argoApp);

const cfgText = computed(() => {
  const a = form.repo.auth;
  const src = a.envRef
    ? 'env'
    : (a.secret ? 'db' : (editing.value && props.app?.hasCredential ? (props.app?.repo?.auth?.source || 'db') : 'platform'));
  const authLine = `{ mode: ${a.mode || 'ssh'}, username: ${a.username ? JSON.stringify(a.username) : '""'}, source: ${src}${a.envRef ? `, envRef: ${a.envRef}` : ''} }`;
  const comps = form.components
    .map((c) => `      - { id: ${c.id || '<id>'}, chart: ${c.versionSource.chart || '<chart>'}, constraint: ${JSON.stringify(c.versionSource.constraint || '')} }`)
    .join('\n');
  const sides = form.versionMode === 'independent'
    ? `    componentSides:\n${form.componentSides.map((cs) => `      - { component: ${cs.component}, next: ${cs.next.key || '<next.key>'}, main: ${cs.main.key || '<main.key>'} }`).join('\n')}`
    : (singleSideWizard.value
      ? `    sides:\n      next: { key: '', argoApp: '' }   # 无 next 侧（单侧发布）\n      main: { key: ${form.sides.main.key || '<main.key>'}, argoApp: ${form.sides.main.argoApp || '<main-app>'} }`
      : `    sides:\n      next: { key: ${form.sides.next.key || '<next.key>'}, argoApp: ${form.sides.next.argoApp || '<next-app>'} }\n      main: { key: ${form.sides.main.key || '<main.key>'}, argoApp: ${form.sides.main.argoApp || '<main-app>'} }`);
  return `releaseApps:\n  - id: ${form.id || '<app-id>'}\n    name: ${form.name || '<name>'}\n    owner: ${form.owner || ''}\n    versionMode: ${form.versionMode}\n    gitops:\n      repoURL: ${form.repo.url || '<repoURL>'}\n      branch: ${form.repo.branch || 'master'}\n      file: ${form.repo.file || '<从仓库文件列表选>'}\n      auth: ${authLine}\n    components:\n${comps || '      []'}\n${sides}`;
});

const CHECK_LABELS = {
  repo: 'gitops 仓库', conn: '仓库可访问', file: '生效文件（来自仓库文件列表）', auth: '仓库凭据',
  id: '应用 id', comps: '组件', argo: 'Argo CD 应用', keys: '落点生效 key', owner: '归属团队',
};

async function save() {
  if (!canSave.value) { toast('落地检查未通过，不能保存'); return; }
  busy.value = true;
  saveErr.value = '';
  const payload = {
    id: form.id, name: form.name, owner: form.owner, versionMode: form.versionMode,
    repo: form.repo, components: form.components, sides: form.sides, componentSides: form.componentSides,
  };
  try {
    if (editing.value) await api.updateReleaseApp(form.id, payload);
    else await api.createReleaseApp(payload);
    toast('已保存发布应用');
    emit('saved');
    emit('close');
  } catch (e) {
    saveErr.value = e.message || '保存失败';
    toast(saveErr.value);
  } finally {
    busy.value = false;
  }
}
</script>

<template>
  <div class="card mb-4">
    <div class="sec">
      <h2>{{ editing ? `编辑发布应用 · ${form.id}` : '新建发布应用' }}</h2>
      <button class="btn ghost sm" @click="emit('close')">关闭</button>
    </div>
    <div class="steps3">
      <button v-for="(s, i) in STEPS" :key="s" type="button" class="stepd" :class="{ on: i === step, done: i < step }" @click="step = i">
        <b>{{ i < step ? '✓' : i + 1 }}</b>{{ s }}
      </button>
    </div>

    <div style="padding: 14px 16px">
      <div class="wiz">
      <div class="wmain">
      <!-- 第 1 步：基本信息 + 仓库连接 + 生效文件 -->
      <template v-if="step === 0">
        <div class="row2">
          <div class="fld">
            <label for="rw-id">应用 id *</label>
            <input id="rw-id" v-model="form.id" :readonly="editing" placeholder="serving / zhulong" />
          </div>
          <div class="fld">
            <label for="rw-name">显示名 *</label>
            <input id="rw-name" v-model="form.name" placeholder="社区主站" />
          </div>
        </div>
        <div class="row2">
          <div class="fld">
            <label for="rw-owner">归属团队</label>
            <input id="rw-owner" v-model="form.owner" placeholder="serving-team" />
          </div>
          <div class="fld">
            <label for="rw-mode">versionMode *</label>
            <select id="rw-mode" v-model="form.versionMode" @change="onVersionModeChange">
              <option value="locked">locked（一组版本锁在一张单）</option>
              <option value="independent">independent（每组件独立 key）</option>
            </select>
          </div>
        </div>
        <div class="row2">
          <div class="fld">
            <label for="rw-repo-url">gitops 仓库（repoURL） *</label>
            <input id="rw-repo-url" v-model="form.repo.url" placeholder="github.com/haobinfei/gitops" @input="onRepoInput" />
          </div>
          <div class="fld">
            <label for="rw-branch">分支 *</label>
            <input id="rw-branch" v-model="form.repo.branch" placeholder="master" @input="onRepoInput" />
          </div>
        </div>
        <div class="row2">
          <div class="fld">
            <label for="rw-auth-mode">认证方式</label>
            <select id="rw-auth-mode" v-model="form.repo.auth.mode" @change="resetConn('凭据改了')">
              <option value="ssh">SSH 私钥（deploy key，默认）</option>
              <option value="token">HTTPS Token</option>
              <option value="basic">HTTPS 用户名 + 密码</option>
            </select>
          </div>
          <div class="fld">
            <label for="rw-auth-user">用户名（token/basic）</label>
            <input id="rw-auth-user" v-model="form.repo.auth.username" @input="onAuthInput('username', $event.target.value)" />
          </div>
        </div>
        <div class="fld">
          <label for="rw-auth-secret">{{ editing ? '凭据明文（可选，留空 = 不改）' : '凭据明文（可选，留空 = 用平台固定 SSH key）' }}</label>
          <input id="rw-auth-secret" type="password" :value="form.repo.auth.secret" autocomplete="new-password"
                 placeholder="留空用平台固定 key；填了保存时加密入库、不回显" @input="onAuthInput('secret', $event.target.value)" />
          <div class="tiny">默认用平台固定 SSH key（ops-hub-secret 的 RELEASE_GITOPS_SSH_KEY，一套 key 所有发布应用共用）；要专用 key 就粘一次明文，保存时加密进 release_app_credentials。</div>
        </div>
        <div style="display: flex; gap: 10px; align-items: center; flex-wrap: wrap; margin-top: 4px">
          <button class="btn sm" :disabled="busy" @click="connect">连接仓库</button>
          <span class="tiny">{{ connMsg }}</span>
        </div>
        <div v-if="connected" class="row2" style="margin-top: 10px">
          <div class="fld">
            <label for="rw-file">生效文件（来自仓库文件列表） *</label>
            <select id="rw-file" v-model="form.repo.file" @change="onFileChange">
              <option value="">— 选择仓库里的 values 文件 —</option>
              <option v-for="f in repoFiles" :key="f" :value="f">{{ f }}</option>
            </select>
          </div>
          <div class="fld">
            <label>下一步</label>
            <div style="display: flex; gap: 8px; align-items: center">
              <button class="btn ghost sm" :disabled="busy || !form.repo.file || !form.id" @click="scan">从仓库读取组件</button>
              <span v-if="!form.id" class="tiny">先填「应用 id」（按它过滤 chartVersion 结构）</span>
              <span v-else class="tiny">{{ scanMsg }}</span>
            </div>
          </div>
        </div>
        <div v-if="skipped.length" class="tiny" style="margin-top: 6px">
          跳过 {{ skipped.length }} 个文件：{{ skipped.slice(0, 3).map((s) => `${s.path}（${s.reason}）`).join('、') }}
        </div>
      </template>

      <!-- 第 2 步：组件 -->
      <template v-else-if="step === 1">
        <div v-if="!form.components.length" class="tiny">还没有组件：回第 1 步连接仓库 → 选生效文件 → 从仓库读取组件。</div>
        <div v-for="(c, i) in form.components" :key="i" class="row2" style="margin-bottom: 6px">
          <div class="fld"><label :for="`rw-comp-id-${i}`">组件 id *</label>
            <input :id="`rw-comp-id-${i}`" v-model="c.id" placeholder="api / serving" /></div>
          <div class="fld"><label :for="`rw-comp-type-${i}`">版本源类型</label>
            <select :id="`rw-comp-type-${i}`" v-model="c.versionSource.type">
              <option value="helm">helm（Nexus chart）</option>
              <option value="image">image（镜像 tag）</option>
            </select></div>
          <div class="fld"><label :for="`rw-comp-chart-${i}`">{{ srcLabel(c) }}</label>
            <input :id="`rw-comp-chart-${i}`" v-model="c.versionSource.chart" :placeholder="srcPlaceholder(c)" /></div>
          <div class="fld"><label :for="`rw-comp-cons-${i}`">semver 约束</label>
            <input :id="`rw-comp-cons-${i}`" v-model="c.versionSource.constraint" placeholder=">=0.7.0" /></div>
          <div class="fld" style="flex: 0 0 auto">
            <label>&nbsp;</label>
            <button class="btn ghost sm" style="height: 32px; padding: 0 14px" :disabled="form.components.length <= 1" @click="removeComponent(i)">移除</button>
          </div>
        </div>
        <button class="btn ghost sm" @click="addComponent">＋ 添加组件</button>
        <div class="tiny" style="margin-top: 8px; line-height: 1.6">
          版本源地址填第三列（标签随类型变）：helm 填 Nexus chart 名（匿名读，仓库地址走平台 env RELEASE_HELM_REPO_URL）；
          image 填 &lt;registry&gt;/&lt;namespace&gt;/&lt;name&gt;（Docker Registry v2 tags/list，私有仓 token 走 RELEASE_REGISTRY_TOKEN）。
          发现器每 5m 扫一次，或到「可用版本」页点「立即检查」。
        </div>
      </template>

      <!-- 第 3 步：两侧落点 -->
      <template v-else-if="step === 2">
        <div v-if="argoAppsErr" class="tiny" style="margin-bottom: 6px">
          Argo CD 应用列表读取失败（{{ argoAppsErr }}），暂可手填。
          <button class="btn ghost sm" @click="loadArgoApps">重试</button>
        </div>
        <template v-if="form.versionMode === 'independent'">
          <div v-for="(cs, i) in form.componentSides" :key="cs.component" class="card" style="padding: 10px 12px; margin-bottom: 8px">
            <div class="tiny"><b>组件 {{ cs.component }}</b></div>
            <div class="row2">
              <div class="fld"><label :for="`rw-ind-nkey-${i}`">next key</label>
                <input :id="`rw-ind-nkey-${i}`" v-model="cs.next.key" /></div>
              <div class="fld"><label :for="`rw-ind-napp-${i}`">next Argo CD 应用</label>
                <select v-if="argoApps.length" :id="`rw-ind-napp-${i}`" v-model="cs.next.argoApp">
                  <option value="" disabled>从 Argo CD 选择</option>
                  <option v-for="n in argoNames(cs.next.argoApp)" :key="n" :value="n">{{ argoLabel(n) }}</option>
                </select>
                <input v-else :id="`rw-ind-napp-${i}`" v-model="cs.next.argoApp" /></div>
            </div>
            <div class="row2">
              <div class="fld"><label :for="`rw-ind-mkey-${i}`">main key</label>
                <input :id="`rw-ind-mkey-${i}`" v-model="cs.main.key" /></div>
              <div class="fld"><label :for="`rw-ind-mapp-${i}`">main Argo CD 应用</label>
                <select v-if="argoApps.length" :id="`rw-ind-mapp-${i}`" v-model="cs.main.argoApp">
                  <option value="" disabled>从 Argo CD 选择</option>
                  <option v-for="n in argoNames(cs.main.argoApp)" :key="n" :value="n">{{ argoLabel(n) }}</option>
                </select>
                <input v-else :id="`rw-ind-mapp-${i}`" v-model="cs.main.argoApp" /></div>
            </div>
          </div>
        </template>
        <template v-else>
          <div v-if="singleSideWizard" class="tiny" style="margin-bottom: 8px">
            <span class="pill idle">仅主侧（无小流量侧）</span>
            生效文件里没有 <code class="mono">chartVersion.next</code> 键 → 扫描器把 next 侧留空：单侧发布不经过小流量侧/观察窗/放行，start 后一次 commit 只写 main key + 一次 sync 主侧。
          </div>
          <div class="row2">
            <div class="fld"><label for="rw-next-key">小流量侧（next）key{{ singleSideWizard ? '（单侧留空）' : ' *' }}</label>
              <input id="rw-next-key" v-model="form.sides.next.key" :disabled="singleSideWizard" placeholder="serving.chartVersion.next" /></div>
            <div class="fld"><label for="rw-next-app">next Argo CD 应用{{ singleSideWizard ? '（单侧留空）' : ' *' }}</label>
              <select v-if="argoApps.length" id="rw-next-app" v-model="form.sides.next.argoApp" :disabled="singleSideWizard">
                <option value="" disabled>从 Argo CD 选择 next 侧 Application</option>
                <option v-for="n in argoNames(form.sides.next.argoApp)" :key="n" :value="n">{{ argoLabel(n) }}</option>
              </select>
              <input v-else id="rw-next-app" v-model="form.sides.next.argoApp" :disabled="singleSideWizard" placeholder="test-serving-next" /></div>
          </div>
          <div class="row2">
            <div class="fld"><label for="rw-main-key">主侧（main）key *</label>
              <input id="rw-main-key" v-model="form.sides.main.key" placeholder="serving.chartVersion.main" /></div>
            <div class="fld"><label for="rw-main-app">main Argo CD 应用 *</label>
              <select v-if="argoApps.length" id="rw-main-app" v-model="form.sides.main.argoApp">
                <option value="" disabled>从 Argo CD 选择主侧 Application</option>
                <option v-for="n in argoNames(form.sides.main.argoApp)" :key="n" :value="n">{{ argoLabel(n) }}</option>
              </select>
              <input v-else id="rw-main-app" v-model="form.sides.main.argoApp" placeholder="test-serving" /></div>
          </div>
          <div v-if="form.components.length > 1" class="tiny">
            多组件 locked：key 用 &lt;component&gt; 占位符模板（如 zhulong.chartVersion.next.&lt;component&gt;），执行器按组件展开。
          </div>
        </template>
      </template>

      <!-- 第 4 步：落地检查 -->
      <template v-else>
        <div class="tiny" style="margin-top: 2px">
          右侧「落地检查」9 项全部通过（除归属团队为 warn 外）才能保存；点「保存」后写入 release_apps。
        </div>
        <div class="tiny" style="margin-top: 10px">
          保存只写 <code class="mono">release_apps</code>（同事务写凭据密文）；不改 gitops、不改 Argo CD。
          凭据明文只在保存请求里提交一次，编辑时留空 = 不改。
        </div>
        <div v-if="saveErr" class="tiny" style="margin-top: 8px; color: var(--danger)">{{ saveErr }}</div>
      </template>

      <div style="display: flex; gap: 8px; justify-content: flex-end; margin-top: 14px">
        <button v-if="step > 0" class="btn ghost sm" @click="step--">上一步</button>
        <button v-if="step < 3" class="btn sm" @click="step++">下一步</button>
        <button v-if="step === 3" class="btn sm" :disabled="busy || !canSave" @click="save">保存</button>
      </div>
      </div><!-- /wmain -->

      <div class="wside">
        <div class="card">
          <div class="sec"><h2>落地检查</h2><span class="tiny">保存前自动核对</span></div>
          <div style="padding: 4px 14px 12px">
            <div v-for="(label, key) in CHECK_LABELS" :key="key" class="tiny" style="padding: 3px 0" :data-check="key">
              <span class="pill" :class="checks[key] === 'ok' ? 'ok' : checks[key] === 'warn' ? 'warn' : 'bad'">{{ checks[key] }}</span>
              {{ label }}
            </div>
          </div>
        </div>
        <div class="card" style="margin-top: 12px">
          <div class="sec"><h2>releaseApps 配置</h2><span class="tiny">保存后生成（只读预览）</span></div>
          <div style="padding: 10px 14px 12px"><pre class="cfg">{{ cfgText }}</pre></div>
        </div>
        <div class="tiny" style="margin-top: 8px">
          保存只写 <code class="mono">release_apps</code>（带明文时同事务写凭据密文）；不改 gitops、不改 Argo CD。
          凭据留空默认用平台固定 SSH key；保存不改 gitops。
        </div>
      </div>
      </div><!-- /wiz -->
    </div>
  </div>
</template>

<style scoped>
.wiz { display: flex; gap: 14px; align-items: flex-start; }
.wiz .wmain { flex: 1; min-width: 0; }
.wiz .wside { width: 300px; flex: 0 0 300px; }
.cfg { font: 10.5px/1.55 var(--mono); background: var(--surface-2); border-radius: var(--r-sm); padding: 8px 10px; white-space: pre; max-height: 320px; overflow: auto; margin: 0; }

/* 步骤条（对齐原型 .steps3 / .stepd）：当前步高亮、已走过打 ✓、可点击跳步 */
.steps3 { display: flex; gap: 6px; margin: 0 16px 12px; flex-wrap: wrap; }
.stepd { display: flex; align-items: center; gap: 8px; padding: 6px 10px; border: 1px solid var(--border); border-radius: var(--r-md);
  font-size: 12px; color: var(--text-2); background: var(--surface); cursor: pointer; font-family: inherit; }
.stepd.on { border-color: var(--brand); color: var(--brand); background: var(--brand-soft); font-weight: 600; }
.stepd.done { border-color: var(--ok-border, var(--border)); color: var(--ok); }
.stepd b { width: 18px; height: 18px; border-radius: 50%; display: grid; place-items: center;
  font: 600 10px var(--mono); background: var(--surface-2); border: 1px solid var(--border); }
.stepd.on b { background: var(--brand); border-color: var(--brand); color: var(--surface); }
</style>
