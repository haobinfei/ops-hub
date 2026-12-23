<script setup>
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import StateBlock from '../components/StateBlock.vue';
import UiDrawer from '../components/UiDrawer.vue';
import TodoPanel from '../components/TodoPanel.vue';
import { PAGES } from '../data/mock';
import { api } from '../lib/api';
import { can, toast } from '../lib/store';
import { useEsc } from '../lib/useEsc';

const route = useRoute();
const pages = PAGES.asset;
const page = computed(() => pages.find((p) => p.k === (route.params.page || pages[0].k)) || pages[0]);

const loading = ref(true);
const err = ref('');

const middleware = ref([]);
const nodes = ref([]);
const deps = ref([]);
const depsNote = ref('');
const owners = ref([]);      // 可选负责人（平台用户）
const idcs = ref([]);        // 机房字典
// 安装时指定的机房：下拉选已有，或选「其它」手填。
// 原来用 <input list=...>（datalist），浏览器把它渲染成贴着输入框的小浮层，
// 看起来像弹窗而不是一个正常的全宽下拉；换成 select 才符合这里的操作预期。
// 机房选择在「安装 agent」和「编辑服务器」两处都要用，逻辑抽成一对纯函数，
// 避免两处各写一遍、慢慢长得不一样（这正是上一版的毛病）。
// splitIdc：已有机房 → 选中它；不在字典里 → 切到「其它」并预填；
// joinIdc：把选择结果还原成要提交的字符串。
function splitIdc(v) {
  const s = (v || '').trim();
  if (!s) return { sel: '', custom: '' };
  const known = idcs.value.some((i) => i.name === s);
  return known ? { sel: s, custom: '' } : { sel: '__manual__', custom: s };
}
function joinIdc(sel, custom) {
  return sel === '__manual__' ? (custom || '').trim() : sel;
}

const idcPick = ref('');     // '' 不指定 | 机房名 | __manual__
const idcCustom = ref('');
const installIdc = computed(() =>
  idcPick.value === '__manual__' ? idcCustom.value.trim() : idcPick.value,
);

// 按子页懒加载：切到哪页查哪页，服务台账的团队筛选不影响另两页
async function load() {
  loading.value = true;
  err.value = '';
  try {
    if (page.value.k === 'middleware') {
      const d = await api.listMiddleware();
      middleware.value = d.middleware || [];
    } else if (page.value.k === 'deps') {
      const d = await api.listDependencies();
      deps.value = d.dependencies || [];
      depsNote.value = d.note || '';
    } else if (page.value.k === 'nodes') {
      const d = await api.listNodes();
      nodes.value = d.nodes || [];
      // 负责人下拉用；没权限就留空（表单会退化成只读提示）
      try {
        const u = await api.listOwners();
        owners.value = u.users || [];
      } catch {
        owners.value = [];
      }
      try {
        const i = await api.listIdcs();
        idcs.value = i.idcs || [];
      } catch {
        idcs.value = [];
      }
    }
  } catch (e) {
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}


watch(() => page.value.k, load);

// ---------- 服务器登记 ----------
const serverForm = ref(null); // null=关闭；否则 {hostname, ip, role, team, owner, idc, note}

function openServer(n) {
  const p = splitIdc(n.idc);
  serverForm.value = {
    hostname: n.name, ip: n.ip || '', role: n.role || '',
    team: n.team || '', owner: n.owner || '', note: n.note || '',
    idcSel: p.sel, idcCustom: p.custom,
  };
}

async function saveServer() {
  const f = serverForm.value;
  if (!f || !f.hostname) return;
  try {
    await api.upsertServer(f.hostname, {
      ip: f.ip, role: f.role, team: f.team, owner: f.owner, note: f.note,
      idc: joinIdc(f.idcSel, f.idcCustom),
    });
    serverForm.value = null;
    await load();
    toast('已保存');
  } catch (e) {
    toast(e.message || '保存失败', 'bad');
  }
}

async function removeServer(n) {
  if (!confirm(`从台账里删除「${n.name}」？\n只删登记信息，不影响集群里的机器。`)) return;
  try {
    await api.deleteServer(n.name);
    await load();
    toast('已删除登记');
  } catch (e) {
    toast(e.message || '删除失败', 'bad');
  }
}

// ---------- 机房管理 ----------
const idcPanel = ref(false);
const idcForm = ref({ name: '', location: '', note: '' });

function openIdcPanel() {
  idcForm.value = { name: '', location: '', note: '' };
  idcPanel.value = true;
}

function editIdc(i) {
  idcForm.value = { name: i.name, location: i.location || '', note: i.note || '' };
}

async function saveIdc() {
  const f = idcForm.value;
  if (!f.name.trim()) {
    toast('机房名必填', 'bad');
    return;
  }
  try {
    await api.upsertIdc(f.name.trim(), { location: f.location, note: f.note });
    idcForm.value = { name: '', location: '', note: '' };
    const d = await api.listIdcs();
    idcs.value = d.idcs || [];
    toast('已保存');
  } catch (e) {
    toast(e.message || '保存失败', 'bad');
  }
}

async function removeIdc(i) {
  if (!confirm(`删除机房「${i.name}」？`)) return;
  try {
    await api.deleteIdc(i.name);
    const d = await api.listIdcs();
    idcs.value = d.idcs || [];
    toast('已删除');
  } catch (e) {
    // 后端会拒绝「还有服务器在用」的删除，把原因原样带出来
    toast(e.message || '删除失败', 'bad');
  }
}

// ---------- agent 安装命令 ----------
const installCmd = ref(null);
const pickedServer = ref('');   // 当前选中的平台地址（可改）

async function showInstall() {
  try {
    const d = await api.agentInstallCommand();
    installCmd.value = d;
    pickedServer.value = d.external || '';
    const p = splitIdc('');
    idcPick.value = p.sel;
    idcCustom.value = p.custom;
  } catch (e) {
    toast(e.message || '获取安装命令失败', 'bad');
  }
}

// 命令随地址实时拼 —— 用户切内网/改地址不用重新请求
const installText = computed(() => {
  const c = installCmd.value;
  const server = (pickedServer.value || '').trim().replace(/\/+$/, '');
  if (!c || !c.token || !server) return '';
  // 机房在安装时就带上，省得装完逐台补
  const idc = installIdc.value.trim();
  const idcArg = idc ? ` --idc ${JSON.stringify(idc)}` : '';
  return `curl -fsSL ${server}/agent/install.sh | sudo bash -s -- --server ${server} --token ${c.token}${idcArg}`;
});

async function copyCmd() {
  const text = installText.value;
  if (!text) return;
  try {
    await navigator.clipboard.writeText(text);
    toast('已复制');
  } catch {
    toast('复制失败，请手动选中复制', 'bad');
  }
}

// 服务器状态：不在集群 / 未就绪 / Ready
// 台账里存 email（唯一），表格显示姓名；映射不到就直接显示原值
function ownerName(email) {
  if (!email) return '';
  const u = owners.value.find((x) => x.email === email);
  return u ? u.name : email;
}

// 心跳在线即为存活 —— 能上报就说明机器活着。
// 没装 agent 的机器只能靠人工登记（台账条目），标成「未安装」。
function serverState(n) {
  if (!n.agent) return { cls: 'idle', label: '未安装' };
  return n.agent_online ? { cls: 'ok', label: '在线' } : { cls: 'bad', label: '离线' };
}

// 字节数统一成 GB
const gb = (b) => (b ? (b / 1024 / 1024 / 1024).toFixed(1) + ' GB' : '—');
const KIND_LABELS = { postgresql: 'PostgreSQL', mysql: 'MySQL', redis: 'Redis' };
const kindLabel = (k) => KIND_LABELS[k] || k;
// 内存占用百分比
function memPct(n) {
  if (!n.mem_bytes || !n.mem_used) return 0;
  return Math.round((n.mem_used / n.mem_bytes) * 100);
}

onMounted(load);
// 机房 / 安装命令两个面板仍是弹窗（只读信息与管理列表），Esc 统一关
useEsc(() => !!idcPanel.value, () => { idcPanel.value = false; });
useEsc(() => !!installCmd.value, () => { installCmd.value = null; });

</script>

<template>
  <div class="page">
    <PageHead title="资产" sub="基础设施：中间件实例、服务器、机房">
      <template v-if="page.k === 'nodes'">
        <button v-if="can('asset:write')" class="btn ghost" @click="openIdcPanel">机房</button>
        <button v-if="can('asset:write')" class="btn ghost" @click="showInstall">安装 agent</button>
      </template>
    </PageHead>

    <SubNav site="asset" :pages="pages" :current="page.k" />

    <template v-if="page.done">
    <!-- 三态：两个子页共用，失败优先 -->
    <div v-if="err" class="card">
      <StateBlock kind="error" title="资产加载失败" :desc="err">
        <button class="btn ghost sm" @click="load">重试</button>
      </StateBlock>
    </div>
    <div v-else-if="loading" class="card"><StateBlock kind="loading" variant="table" :rows="5" /></div>

    <!-- 中间件 -->
    <!-- 应用依赖：合并证据门的可见化 -->
    <template v-else-if="page.k === 'deps'">
      <div v-if="err" class="card">
        <StateBlock kind="error" title="依赖关系加载失败" :desc="err">
          <button class="btn ghost sm" @click="load">重试</button>
        </StateBlock>
      </div>
      <div v-else-if="loading" class="card"><StateBlock kind="loading" variant="table" :rows="5" /></div>
      <div v-else-if="!deps.length" class="card">
        <StateBlock
          kind="empty"
          title="还没有依赖数据"
          desc="依赖来自中间件 exporter 的连接指标（pg_stat_activity 等），每 5 分钟采集一次。没配 VictoriaMetrics 时这里会一直是空的。"
        />
      </div>
      <div v-else class="card">
        <div class="sec">
          <h2>应用 → 中间件依赖</h2>
          <span class="tiny">{{ deps.filter(d => d.fresh).length }} 条有效 / 共 {{ deps.length }} 条</span>
        </div>
        <div class="tablewrap">
          <table>
            <thead>
              <tr>
                <th>应用</th><th style="width:110px">中间件类型</th><th>实例</th>
                <th style="width:80px" class="num">连接数</th>
                <th style="width:110px">来源</th><th style="width:130px">最近确认</th>
                <th style="width:80px">状态</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="d in deps" :key="d.app_id + '/' + d.dep_kind + '/' + d.dep_id" :class="{ umuted: !d.fresh }">
                <td class="mono">{{ d.app_id }}</td>
                <td class="dim">{{ d.dep_kind }}</td>
                <td class="mono">{{ d.dep_id }}</td>
                <td class="mono num">{{ d.conns.toFixed(0) }}</td>
                <td>
                  <span class="pill" :class="d.source === 'pg_stat_activity' ? 'ok' : d.source === 'exporter_label' ? 'warn' : 'idle'">
                    {{ d.source === 'pg_stat_activity' ? '实测连接' : d.source === 'exporter_label' ? '静态标签' : '人工登记' }}
                  </span>
                </td>
                <td class="mono dim tiny">{{ d.last_seen }}</td>
                <td>
                  <span class="pill" :class="d.fresh ? 'run' : 'idle'">{{ d.fresh ? '有效' : '已过期' }}</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
        <p class="tiny depsnote">{{ depsNote }}</p>
      </div>
    </template>

    <template v-else-if="page.k === 'middleware'">
      <div v-if="!middleware.length" class="card">
        <StateBlock kind="empty" title="没有发现中间件实例" desc="识别依据是 exporter 指标（pg_up / mysql_up / redis_up）。" />
      </div>
      <div v-else class="card">
        <div class="tablewrap">
          <table>
            <thead>
              <tr>
                <th>实例</th>
                <th style="width:100px">种类</th>
                <th style="width:110px">归属团队</th>
                <th style="width:90px">命名空间</th>
                <th style="width:90px">状态</th>
                <th>关键指标</th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="m in middleware" :key="m.kind + '/' + m.name">
                <td><div class="cell-main mono">{{ m.name }}</div></td>
                <td class="dim">{{ kindLabel(m.kind) }}</td>
                <td class="dim">
                  <span v-if="m.team" class="pill idle">{{ m.team }}</span>
                  <span v-else class="tiny">未归属</span>
                </td>
                <td class="dim mono">{{ m.namespace }}</td>
                <td><span class="pill" :class="m.up ? 'ok' : 'bad'">{{ m.up ? '在线' : '不可用' }}</span></td>
                <td class="dim">
                  <template v-if="m.kind === 'postgresql' || m.kind === 'mysql'">
                    数据量 {{ gb(m.size_bytes) }}
                    <template v-if="m.max_conns"> · 连接 {{ m.conns }}/{{ m.max_conns }}</template>
                    <template v-else-if="m.conns"> · 连接 {{ m.conns }}</template>
                  </template>
                  <template v-else>
                    内存 {{ gb(m.mem_bytes) }}
                    <template v-if="m.keys"> · {{ m.keys }} 键</template>
                  </template>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
      <p class="tiny mt-3">
        中间件按 exporter 指标识别（<span class="mono">pg_up</span> /
        <span class="mono">mysql_up</span> / <span class="mono">redis_up</span>），
        状态与指标来自各自的 exporter；命名空间与团队按抓取目标对应的 Pod 归属。
      </p>
    </template>

    <!-- 服务器 -->
    <template v-else-if="page.k === 'nodes'">
      <div v-if="!nodes.length" class="card">
        <StateBlock
          kind="empty"
          title="没有服务器数据"
          desc="用右上角「安装 agent」在机器上装一个，或手工登记。"
        />
      </div>
      <div v-else class="card">
        <div class="tablewrap">
          <table>
            <thead>
              <tr>
                <th style="width:170px">主机</th>
                <th style="width:90px">状态</th>
                <th style="width:90px">归属团队</th>
                <th style="width:80px">负责人</th>
                <th style="width:90px">机房</th>
                <th style="width:130px">IP</th>
                <th style="width:80px" class="num">CPU</th>
                <th style="width:150px">内存</th>
                <th style="width:80px">agent</th>
                <th style="width:96px"></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="n in nodes" :key="n.name">
                <td>
                  <div class="cell-main mono nowrap">{{ n.name }}</div>
                  <div class="cell-sub" v-if="n.note">{{ n.note }}</div>
                </td>
                <td><span class="pill" :class="serverState(n).cls">{{ serverState(n).label }}</span></td>
                <td class="dim">
                  <span v-if="n.team" class="pill idle">{{ n.team }}</span>
                  <span v-else class="tiny">未登记</span>
                </td>
                <td class="dim">{{ ownerName(n.owner) || '—' }}</td>
                <td class="dim nowrap">{{ n.idc || '—' }}</td>
                <td class="mono dim nowrap">{{ n.ip || '—' }}</td>
                <td class="mono num nowrap">{{ n.cpu_cores ? n.cpu_cores + ' 核' : '—' }}</td>
                <td class="mono nowrap">
                  <template v-if="n.mem_bytes">
                    {{ gb(n.mem_used) }} / {{ gb(n.mem_bytes) }}
                    <span class="tiny" :class="{ 'c-bad': memPct(n) >= 85 }">（{{ memPct(n) }}%）</span>
                  </template>
                  <template v-else>—</template>
                </td>
                <td>
                  <span v-if="n.agent" class="pill" :class="n.agent_online ? 'ok' : 'bad'">
                    {{ n.agent_online ? '在线' : '离线' }}
                  </span>
                  <span v-else class="dim">—</span>
                </td>
                <td class="num nowrap">
                  <template v-if="can('asset:write')">
                    <button class="btn ghost sm" @click="openServer(n)">{{ n.registered ? '编辑' : '登记' }}</button>
                    <button v-if="n.registered" class="btn ghost sm" @click="removeServer(n)">删</button>
                  </template>
                  <span v-else class="dim">—</span>
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>
      <div class="capnote">
        <b>全部走 agent 上报</b>：在机器上跑一条安装命令即可，不依赖 k8s（集群内节点、
        物理机、集群外 VM 都适用）。每分钟一次心跳，3 分钟没心跳算离线 —— 能上报就说明机器活着。<br />
        <b>人工登记</b>：归属团队、负责人、机房这些机器自己不知道，需要人补。
        <button v-if="can('asset:write')" class="btn ghost sm ml-2"
                @click="serverForm = { hostname: '', ip: '', role: '', team: '', owner: '', note: '', idcSel: '', idcCustom: '' }">
          ＋ 手工登记
        </button>
      </div>
    </template>
    </template>
    <TodoPanel v-else :page="page" />

    <!-- 机房管理弹窗 -->
    <div v-if="idcPanel" class="modal-bg" @click.self="idcPanel = false">
      <div class="modal wide" role="dialog" aria-modal="true">
        <h3>机房</h3>
        <div class="mb">
          <div class="fld"><label for="idc-name">机房名</label><input id="idc-name" v-model="idcForm.name" placeholder="如：北京-亦庄-A01" /></div>
          <div class="fld"><label for="idc-loc">地址</label><input id="idc-loc" v-model="idcForm.location" placeholder="如：北京市大兴区" /></div>
          <div class="fld"><label for="idc-note">备注</label><input id="idc-note" v-model="idcForm.note" placeholder="可选" /></div>
          <div class="inline mt-2">
            <button class="btn sm" @click="saveIdc">保存</button>
            <button class="btn ghost sm" @click="idcForm = { name: '', location: '', note: '' }">清空</button>
          </div>
        </div>
        <div class="card mt-3">
          <div class="tablewrap">
            <table>
              <thead>
                <tr>
                  <th>机房</th>
                  <th style="width:180px">地址</th>
                  <th style="width:90px" class="num">服务器</th>
                  <th style="width:110px"></th>
                </tr>
              </thead>
              <tbody>
                <tr v-for="i in idcs" :key="i.name">
                  <td><div class="cell-main">{{ i.name }}</div></td>
                  <td class="dim">{{ i.location || '—' }}</td>
                  <td class="mono num">{{ i.servers }} 台</td>
                  <td class="num nowrap">
                    <button class="btn ghost sm" @click="editIdc(i)">编辑</button>
                    <button class="btn ghost sm" :disabled="i.servers > 0" @click="removeIdc(i)">删</button>
                  </td>
                </tr>
              </tbody>
            </table>
          </div>
          <StateBlock v-if="!idcs.length" kind="empty" title="还没有机房" desc="在上面填一个名字保存即可。" />
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="idcPanel = false">关闭</button>
        </div>
      </div>
    </div>

    <!-- 安装 agent 弹窗 -->
    <div v-if="installCmd" class="modal-bg" @click.self="installCmd = null">
      <div class="modal wide" role="dialog" aria-modal="true">
        <h3>安装服务器 agent</h3>
        <div class="mb">
          <div v-if="!installCmd.token_configured" class="pill bad mb-2">
            服务端没有配置 AGENT_TOKEN，安装命令不可用
          </div>
          <template v-else>
            <div class="fld">
              <label>平台地址（内网机器要改成内网地址，否则装不上）</label>
              <div class="tabs mb-2">
                <span class="tab" :class="{ on: pickedServer === installCmd.external }"
                      @click="pickedServer = installCmd.external">公网</span>
                <span v-if="installCmd.internal" class="tab"
                      :class="{ on: pickedServer === installCmd.internal }"
                      @click="pickedServer = installCmd.internal">内网</span>
              </div>
              <input v-model="pickedServer" aria-label="平台地址" placeholder="https://hub.ss-vip.cn 或 http://192.168.1.100:30080" />
            </div>
            <div class="fld">
              <label for="install-idc">机房 / 位置（可选，装完也能在平台上改）</label>
              <select id="install-idc" v-model="idcPick">
                <option value="">不指定</option>
                <option v-for="i in idcs" :key="i.name" :value="i.name">
                  {{ i.name }}<template v-if="i.location">（{{ i.location }}）</template>
                </option>
                <option value="__manual__">其它（手动输入）</option>
              </select>
              <input
                v-if="idcPick === '__manual__'"
                v-model="idcCustom"
                class="mt-2"
                aria-label="新机房名"
                placeholder="新机房名，例如 bj-a"
              />
              <div v-if="!idcs.length" class="help">
                机房字典还是空的。可以先到「服务器 → 机房」里加，或直接选「其它」手填。
              </div>
            </div>
            <p class="tiny mb-2">
              在目标机器上以 root 执行（会自动下载二进制、装 systemd 服务并注册）：
            </p>
            <pre class="mono codeblock">{{ installText || '（地址为空）' }}</pre>
            <p class="tiny mt-3">
              装完后机器会出现在下面的列表里（约 1 分钟内）。<br />
              <b>内网安装</b>：命令里的地址换成内网 VIP / 节点 IP 即可，agent 的安装和上报都走内网，不出公网。<br />
              需要额外标签（机房/角色）可以在机器上编辑 <span class="mono">/etc/ops-hub-agent.labels</span>。
            </p>
          </template>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="installCmd = null">关闭</button>
          <button v-if="installCmd.token_configured && installText" class="btn sm" @click="copyCmd">复制命令</button>
        </div>
      </div>
    </div>

    <!-- 服务器登记（抽屉） -->
    <UiDrawer :open="!!serverForm" @close="serverForm = null">
      <template #header>
        <h2>{{ serverForm?.hostname ? '登记服务器' : '手工登记服务器' }}</h2>
        <p>归属团队、负责人、机房这些机器自己不知道，需要人补。</p>
      </template>

      <template v-if="serverForm">
        <div class="fld">
          <label for="srv-host">主机名</label>
          <input id="srv-host" v-model="serverForm.hostname" placeholder="k8s-pr-01"
                 :disabled="!!nodes.find(n => n.name === serverForm.hostname && n.registered)" />
        </div>
        <div class="fld"><label for="srv-ip">IP</label><input id="srv-ip" v-model="serverForm.ip" placeholder="192.168.1.101" /></div>
        <div class="fld">
          <label for="srv-role">角色</label>
          <select id="srv-role" v-model="serverForm.role">
            <option value="">未指定</option>
            <option value="master">master</option>
            <option value="worker">worker</option>
            <option value="db">db</option>
            <option value="other">other</option>
          </select>
        </div>
        <div class="fld">
          <label for="srv-team">归属团队</label>
          <select id="srv-team" v-model="serverForm.team">
            <option value="">未指定</option>
            <option v-for="t in ['platform', 'serving']" :key="t" :value="t">{{ t }}</option>
          </select>
        </div>
        <div class="fld">
          <label for="srv-owner">负责人</label>
          <select id="srv-owner" v-model="serverForm.owner">
            <option value="">未指定</option>
            <option v-for="u in owners" :key="u.id" :value="u.email">
              {{ u.name }}（{{ u.email }}）
            </option>
          </select>
          <div v-if="!owners.length" class="help">
            读不到用户列表（需要 asset:write 权限），保存时会保留原值。
          </div>
        </div>
        <div class="fld">
          <label for="srv-idc">机房 / 位置</label>
          <select id="srv-idc" v-model="serverForm.idcSel">
            <option value="">不指定</option>
            <option v-for="i in idcs" :key="i.name" :value="i.name">
              {{ i.name }}<template v-if="i.location">（{{ i.location }}）</template>
            </option>
            <option value="__manual__">其它（手动输入）</option>
          </select>
          <input
            v-if="serverForm.idcSel === '__manual__'"
            v-model="serverForm.idcCustom"
            class="mt-2"
            aria-label="新机房名"
            placeholder="新机房名，例如 bj-a"
          />
        </div>
        <div class="fld"><label for="srv-note">备注</label><input id="srv-note" v-model="serverForm.note" placeholder="用途说明" /></div>
      </template>

      <template #footer>
        <button class="btn ghost sm" @click="serverForm = null">取消</button>
        <div class="right">
          <button class="btn sm" @click="saveServer">保存</button>
        </div>
      </template>
    </UiDrawer>
  </div>
</template>

<style scoped>
.depsnote { padding: 10px 18px 14px; line-height: 1.6; }
</style>
