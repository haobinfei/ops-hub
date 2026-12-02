<script setup>
import { computed, onMounted, onUnmounted, reactive, ref, watch } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import TodoPanel from '../components/TodoPanel.vue';
import StatusPill from '../components/StatusPill.vue';
import RiskChip from '../components/RiskChip.vue';
import { PAGES } from '../data/mock';
import { ds } from '../lib/datasource';
import { can, toast } from '../lib/store';

const route = useRoute();
const router = useRouter();
const pages = PAGES.job;
const page = computed(() => pages.find((p) => p.k === (route.params.page || 'runs')) || pages[0]);
const runId = computed(() => route.params.id);

const jobs = ref([]);
const templates = ref([]);
const detail = ref(null); // { job, tasks }
const logs = ref([]);
const loading = ref(false);
const failed = ref('');

let ticker = null;

const ACT_LABEL = { info: 'INFO', out: 'OUT', ok: 'OK', err: 'ERR' };
const TERMINAL = ['succeeded', 'failed', 'partial', 'canceled'];

const multiTarget = computed(() => (detail.value?.tasks?.length || 0) > 1);

async function loadList() {
  loading.value = true;
  failed.value = '';
  try {
    jobs.value = await ds.jobs();
  } catch (e) {
    failed.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}

async function loadDetail(id) {
  if (!id) {
    detail.value = null;
    logs.value = [];
    return;
  }
  try {
    const [d, l] = await Promise.all([ds.job(id), ds.jobLogs(id).catch(() => [])]);
    detail.value = d;
    logs.value = l;
  } catch (e) {
    detail.value = null;
    failed.value = e.message || '加载失败';
  }
}

async function loadTemplates() {
  try {
    // 管理员能看到已停用的模板并重新启用；普通用户只看能用的
    templates.value = await ds.jobTemplates(can('iam:manage'));
  } catch {
    /* 作业库加载失败不该阻塞执行记录 */
  }
}

function refresh() {
  if (runId.value) loadDetail(runId.value);
  else loadList();
}

onMounted(async () => {
  await Promise.all([loadTemplates(), runId.value ? loadDetail(runId.value) : loadList()]);
  // 有在跑的作业就自动刷新（阶段 1 用轮询，上 SSE 等日志区做成流式再说）
  ticker = setInterval(() => {
    const j = detail.value?.job;
    if (runId.value && j && !TERMINAL.includes(j.state)) loadDetail(runId.value);
  }, 3000);
});
onUnmounted(() => clearInterval(ticker));
watch(runId, (v) => (v ? loadDetail(v) : loadList()));

// ---------- 新建模板 ----------

const tplOpen = ref(false);
const tplBusy = ref(false);
const tplForm = reactive({
  name: '',
  title: '',
  description: '',
  executor: 'shell',
  module: 'echo',
  script: '',
  risk: 'low',
  approve_mode: 'none',
  idempotent: true,
  dry_run_default: false,
  params: [],
});

const RISK_APPROVE = { low: 'none', mid: 'single', high: 'dual' };
const APPROVE_LABEL = { none: '免审批', single: '一人审批', dual: '双人审批' };
const approveLabel = (t) => APPROVE_LABEL[t.approve?.mode || 'none'] || '—';

function openTemplate() {
  Object.assign(tplForm, {
    name: '',
    title: '',
    description: '',
    executor: 'shell',
    module: 'echo',
    script: '',
    risk: 'low',
    approve_mode: 'none',
    idempotent: true,
    dry_run_default: false,
    params: [],
  });
  tplOpen.value = true;
}

// 风险与审批强度联动：高风险不允许留 none，这是服务端的硬规则，前端先对齐
watch(
  () => tplForm.risk,
  (r) => {
    tplForm.approve_mode = RISK_APPROVE[r] || 'none';
    tplForm.dry_run_default = r !== 'low' ? true : false;
  },
);

async function submitTemplate() {
  tplBusy.value = true;
  try {
    await ds.createJobTemplate({ ...tplForm });
    tplOpen.value = false;
    await loadTemplates();
    toast('模板已创建');
  } catch (e) {
    toast(e.message || '创建失败');
  } finally {
    tplBusy.value = false;
  }
}

async function toggleTemplate(t, enable) {
  try {
    await ds.toggleJobTemplate(t.id, enable);
    await loadTemplates();
    toast(enable ? `已启用 ${t.title}` : `已停用 ${t.title}`);
  } catch (e) {
    toast(e.message || '操作失败');
  }
}

// ---------- 发起 ----------

const creating = ref(false);
const submitting = ref(false);
const agents = ref([]);
const form = reactive({
  template: '',
  title: '',
  reason: '',
  dry_run: true,
  targets: [],
  params: {},
});

const chosen = computed(() => templates.value.find((t) => t.name === form.template) || null);
const onlineAgents = computed(() => agents.value.filter((a) => a.online));

async function openCreate(tpl) {
  if (!can('job:execute')) {
    toast('缺少能力 job:execute；接口层同样会拒绝');
    return;
  }
  form.template = tpl?.name || templates.value[0]?.name || '';
  form.title = '';
  form.reason = '';
  // 只读模板不需要试运行（默认勾上会让第一次执行变成「只打印脚本」）
  form.dry_run = tpl?.dry_run_default ?? true;
  form.targets = [];
  applyDefaults();
  creating.value = true;
  if (!agents.value.length) {
    try {
      agents.value = await ds.agents();
    } catch (e) {
      toast('加载服务器列表失败：' + (e.message || e));
    }
  }
}

function applyDefaults() {
  const p = {};
  for (const s of chosen.value?.params || []) p[s.k] = s.default || '';
  form.params = p;
  // 换模板时 dry-run 的默认值也跟着换，否则从写操作模板切到只读模板，
  // 勾选状态会残留
  form.dry_run = chosen.value?.dry_run_default ?? true;
}
watch(() => form.template, applyDefaults);

function toggleTarget(h) {
  const i = form.targets.indexOf(h);
  if (i >= 0) form.targets.splice(i, 1);
  else form.targets.push(h);
}

async function submit() {
  if (!chosen.value) return toast('先选一个模板');
  if (!form.targets.length) return toast('至少选一台目标机器');
  submitting.value = true;
  try {
    const run = await ds.createJob({
      template: form.template,
      title: form.title,
      reason: form.reason,
      dry_run: form.dry_run,
      targets: form.targets,
      params: form.params,
    });
    creating.value = false;
    toast('已提交，正在下发');
    router.push('/job/runs/' + run.id);
  } catch (e) {
    toast(e.message || '提交失败');
  } finally {
    submitting.value = false;
  }
}

async function cancel(job) {
  try {
    await ds.cancelJob(job.id);
    toast('已请求中止，等 agent 下一次心跳收敛（≤25s）');
    loadDetail(job.id);
  } catch (e) {
    toast(e.message || '取消失败');
  }
}

function paramsOf(job) {
  const raw = job?.params;
  if (!raw || typeof raw !== 'object') return [];
  return Object.entries(raw);
}

function dur(job) {
  const a = new Date(job.started_at || job.created_at).getTime();
  const b = job.finished_at ? new Date(job.finished_at).getTime() : Date.now();
  if (!a) return '—';
  const s = Math.max(0, Math.round((b - a) / 1000));
  if (s < 60) return s + 's';
  if (s < 3600) return Math.floor(s / 60) + 'm ' + (s % 60) + 's';
  return Math.floor(s / 3600) + 'h ' + Math.floor((s % 3600) / 60) + 'm';
}

function when(t) {
  if (!t) return '—';
  const d = new Date(t);
  const p = (n) => String(n).padStart(2, '0');
  return `${p(d.getMonth() + 1)}-${p(d.getDate())} ${p(d.getHours())}:${p(d.getMinutes())}`;
}
</script>

<template>
  <div class="page">
    <template v-if="page.k === 'runs' && runId">
      <SubNav site="job" :pages="pages" :current="page.k" />
      <span class="backlink" @click="router.push('/job/runs')">← 返回执行记录</span>

      <div v-if="!detail" class="card tpanel">
        <div style="font-size:13px;font-weight:500">{{ failed || '没有这条执行记录' }}</div>
        <p class="tiny" style="margin-top:6px">#{{ runId }} 可能已被清理，或者链接已经过期。</p>
      </div>

      <template v-else>
        <div class="pagehead" style="margin-bottom:12px">
          <div class="t1">
            <h1 style="font-size:15px">{{ detail.job.title }}</h1>
            <p>
              {{ detail.job.requester }} · {{ when(detail.job.created_at) }} 发起 · 耗时
              {{ dur(detail.job) }} · 目标 {{ detail.job.counts?.total || 0 }} 台
              <span class="mono"> · {{ detail.job.executor }}</span>
            </p>
          </div>
          <div class="acts">
            <StatusPill :state="detail.job.state" />
            <button
              v-if="detail.job.state === 'pending_approval'"
              class="btn sm"
              @click="router.push('/approve')"
            >
              去审批
            </button>
            <button
              v-if="!TERMINAL.includes(detail.job.state)"
              class="btn ghost sm"
              @click="cancel(detail.job)"
            >
              {{ detail.job.state === 'pending_approval' ? '撤销申请' : '中止执行' }}
            </button>
            <button class="btn ghost sm" @click="refresh">刷新</button>
          </div>
        </div>

        <div class="grid2">
          <div>
            <div class="card" style="overflow:hidden;margin-bottom:12px">
              <div class="sec">
                <h2>执行日志</h2>
                <span class="tiny">{{ logs.length }} 行</span>
              </div>
              <div class="logbox">
                <div v-if="!logs.length" class="ln">
                  <span class="msg" style="color: #9a978e">
                    {{ detail.job.counts?.queued ? '排队中，等待 agent 取走' : '暂无日志' }}
                  </span>
                </div>
                <div v-for="(l, i) in logs" :key="i" class="ln">
                  <span class="lv" :class="'lv-' + (l.stream === 'out' ? 'run' : l.stream)">
                    {{ ACT_LABEL[l.stream] || l.stream }}
                  </span>
                  <span v-if="multiTarget" class="tiny mono" style="min-width: 88px; color: #9a978e">
                    {{ l.host }}
                  </span>
                  <span class="msg">{{ l.line }}</span>
                </div>
              </div>
            </div>

            <div class="card" style="margin-bottom:12px">
              <div class="sec">
                <h2>参数</h2>
                <span class="tiny mono">run {{ detail.job.id.slice(0, 8) }}</span>
              </div>
              <div style="padding: 2px 16px 14px">
                <table class="ptab" style="table-layout: fixed">
                  <tbody>
                    <tr v-for="p in paramsOf(detail.job)" :key="p[0]">
                      <td>{{ p[0] }}</td>
                      <td class="mono">{{ p[1] }}</td>
                    </tr>
                    <tr v-if="!paramsOf(detail.job).length">
                      <td colspan="2" class="tiny">这个模板没有参数</td>
                    </tr>
                  </tbody>
                </table>
              </div>
            </div>

            <div class="card">
              <div class="sec"><h2>逐目标结果</h2></div>
              <table style="margin-top: 0">
                <thead>
                  <tr><th>目标</th><th>状态</th><th>退出码</th><th>尝试</th><th>说明</th></tr>
                </thead>
                <tbody>
                  <tr v-for="t in detail.tasks" :key="t.id">
                    <td class="mono">{{ t.target_host }}</td>
                    <td><StatusPill :state="t.state" /></td>
                    <td class="mono dim">{{ t.exit_code ?? '—' }}</td>
                    <td class="mono dim">{{ t.attempt }}</td>
                    <td class="dim tiny">{{ t.error || '—' }}</td>
                  </tr>
                </tbody>
              </table>
            </div>
          </div>

          <div>
            <div class="card" style="margin-bottom:12px">
              <div class="sec"><h2>执行信息</h2></div>
              <dl class="dl" style="grid-template-columns: 78px 1fr; padding: 12px 16px; font-size: 12.5px">
                <dt class="dim">发起人</dt><dd>{{ detail.job.requester }}</dd>
                <dt class="dim">风险</dt><dd><RiskChip :risk="detail.job.risk" /></dd>
                <dt class="dim">幂等</dt>
                <dd>{{ detail.job.idempotent ? '是（失联可重派）' : '否（失联只标结果未知）' }}</dd>
                <dt class="dim">批量</dt><dd class="mono">每次 {{ detail.job.batch_size }} 台</dd>
                <dt class="dim">超时</dt><dd class="mono">{{ detail.job.timeout_sec }}s</dd>
                <dt class="dim">申请原因</dt>
                <dd style="font-size: 12px">{{ detail.job.reason || '—' }}</dd>
              </dl>
            </div>
            <div class="card">
              <div class="sec"><h2>进度</h2></div>
              <div style="padding: 12px 16px 16px; font-size: 12.5px; line-height: 2">
                <div>成功 <b>{{ detail.job.counts?.succeeded || 0 }}</b></div>
                <div>失败 <b>{{ detail.job.counts?.failed || 0 }}</b></div>
                <div>运行中 <b>{{ detail.job.counts?.running || 0 }}</b></div>
                <div>排队 <b>{{ detail.job.counts?.queued || 0 }}</b></div>
                <div v-if="detail.job.counts?.unknown">
                  结果未知 <b style="color: var(--warn)">{{ detail.job.counts.unknown }}</b>
                  <div class="tiny" style="line-height: 1.7; margin-top: 4px">
                    失联且作业非幂等，平台不知道跑没跑成 —— 需要人上机器确认。
                  </div>
                </div>
              </div>
            </div>
          </div>
        </div>
      </template>
    </template>

    <template v-else>
      <PageHead title="作业" sub="执行能力只在这里，别的平台调它，不自己写">
        <button
          v-if="page.k === 'library' && can('iam:manage')"
          class="btn ghost"
          style="margin-right: 8px"
          @click="openTemplate"
        >
          新建模板
        </button>
        <button
          v-if="['runs', 'library'].includes(page.k)"
          class="btn"
          :class="{ 'is-off': !can('job:execute') }"
          @click="openCreate(chosen || templates[0])"
        >
          发起作业
        </button>
      </PageHead>

      <SubNav site="job" :pages="pages" :current="page.k" />

      <template v-if="!page.done">
        <TodoPanel :page="page" />
      </template>

      <template v-else-if="page.k === 'library'">
        <div v-if="!templates.length" class="card tpanel">
          <div style="font-size: 13px; font-weight: 500">作业库是空的</div>
          <p class="tiny" style="margin-top: 6px">
            模板由 SRE 维护（core_job_templates）。没有模板就没有可以下发的动作。
          </p>
        </div>
        <div v-else class="tplgrid">
          <div
            v-for="t in templates"
            :key="t.id"
            class="card tpl"
            :style="t.enabled === false ? 'opacity:.55' : ''"
          >
            <div style="display: flex; justify-content: space-between; align-items: center">
              <h3>
                {{ t.title }}
                <span v-if="t.enabled === false" class="tiny" style="color: var(--text-3)">已停用</span>
              </h3>
              <RiskChip :risk="t.risk" />
            </div>
            <p>{{ t.description || '—' }}</p>
            <div class="m">
              <span class="mono">{{ t.executor }}</span>
              <span>{{ approveLabel(t) }}</span>
              <button
                v-if="can('iam:manage')"
                class="btn ghost sm"
                :title="t.enabled === false ? '重新出现在发起列表里' : '停用后不再出现在发起列表里'"
                @click="toggleTemplate(t, t.enabled === false)"
              >
                {{ t.enabled === false ? '启用' : '停用' }}
              </button>
              <button
                class="btn ghost sm"
                :class="{ 'is-off': !can('job:execute') || t.enabled === false }"
                :disabled="t.enabled === false"
                @click="openCreate(t)"
              >
                发起
              </button>
            </div>
          </div>
        </div>
      </template>

      <template v-else>
        <div v-if="failed" class="card tpanel">
          <div style="font-size: 13px; font-weight: 500">加载失败</div>
          <p class="tiny" style="margin-top: 6px">{{ failed }}</p>
        </div>
        <div v-else class="card">
          <table>
            <thead>
              <tr><th>作业</th><th>目标</th><th>状态</th><th>发起人</th><th>耗时</th><th>时间</th></tr>
            </thead>
            <tbody>
              <tr
                v-for="j in jobs"
                :key="j.id"
                style="cursor: pointer"
                @click="router.push('/job/runs/' + j.id)"
              >
                <td>{{ j.title }}</td>
                <td class="dim">
                  {{ (j.targets || []).length }} 台
                  <span v-if="(j.targets || []).length === 1" class="mono"> {{ j.targets[0] }}</span>
                </td>
                <td><StatusPill :state="j.state" /></td>
                <td class="dim">{{ j.requester }}</td>
                <td class="dim mono">{{ dur(j) }}</td>
                <td class="dim mono">{{ when(j.created_at) }}</td>
              </tr>
              <tr v-if="!jobs.length && !loading">
                <td colspan="6" class="tiny dim" style="padding: 18px 16px">
                  还没有执行记录。点右上角「发起作业」——作业库里的两个只读模板可以直接试。
                </td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>
    </template>

    <div v-if="creating" class="modal-bg" @click.self="creating = false">
      <div class="modal" style="width: 520px">
        <h3>发起作业</h3>
        <div class="mb">
          <div class="fld">
            <label>模板</label>
            <select v-model="form.template">
              <option v-for="t in templates" :key="t.id" :value="t.name">
                {{ t.title }}（{{ t.executor }}）
              </option>
            </select>
          </div>
          <div class="fld">
            <label>标题</label>
            <input v-model="form.title" placeholder="留空则用模板标题" />
          </div>

          <div v-for="p in chosen?.params || []" :key="p.k" class="fld">
            <label>
              {{ p.label || p.k }}<span v-if="p.required" style="color: var(--danger)"> *</span>
            </label>
            <input v-model="form.params[p.k]" :placeholder="p.default || ''" />
            <div v-if="p.help" class="tiny" style="margin-top: 3px">{{ p.help }}</div>
          </div>

          <div class="fld">
            <label>目标机器（来自 CMDB，只列在线 agent）</label>
            <div v-if="!onlineAgents.length" class="tiny" style="color: var(--warn)">
              没有在线 agent。先到「资产 → 服务器」装一个。
            </div>
            <div
              v-else
              style="max-height: 150px; overflow: auto; border: 1px solid var(--border-2); border-radius: 7px; padding: 6px 8px"
            >
              <label
                v-for="a in onlineAgents"
                :key="a.hostname"
                style="display: flex; gap: 6px; align-items: center; font-size: 12px; color: var(--text); margin: 2px 0"
              >
                <input
                  type="checkbox"
                  style="width: auto"
                  :checked="form.targets.includes(a.hostname)"
                  @change="toggleTarget(a.hostname)"
                />
                <span class="mono">{{ a.hostname }}</span>
                <span class="tiny dim">{{ a.ip }} · {{ a.agent_version }}</span>
              </label>
            </div>
          </div>

          <div class="fld">
            <label>申请原因</label>
            <input v-model="form.reason" placeholder="写清为什么现在要做这件事" />
          </div>

          <label style="display: flex; gap: 7px; align-items: center; font-size: 12px; color: var(--text-2)">
            <input v-model="form.dry_run" type="checkbox" style="width: auto" />
            先试运行（dry-run）：只报影响面，不做修改
          </label>
        </div>
        <div class="mf">
          <button class="btn ghost" @click="creating = false">取消</button>
          <button class="btn" :disabled="submitting" @click="submit">
            {{ submitting ? '提交中…' : '提交' }}
          </button>
        </div>
      </div>
    </div>

    <div v-if="tplOpen" class="modal-bg" @click.self="tplOpen = false">
      <div class="modal" style="width: 620px">
        <h3>新建作业模板</h3>
        <div class="mb" style="max-height: 66vh; overflow: auto">
          <div style="display: flex; gap: 10px">
            <div class="fld" style="flex: 1">
              <label>模板标识<span style="color: var(--danger)"> *</span></label>
              <input v-model="tplForm.name" placeholder="disk.free" />
              <div class="tiny" style="margin-top: 3px">小写字母开头，小写字母/数字/._-；创建后不可改</div>
            </div>
            <div class="fld" style="flex: 1">
              <label>标题<span style="color: var(--danger)"> *</span></label>
              <input v-model="tplForm.title" placeholder="查看内存使用" />
            </div>
          </div>

          <div class="fld">
            <label>说明</label>
            <input v-model="tplForm.description" placeholder="这个模板做什么、什么时候用" />
          </div>

          <div class="fld">
            <label>执行器</label>
            <select v-model="tplForm.executor">
              <option value="shell">shell —— 模板里的脚本（参数走环境变量）</option>
              <option value="module">module —— agent 内置动作</option>
            </select>
          </div>

          <div v-if="tplForm.executor === 'module'" class="fld">
            <label>模块名</label>
            <input v-model="tplForm.module" placeholder="echo" />
            <div class="tiny" style="margin-top: 3px">
              必须是 agent 认识的内置模块；写错了作业会在执行阶段才失败
            </div>
          </div>

          <div v-if="tplForm.executor === 'shell'" class="fld">
            <label>脚本<span style="color: var(--danger)"> *</span></label>
            <textarea
              v-model="tplForm.script"
              rows="5"
              placeholder="df -hT"
              style="width: 100%; padding: 7px 10px; font-family: var(--mono); font-size: 11.5px; border: 1px solid var(--border-2); border-radius: 8px"
            />
            <div class="tiny" style="margin-top: 3px">
              参数用 <span class="mono">$OPSHUB_参数名大写</span> 取，不要拼字符串——
              平台不会把参数塞进脚本正文
            </div>
          </div>

          <div style="display: flex; gap: 10px">
            <div class="fld" style="flex: 1">
              <label>风险等级</label>
              <select v-model="tplForm.risk">
                <option value="low">低 —— 只读</option>
                <option value="mid">中 —— 会改配置/服务</option>
                <option value="high">高 —— 不可逆</option>
              </select>
            </div>
            <div class="fld" style="flex: 1">
              <label>审批</label>
              <select v-model="tplForm.approve_mode">
                <option value="none">免审批（仅低风险只读）</option>
                <option value="single">一人审批</option>
                <option value="dual">双人审批（高风险必须）</option>
              </select>
            </div>
          </div>

          <div class="fld">
            <label>参数（会变成环境变量 OPSHUB_&lt;大写参数名&gt;）</label>
            <div
              v-for="(p, i) in tplForm.params"
              :key="i"
              style="display: flex; gap: 6px; margin-bottom: 6px; align-items: center"
            >
              <input v-model="p.k" placeholder="unit" style="width: auto; min-width: 0; flex: 1" />
              <input v-model="p.label" placeholder="服务名" style="width: auto; min-width: 0; flex: 1" />
              <input v-model="p.default" placeholder="默认值" style="width: auto; min-width: 0; flex: 1" />
              <label style="display: flex; align-items: center; gap: 3px; font-size: 11px; color: var(--text-2)">
                <input v-model="p.required" type="checkbox" style="width: auto" />必填
              </label>
              <button class="btn ghost sm" @click="tplForm.params.splice(i, 1)">删除</button>
            </div>
            <button
              class="btn ghost sm"
              @click="tplForm.params.push({ k: '', label: '', default: '', required: false })"
            >
              加参数
            </button>
          </div>

          <label style="display: flex; gap: 7px; align-items: center; font-size: 12px; color: var(--text-2); margin-bottom: 8px">
            <input v-model="tplForm.idempotent" type="checkbox" style="width: auto" />
            幂等（重复执行安全）：失联后可以自动重派。取消勾选则失联只标「结果未知」等人确认
          </label>
          <label style="display: flex; gap: 7px; align-items: center; font-size: 12px; color: var(--text-2)">
            <input v-model="tplForm.dry_run_default" type="checkbox" style="width: auto" />
            发起时默认勾上 dry-run（写操作建议勾；只读模板反而碍事）
          </label>
        </div>
        <div class="mf">
          <button class="btn ghost" @click="tplOpen = false">取消</button>
          <button class="btn" :disabled="tplBusy" @click="submitTemplate">
            {{ tplBusy ? '创建中…' : '创建' }}
          </button>
        </div>
      </div>
    </div>
  </div>
</template>
