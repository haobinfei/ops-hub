<script setup>
// 基础设施域：云账号、资源拓扑、运行记录。
//
// 三页对应三件事：凭谁去做（账号）、有什么（拓扑）、发生了什么（运行）。
// 工作区（workspace）不是用户概念 —— 它是 state 边界，属于内部实现，不在界面上出现。
// 这个域没有示例数据：一条假的资源会让人以为它真的被纳管了。
import { computed, onMounted, reactive, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import IacTopo from '../components/IacTopo.vue';
import IacNodeDetail from '../components/IacNodeDetail.vue';
import IacRuns from '../components/IacRuns.vue';
import StateBlock from '../components/StateBlock.vue';
import { byKey } from '../domains';
import { ds } from '../lib/datasource';
import { can, toast } from '../lib/store';
import { useEsc } from '../lib/useEsc';

const route = useRoute();
const domain = byKey('iac');
const pages = domain.pages;
// 页面底部会显示它：排查"我看到的到底是哪一版"时，这比截图可靠。
const BUILD_ID = typeof __BUILD_ID__ !== 'undefined' ? __BUILD_ID__ : 'dev';
const page = computed(() => pages.find((p) => p.k === (route.params.page || 'resources')) || pages[0]);
const runId = computed(() => route.params.id || '');

const workspaces = ref([]);
const accounts = ref([]);
const loading = ref(false);
const err = ref('');

const acForm = reactive({
  provider: 'aliyun', name: '', account_id: '', default_region: '',
  cred_mode: 'oidc', role_arn: '', secret_ref: '', max_parallel: 2,
});
const acOpen = ref(false);
const busy = ref(false);
const runsRef = ref(null);

async function loadWorkspaces() {
  const d = await ds.iacWorkspaces();
  workspaces.value = d.workspaces;
}

async function loadAccounts() {
  accounts.value = await ds.iacAccounts();
}

async function refresh() {
  // 运行记录页自己管刷新：详情在轮询，列表由子组件重新拉
  if (page.value.k === 'runs') { runsRef.value?.refresh(); return; }
  loading.value = true;
  err.value = '';
  try {
    if (page.value.k === 'accounts') {
      await loadAccounts();
      await loadCatalog();
    } else if (page.value.k === 'resources') {
      await loadAccounts();
      if (!topoAcct.value && accounts.value.length) topoAcct.value = accounts.value[0].id;
      await loadTopo();
    } else {
      await loadWorkspaces();
    }
  } catch (e) {
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}

onMounted(async () => {
  // 运行记录页的工作区下拉要这份清单；账号页与拓扑页自己刷新
  await Promise.all([loadWorkspaces().catch(() => {}), loadAccounts().catch(() => {})]);
  await refresh();
});
watch(() => route.fullPath, refresh);

/* ---------- 动作 ---------- */

async function submitAccount() {
  busy.value = true;
  try {
    await ds.iacCreateAccount({ ...acForm, max_parallel: Number(acForm.max_parallel) || 2 });
    toast('云账号已登记');
    acOpen.value = false;
    acForm.name = '';
    await loadAccounts();
  } catch (e) {
    toast(e.message || '创建失败', 'bad');
  } finally {
    busy.value = false;
  }
}

/* ---------- 展示 ---------- */

function when(ts) {
  if (!ts) return '—';
  const d = new Date(ts);
  return `${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')} ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
}

// 清单同步范围：每个账号勾选要扫哪些资源类型
const catalog = ref([]);
const typesOpen = ref(false);
const typesAcct = ref(null);
const typesSel = ref([]);
const syncing = ref('');
async function loadCatalog() {
  try { const d = await ds.iacInventoryCatalog(); catalog.value = d.types || []; } catch { catalog.value = []; }
}
function openTypes(a) {
  typesAcct.value = a;
  typesSel.value = [...(a.inventory_types || [])];
  typesOpen.value = true;
}
function toggleType(k) {
  const i = typesSel.value.indexOf(k);
  if (i >= 0) typesSel.value.splice(i, 1); else typesSel.value.push(k);
}
async function saveTypes() {
  try {
    await ds.iacPatchAccount(typesAcct.value.id, { inventory_types: typesSel.value });
    toast('同步范围已更新');
    typesOpen.value = false;
    await loadAccounts();
  } catch (e) { toast(e.message || '更新失败', 'bad'); }
}
async function syncInventory(a) {
  syncing.value = a.id;
  try {
    const r = await ds.iacInventorySync({ account_id: a.id });
    const parts = Object.entries(r.items || {}).map(([k, v]) => `${k} ${v}`).join(' · ');
    const denied = (r.errors || []).filter((e) => e.denied);
    toast(`已采集 ${r.total} 条：${parts || '无'}` + (denied.length ? `（${denied.length} 类权限不足）` : ''));
  } catch (e) { toast(e.message || '同步失败', 'bad'); }
  finally { syncing.value = ''; }
}

// 资源与拓扑：四象限（正常/漂移/丢失/未纳管）
const topo = ref({ nodes: [], edges: [], summary: {} });
const topoAcct = ref('');
const topoLoading = ref(false);
const topoErr = ref('');
async function loadTopo() {
  // 发版期间打开的页面会拿着旧主包，却加载到新 chunk：会报 xxx is not a function。
  // 这里做一次硬兜底——重新加载能拿到与新 chunk 配套的主包。
  if (typeof ds.iacTopology !== 'function') { window.location.reload(); return; }
  if (!topoAcct.value) { topo.value = { nodes: [], edges: [], summary: {} }; return; }
  topoLoading.value = true;
  topoErr.value = '';
  try {
    topo.value = await ds.iacTopology(topoAcct.value);
  } catch (e) {
    topoErr.value = e.message || '加载拓扑失败';
    topo.value = { nodes: [], edges: [], summary: {} };
  } finally {
    topoLoading.value = false;
  }
}

function setAcct(id) {
  topoAcct.value = id;
  loadTopo();
}

// 点卡片 → 右侧详情；修复从详情里发起（避免误点即改生产）
const selected = ref(null);
const repairing = ref('');
function selectNode(n) { selected.value = n; }

// 手动检测：不受「距上次检测」窗口限制，点完 1~2 分钟就能看到结果
// 扫描仓库：把新出现的 Terraform 根模块登记成工作区（名字由规则推导）
async function discoverNow() {
  if (!topoAcct.value) { toast('先选云账号', 'bad'); return; }
  try {
    const r = await ds.iacDiscover({ account_id: topoAcct.value });
    if (r.created && r.created.length) {
      toast(`发现 ${r.created.length} 个新目录：` + r.created.map((c) => c.path).join('、'));
    } else {
      toast(`已扫描 ${r.repos} 个仓库，没有新目录`);
    }
    if (r.problems && r.problems.length) toast(r.problems[0], 'bad');
    await loadTopo();
  } catch (e) { toast(e.message || '扫描失败', 'bad'); }
}
async function checkNow() {
  if (!topoAcct.value) return;
  try {
    const r = await ds.iacDriftCheck({ account_id: topoAcct.value });
    toast(r.enqueued ? `已提交 ${r.enqueued} 个目录的检测，约 1 分钟后刷新查看` : '没有可检测的目录（需已成功部署过）');
  } catch (e) { toast(e.message || '提交失败', 'bad'); }
}

// 在拓扑上按节点修复：地址来自 state 地址，工作区来自节点自身。
// 两者都必须是服务端校验过的（地址要在 open 漂移项里），前端只负责传。
async function repairNode(n) {
  if (!n.workspace_id || !n.address) {
    toast('该资源没有对应的 IaC 地址，无法修复', 'bad');
    return;
  }
  if (!confirm(`把 ${n.address} 恢复到代码描述的状态？\n\n只会改这一个资源，不会部署其它改动。`)) return;
  repairing.value = n.id;
  try {
    await ds.iacRepair({ workspace_id: n.workspace_id, addresses: [n.address], reason: '修复漂移：' + n.address });
    toast('已提交修复，结果见运行记录');
    await loadTopo();
  } catch (e) {
    toast(e.message || '修复失败', 'bad');
  } finally { repairing.value = ''; }
}

async function repairSelected(n) {
  await repairNode(n);
  selected.value = null;
}

// 两个弹窗统一 Esc 关闭（节点详情由 IacNodeDetail 自己接管，抽屉由 UiDrawer 内置）
useEsc(() => !!typesOpen.value, () => { typesOpen.value = false; });
useEsc(() => !!acOpen.value, () => { acOpen.value = false; });
</script>

<template>
  <div class="page">
    <PageHead title="基础设施" :sub="'资源现状与变更记录 · 构建 ' + BUILD_ID">
      <button class="btn ghost" @click="refresh">刷新</button>
      <button v-if="page.k === 'accounts'" class="btn" :class="{ 'is-off': !can('iac:admin') }" @click="can('iac:admin') ? (acOpen = true) : toast('缺少能力 iac:admin')">登记云账号</button>
    </PageHead>

    <SubNav site="iac" :pages="pages" :current="page.k" />

    <!-- 运行记录：整个页（列表 + 详情 + 轮询）在子组件里 -->
    <IacRuns
      v-if="page.k === 'runs'"
      ref="runsRef"
      :workspaces="workspaces" :run-id="runId"
    />

    <!-- 资源与拓扑 -->
    <template v-else-if="page.k === 'resources'">
      <div v-if="err" class="card">
        <StateBlock kind="error" title="资源初始化失败" :desc="err">
          <button class="btn ghost sm" @click="refresh">重试</button>
        </StateBlock>
      </div>

      <div v-else-if="topoErr" class="card">
        <StateBlock kind="error" title="拓扑加载失败" :desc="topoErr">
          <button class="btn ghost sm" @click="loadTopo">重试</button>
        </StateBlock>
      </div>

      <IacTopo
        v-else
        :account="topoAcct" :accounts="accounts" :nodes="topo.nodes" :edges="topo.edges"
        :summary="topo.summary" :repairing="repairing" :loading="topoLoading"
        @update:account="setAcct" @select="selectNode"
        @discover="discoverNow" @check="checkNow" @refresh="loadTopo"
      />

      <IacNodeDetail
        v-if="selected" :node="selected" :nodes="topo.nodes" :repairing="repairing"
        @close="selected = null" @repair="repairSelected"
      />
    </template>

    <!-- 云账号 -->
    <template v-else-if="page.k === 'accounts'">
      <div v-if="err" class="card">
        <StateBlock kind="error" title="云账号加载失败" :desc="err">
          <button class="btn ghost sm" @click="refresh">重试</button>
        </StateBlock>
      </div>

      <div v-else class="card">
        <table>
          <thead>
            <tr>
              <th>账号</th>
              <th style="width:80px">云</th>
              <th style="width:150px">云侧账号</th>
              <th style="width:110px">区域</th>
              <th style="width:110px">凭据</th>
              <th style="width:130px">最近同步</th>
              <th style="width:150px">同步范围</th>
              <th style="width:150px">清单</th>
              <th style="width:80px">工作区</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="a in accounts" :key="a.id">
              <td><div class="cell-main mono">{{ a.name }}</div></td>
              <td class="dim">{{ a.provider }}</td>
              <td class="mono tiny dim">{{ a.account_id || '—' }}</td>
              <td class="mono tiny dim">{{ a.default_region || '—' }}</td>
              <td>
                <span class="pill" :class="a.cred_mode === 'oidc' ? 'ok' : 'warn'">
                  {{ a.cred_mode === 'oidc' ? 'OIDC 联邦' : '静态密钥' }}
                </span>
              </td>
              <td class="mono tiny dim">{{ a.inventory_synced_at ? when(a.inventory_synced_at) : '从未同步' }}</td>
              <td>
                <span class="tiny dim typeslink" @click="openTypes(a)">
                  {{ (a.inventory_types && a.inventory_types.length) ? a.inventory_types.join('、') : '默认（网络 + 计算）' }}
                </span>
              </td>
              <td>
                <button class="btn ghost sm" :disabled="syncing === a.id" @click="syncInventory(a)">
                  {{ syncing === a.id ? '采集中…' : '立即同步' }}
                </button>
              </td>
              <td class="mono dim">{{ a.workspaces }}</td>
            </tr>
            <tr v-if="loading">
              <td colspan="9"><StateBlock kind="loading" :rows="4" /></td>
            </tr>
            <tr v-else-if="!accounts.length">
              <td colspan="9">
                <StateBlock
                  kind="empty" title="还没有云账号"
                  desc="建议用 OIDC 联邦，平台上不落长期密钥。"
                />
              </td>
            </tr>
          </tbody>
        </table>
      </div>
      <p class="tiny mt-10">
        静态密钥是过渡态：它意味着有人把长期 AK 放进了 Secret。界面上必须标出来，让技术债可见。
      </p>
    </template>

    <!-- 同步范围 -->
    <div v-if="typesOpen" class="modal-bg" @click.self="typesOpen = false">
      <div class="modal typesmodal">
        <h3>同步哪些云资源</h3>
        <p class="tiny dim typetip">
          没勾的类型不参与「未纳管」判定 —— 否则拓扑上会全是噪音。
        </p>
        <div class="typelist">
          <label v-for="t in catalog" :key="t.key" class="typeitem">
            <input type="checkbox" :checked="typesSel.includes(t.key)" @change="toggleType(t.key)" />
            <span>{{ t.label }}</span>
            <span class="tiny dim">{{ t.category }} · {{ t.api }}</span>
          </label>
        </div>
        <div class="modalacts">
          <button class="btn ghost sm" @click="typesOpen = false">取消</button>
          <button class="btn sm" @click="saveTypes">保存</button>
        </div>
      </div>
    </div>

    <!-- 登记云账号 -->
    <div v-if="acOpen" class="modal-bg" @click.self="acOpen = false">
      <div class="modal mid">
        <h3>登记云账号</h3>
        <div class="mb">
          <div class="row2">
            <div class="fld">
              <label>云厂商</label>
              <select v-model="acForm.provider">
                <option value="aliyun">阿里云</option>
                <option value="tencent">腾讯云</option>
                <option value="aws">AWS</option>
              </select>
            </div>
            <div class="fld">
              <label>账号名<span class="req"> *</span></label>
              <input v-model="acForm.name" placeholder="aliyun-prod" />
            </div>
          </div>
          <div class="row2">
            <div class="fld">
              <label>云侧账号 ID</label>
              <input v-model="acForm.account_id" placeholder="123456789" />
            </div>
            <div class="fld">
              <label>默认区域</label>
              <input v-model="acForm.default_region" placeholder="cn-hangzhou" />
            </div>
          </div>
          <div class="fld">
            <label>凭据方式</label>
            <select v-model="acForm.cred_mode">
              <option value="oidc">OIDC 联邦（推荐）</option>
              <option value="static">静态密钥（过渡）</option>
            </select>
          </div>
          <div v-if="acForm.cred_mode === 'oidc'" class="fld">
            <label>角色 ARN<span class="req"> *</span></label>
            <input v-model="acForm.role_arn" placeholder="acs:ram::123456789:role/opshub-tfrun" />
          </div>
          <div v-else class="fld">
            <label>Secret 名<span class="req"> *</span></label>
            <input v-model="acForm.secret_ref" placeholder="opshub-tf-static-aliyun" />
          </div>
          <div class="fld narrow">
            <label>并发上限</label>
            <input v-model="acForm.max_parallel" type="number" min="1" max="8" />
          </div>
          <p class="tiny acnote">
            平台上不存 AccessKey。OIDC 模式下只有角色 ARN，runner 用 SA token 换 1 小时临时凭证。
          </p>
        </div>
        <div class="mf">
          <button class="btn ghost" @click="acOpen = false">取消</button>
          <button class="btn" :disabled="busy" @click="submitAccount">登记</button>
        </div>
      </div>
    </div>
  </div>
</template>

<style scoped>
.typeslink { cursor: pointer; }
.typesmodal { width: 460px; }
.typetip { margin-top: -6px; }
.typelist { display: flex; flex-direction: column; gap: 6px; margin: 10px 0; }
.typeitem { display: flex; gap: 8px; align-items: center; }
.modalacts { display: flex; gap: 8px; justify-content: flex-end; }
.fld.narrow { width: 130px; }
.acnote { line-height: 1.7; }
</style>
