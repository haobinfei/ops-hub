<script setup>
import { computed, onMounted, ref, watch } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import TodoPanel from '../components/TodoPanel.vue';
import { PAGES } from '../data/mock';
import { api } from '../lib/api';
import { can, toast } from '../lib/store';

const route = useRoute();
const pages = PAGES.asset;
const page = computed(() => pages.find((p) => p.k === (route.params.page || 'list')) || pages[0]);

const apps = ref([]);
const teams = ref([]);
const teamFilter = ref('');
const loading = ref(false);

const middleware = ref([]);
const nodes = ref([]);
const owners = ref([]);      // 可选负责人（平台用户）
const idcs = ref([]);        // 机房字典
const installIdc = ref('');  // 安装时指定的机房

// 按子页懒加载：切到哪页查哪页，服务台账的团队筛选不影响另两页
async function load() {
  loading.value = true;
  try {
    if (page.value.k === 'list') {
      const d = await api.listAssets();
      apps.value = d.apps || [];
      teams.value = d.teams || [];
    } else if (page.value.k === 'middleware') {
      const d = await api.listMiddleware();
      middleware.value = d.middleware || [];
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
    toast(e.message || '加载失败', 'bad');
  } finally {
    loading.value = false;
  }
}

watch(() => page.value.k, load);

// ---------- 服务器登记 ----------
const serverForm = ref(null); // null=关闭；否则 {hostname, ip, role, team, owner, idc, note}

function openServer(n) {
  serverForm.value = {
    hostname: n.name, ip: n.ip || '', role: n.role || '',
    team: n.team || '', owner: n.owner || '', idc: n.idc || '', note: n.note || '',
  };
}

async function saveServer() {
  const f = serverForm.value;
  if (!f || !f.hostname) return;
  try {
    await api.upsertServer(f.hostname, {
      ip: f.ip, role: f.role, team: f.team, owner: f.owner, idc: f.idc, note: f.note,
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
    installIdc.value = '';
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
// 内存占用百分比
function memPct(n) {
  if (!n.mem_bytes || !n.mem_used) return 0;
  return Math.round((n.mem_used / n.mem_bytes) * 100);
}

const shown = computed(() =>
  teamFilter.value ? apps.value.filter((a) => a.teams.includes(teamFilter.value)) : apps.value);

// 健康判定：副本不齐最严重（功能受损），其次是告警在响，再次是有未关闭工单
function health(a) {
  // Pod 数为 0 = 这个应用现在根本没跑起来，最严重
  if (a.cataloged && a.pods === 0) return { cls: 'bad', label: '无实例' };
  if (a.desired > 0 && a.pods < a.desired) return { cls: 'bad', label: '实例不足' };
  if (a.firing_alerts > 0) return { cls: 'bad', label: '有告警' };
  if (a.open_tickets > 0) return { cls: 'warn', label: '有工单' };
  return { cls: 'ok', label: '正常' };
}

// 导出当前列表为 CSV。asset:export 权限早就定义了，资产数据也已经是真的，
// 导出在浏览器里做就够了，不用后端参与。
function exportCSV() {
  if (!can('asset:export')) {
    toast('缺少能力 asset:export');
    return;
  }
  const head = ['应用', '归属团队', '负责人', '等级', '命名空间', 'Pod数', '期望副本', '在响告警', '未关闭工单', '状态'];
  const rows = shown.value.map((a) => [
    a.app_id, a.teams.join('|'), a.owner, a.tier, a.namespaces.join('|'),
    a.pods, a.desired, a.firing_alerts, a.open_tickets, health(a).label,
  ]);
  // 加 BOM，Excel 打开中文不乱码
  const csv = '\ufeff' + [head, ...rows]
    .map((r) => r.map((c) => `"${String(c ?? '').replace(/"/g, '""')}"`).join(','))
    .join('\n');
  const url = URL.createObjectURL(new Blob([csv], { type: 'text/csv;charset=utf-8' }));
  const a = document.createElement('a');
  a.href = url;
  a.download = `assets-${new Date().toISOString().slice(0, 10)}.csv`;
  a.click();
  URL.revokeObjectURL(url);
  toast('已导出 ' + rows.length + ' 行');
}

function guard(cap, label) {
  if (!can(cap)) {
    toast(`缺少能力 ${cap}；接口层同样会拒绝`);
    return;
  }
  toast(`${label}还没有接入`);
}

onMounted(load);
</script>

<template>
  <div class="page">
    <PageHead title="资产" sub="谁拥有、依赖什么、最近什么时候动过">
      <template v-if="page.k === 'list'">
        <button class="btn ghost" :class="{ 'is-off': !can('asset:export') }" @click="exportCSV">导出</button>
        <button class="btn ghost" :class="{ 'is-off': !can('asset:write') }" @click="guard('asset:write', '归属变更')">变更归属</button>
      </template>
      <template v-else-if="page.k === 'nodes'">
        <button v-if="can('asset:write')" class="btn ghost" @click="openIdcPanel">机房</button>
        <button v-if="can('asset:write')" class="btn ghost" @click="showInstall">安装 agent</button>
      </template>
    </PageHead>

    <SubNav site="asset" :pages="pages" :current="page.k" />

    <template v-if="page.done">
    <!-- 服务台账 -->
    <template v-if="page.k === 'list'">
      <!-- 团队筛选 -->
      <div class="tabs" style="margin-bottom:10px" v-if="teams.length">
        <span class="tiny" style="padding:6px 0;color:var(--text-3)">团队</span>
        <span v-for="t in teams" :key="t" class="tab" :class="{ on: teamFilter === t }" @click="teamFilter = t">{{ t }}</span>
        <span class="tab" :class="{ on: teamFilter === '' }" @click="teamFilter = ''">全部</span>
      </div>

      <div class="card">
        <table>
          <thead>
            <tr>
              <th>应用</th>
              <th style="width:110px">归属团队</th>
              <th style="width:90px">负责人</th>
              <th style="width:60px">等级</th>
              <th>命名空间</th>
              <th style="width:90px">实例</th>
              <th style="width:74px">在响告警</th>
              <th style="width:74px">未关闭</th>
              <th style="width:84px">状态</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="a in shown" :key="a.app_id">
              <td>
                <div class="cell-main mono">{{ a.app_id }}</div>
              </td>
              <td class="dim">
                <span v-for="t in a.teams" :key="t" class="pill idle" style="margin-right:4px">{{ t }}</span>
                <span v-if="!a.teams.length" class="tiny">未归属</span>
              </td>
              <td class="dim">{{ a.owner || '—' }}</td>
              <td><span v-if="a.tier" class="pill" :class="a.tier === 'P1' ? 'bad' : a.tier === 'P2' ? 'warn' : 'idle'">{{ a.tier }}</span></td>
              <td class="dim mono" style="font-size:11.5px">{{ a.namespaces.join(', ') || '—' }}</td>
              <td class="mono" :class="{ 'is-off': a.desired > 0 && a.pods < a.desired }">
                {{ a.pods }}<template v-if="a.desired > 0">/{{ a.desired }}</template>
              </td>
              <td>
                <span v-if="a.firing_alerts" class="pill bad">{{ a.firing_alerts }}</span>
                <span v-else class="dim">—</span>
              </td>
              <td>
                <span v-if="a.open_tickets" class="pill warn">{{ a.open_tickets }}</span>
                <span v-else class="dim">—</span>
              </td>
              <td><span class="pill" :class="health(a).cls">{{ health(a).label }}</span></td>
            </tr>
            <tr v-if="!shown.length && !loading">
              <td colspan="9"><div class="empty">没有资产数据。检查 catalog 标签（platform.io/app-id）是否已打到 Deployment 上。</div></td>
            </tr>
          </tbody>
        </table>
      </div>
      <p class="tiny" style="margin-top:10px">
        应用清单来自集群里的 <span class="mono">platform.io/*</span> 标签（catalog）；
        团队归属来自 namespace 归属；告警/工单数是当前实时状态。
      </p>
    </template>

    <!-- 中间件 -->
    <template v-else-if="page.k === 'middleware'">
      <div class="card">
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
            <tr v-for="m in middleware" :key="m.namespace + '/' + m.name">
              <td><div class="cell-main mono">{{ m.name }}</div></td>
              <td class="dim">{{ m.kind === 'postgresql' ? 'PostgreSQL' : 'Redis' }}</td>
              <td class="dim">
                <span v-if="m.team" class="pill idle">{{ m.team }}</span>
                <span v-else class="tiny">未归属</span>
              </td>
              <td class="dim mono" style="font-size:11.5px">{{ m.namespace }}</td>
              <td><span class="pill" :class="m.up ? 'ok' : 'bad'">{{ m.up ? '在线' : '不可用' }}</span></td>
              <td class="dim" style="font-size:12px">
                <template v-if="m.kind === 'postgresql'">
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
            <tr v-if="!middleware.length && !loading">
              <td colspan="6"><div class="empty">没有发现中间件实例。识别依据是命名空间（postgres / redis）。</div></td>
            </tr>
          </tbody>
        </table>
      </div>
      <p class="tiny" style="margin-top:10px">
        中间件按命名空间识别（<span class="mono">postgres</span> / <span class="mono">redis</span>），
        状态与指标来自各自的 exporter（pg_up / redis_up）。
      </p>
    </template>

    <!-- 服务器 -->
    <template v-else-if="page.k === 'nodes'">
      <div class="card">
        <table>
          <thead>
            <tr>
              <th>主机</th>
              <th style="width:90px">状态</th>
              <th style="width:90px">归属团队</th>
              <th style="width:80px">负责人</th>
              <th style="width:90px">机房</th>
              <th style="width:120px">IP</th>
              <th style="width:80px">CPU</th>
              <th style="width:130px">内存</th>
              <th style="width:90px">agent</th>
              <th style="width:70px"></th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="n in nodes" :key="n.name">
              <td>
                <div class="cell-main mono">{{ n.name }}</div>
                <div class="cell-sub" v-if="n.note">{{ n.note }}</div>
              </td>
              <td><span class="pill" :class="serverState(n).cls">{{ serverState(n).label }}</span></td>
              <td class="dim">
                <span v-if="n.team" class="pill idle">{{ n.team }}</span>
                <span v-else class="tiny">未登记</span>
              </td>
              <td class="dim">{{ ownerName(n.owner) || '—' }}</td>
              <td class="dim">{{ n.idc || '—' }}</td>
              <td class="mono dim" style="font-size:11.5px">{{ n.ip || '—' }}</td>
              <td class="mono">{{ n.cpu_cores ? n.cpu_cores + ' 核' : '—' }}</td>
              <td class="mono" style="font-size:11.5px">
                <template v-if="n.mem_bytes">
                  {{ gb(n.mem_used) }} / {{ gb(n.mem_bytes) }}
                  <span class="tiny" :class="{ 'is-off': memPct(n) >= 85 }">（{{ memPct(n) }}%）</span>
                </template>
                <template v-else>—</template>
              </td>
              <td>
                <span v-if="n.agent" class="pill" :class="n.agent_online ? 'ok' : 'bad'">
                  {{ n.agent_online ? '在线' : '离线' }}
                </span>
                <span v-else class="dim">—</span>
              </td>
              <td style="text-align:right;white-space:nowrap">
                <template v-if="can('asset:write')">
                  <button class="btn ghost sm" @click="openServer(n)">{{ n.registered ? '编辑' : '登记' }}</button>
                  <button v-if="n.registered" class="btn ghost sm" @click="removeServer(n)">删</button>
                </template>
                <span v-else class="dim">—</span>
              </td>
            </tr>
            <tr v-if="!nodes.length && !loading">
              <td colspan="10"><div class="empty">没有服务器数据。用右上角「安装 agent」在机器上装一个，或手工登记。</div></td>
            </tr>
          </tbody>
        </table>
      </div>
      <div class="capnote" style="padding:10px 16px">
        <b>全部走 agent 上报</b>：在机器上跑一条安装命令即可，不依赖 k8s（集群内节点、
        物理机、集群外 VM 都适用）。每分钟一次心跳，3 分钟没心跳算离线 —— 能上报就说明机器活着。<br />
        <b>人工登记</b>：归属团队、负责人、机房这些机器自己不知道，需要人补。
        <button v-if="can('asset:write')" class="btn ghost sm" style="margin-left:8px"
                @click="serverForm = { hostname: '', ip: '', role: '', team: '', owner: '', idc: '', note: '' }">
          ＋ 手工登记
        </button>
      </div>
    </template>
    </template>
    <TodoPanel v-else :page="page" />

    <datalist id="idc-options">
      <option v-for="i in idcs" :key="i.name" :value="i.name">{{ i.location }}</option>
    </datalist>

    <!-- 机房管理弹窗 -->
    <div v-if="idcPanel" class="modal-bg" @click.self="idcPanel = false">
      <div class="modal" style="max-width:720px">
        <h3>机房</h3>
        <div class="mb">
          <div class="fld"><label>机房名</label><input v-model="idcForm.name" placeholder="如：北京-亦庄-A01" /></div>
          <div class="fld"><label>地址</label><input v-model="idcForm.location" placeholder="如：北京市大兴区" /></div>
          <div class="fld"><label>备注</label><input v-model="idcForm.note" placeholder="可选" /></div>
          <div style="display:flex;gap:8px;margin-top:8px">
            <button class="btn sm" @click="saveIdc">保存</button>
            <button class="btn ghost sm" @click="idcForm = { name: '', location: '', note: '' }">清空</button>
          </div>
        </div>
        <div class="card" style="margin-top:12px">
          <table>
            <thead>
              <tr>
                <th>机房</th>
                <th style="width:180px">地址</th>
                <th style="width:90px">服务器</th>
                <th style="width:110px"></th>
              </tr>
            </thead>
            <tbody>
              <tr v-for="i in idcs" :key="i.name">
                <td><div class="cell-main">{{ i.name }}</div></td>
                <td class="dim">{{ i.location || '—' }}</td>
                <td class="mono">{{ i.servers }} 台</td>
                <td style="text-align:right;white-space:nowrap">
                  <button class="btn ghost sm" @click="editIdc(i)">编辑</button>
                  <button class="btn ghost sm" :disabled="i.servers > 0" @click="removeIdc(i)">删</button>
                </td>
              </tr>
              <tr v-if="!idcs.length">
                <td colspan="4"><div class="empty">还没有机房。在上面填一个名字保存即可。</div></td>
              </tr>
            </tbody>
          </table>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="idcPanel = false">关闭</button>
        </div>
      </div>
    </div>

    <!-- 安装 agent 弹窗 -->
    <div v-if="installCmd" class="modal-bg" @click.self="installCmd = null">
      <div class="modal" style="max-width:720px">
        <h3>安装服务器 agent</h3>
        <div class="mb">
          <div v-if="!installCmd.token_configured" class="pill bad" style="margin-bottom:10px">
            服务端没有配置 AGENT_TOKEN，安装命令不可用
          </div>
          <template v-else>
            <div class="fld" style="margin-bottom:10px">
              <label>平台地址（内网机器要改成内网地址，否则装不上）</label>
              <div class="tabs" style="margin-bottom:6px">
                <span class="tab" :class="{ on: pickedServer === installCmd.external }"
                      @click="pickedServer = installCmd.external">公网</span>
                <span v-if="installCmd.internal" class="tab"
                      :class="{ on: pickedServer === installCmd.internal }"
                      @click="pickedServer = installCmd.internal">内网</span>
              </div>
              <input v-model="pickedServer" placeholder="https://hub.ss-vip.cn 或 http://192.168.1.100:30080" />
            </div>
            <div class="fld" style="margin-bottom:10px">
              <label>机房 / 位置（可选，装完也能在平台上改）</label>
              <input v-model="installIdc" list="idc-options" placeholder="选择已有，或输入新机房" />
            </div>
            <p class="tiny" style="margin-bottom:8px">
              在目标机器上以 root 执行（会自动下载二进制、装 systemd 服务并注册）：
            </p>
            <pre class="mono" style="background:var(--bg-2,#FAF9F7);padding:12px;border-radius:8px;
                 font-size:11.5px;white-space:pre-wrap;word-break:break-all;margin:0">{{ installText || '（地址为空）' }}</pre>
            <p class="tiny" style="margin-top:10px">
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

    <!-- 服务器登记弹窗 -->
    <div v-if="serverForm" class="modal-bg" @click.self="serverForm = null">
      <div class="modal">
        <h3>{{ serverForm.hostname ? '登记服务器' : '手工登记服务器' }}</h3>
        <div class="mb">
          <div class="fld">
            <label>主机名</label>
            <input v-model="serverForm.hostname" placeholder="k8s-pr-01" :disabled="!!nodes.find(n => n.name === serverForm.hostname && n.registered)" />
          </div>
          <div class="fld"><label>IP</label><input v-model="serverForm.ip" placeholder="192.168.1.101" /></div>
          <div class="fld">
            <label>角色</label>
            <select v-model="serverForm.role">
              <option value="">未指定</option>
              <option value="master">master</option>
              <option value="worker">worker</option>
              <option value="db">db</option>
              <option value="other">other</option>
            </select>
          </div>
          <div class="fld">
            <label>归属团队</label>
            <select v-model="serverForm.team">
              <option value="">未指定</option>
              <option v-for="t in ['platform', 'serving']" :key="t" :value="t">{{ t }}</option>
            </select>
          </div>
          <div class="fld">
            <label>负责人</label>
            <select v-model="serverForm.owner">
              <option value="">未指定</option>
              <option v-for="u in owners" :key="u.id" :value="u.email">
                {{ u.name }}（{{ u.email }}）
              </option>
            </select>
            <div v-if="!owners.length" class="tiny" style="margin-top:4px">
              读不到用户列表（需要 asset:write 权限），保存时会保留原值。
            </div>
          </div>
          <div class="fld">
            <label>机房 / 位置</label>
            <input v-model="serverForm.idc" list="idc-options" placeholder="选择已有，或输入新机房" />
          </div>
          <div class="fld"><label>备注</label><input v-model="serverForm.note" placeholder="用途说明" /></div>
        </div>
        <div class="mf">
          <button class="btn ghost sm" @click="serverForm = null">取消</button>
          <button class="btn sm" @click="saveServer">保存</button>
        </div>
      </div>
    </div>
  </div>
</template>
