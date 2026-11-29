<script setup>
import { computed } from 'vue';
import { useRoute, useRouter } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import SubNav from '../components/SubNav.vue';
import TodoPanel from '../components/TodoPanel.vue';
import StatusPill from '../components/StatusPill.vue';
import RiskChip from '../components/RiskChip.vue';
import { PAGES, JOBS, TPLS } from '../data/mock';
import { can, toast } from '../lib/store';

const route = useRoute();
const router = useRouter();
const pages = PAGES.job;
const page = computed(() => pages.find((p) => p.k === (route.params.page || 'runs')) || pages[0]);
const runId = computed(() => route.params.id);
const job = computed(() => JOBS.find((j) => String(j.id) === String(runId.value)) || null);

const showCreate = computed(() => ['runs', 'library'].includes(page.value.k));

const ACT_LABEL = { info: 'INFO', run: 'RUN', ok: 'OK', err: 'ERR' };

function steps(st) {
  const order = ['提交', '审批', '排队', '执行', '完成'];
  let idx = 0;
  let err = -1;
  if (st === 'pending') idx = 1;
  else if (st === 'run') idx = 3;
  else if (st === 'ok') idx = 5;
  else if (st === 'bad') { idx = 3; err = 3; }
  return order.map((n, i) => ({
    n,
    cls: i < idx ? 'done' : i === idx ? (err === i ? 'err' : 'cur') : '',
  }));
}

function create() {
  if (!can('job:execute')) {
    toast('缺少能力 job:execute；接口层同样会拒绝');
    return;
  }
  toast('原型里没有接入发起作业的表单');
}
</script>

<template>
  <div class="page">
    <template v-if="page.k === 'runs' && runId">
      <SubNav site="job" :pages="pages" :current="page.k" />
      <span class="backlink" @click="router.push('/job/runs')">← 返回执行记录</span>

      <div v-if="!job" class="card tpanel">
        <div style="font-size:13px;font-weight:500">没有这条执行记录</div>
        <p class="tiny" style="margin-top:6px">#{{ runId }} 可能已被清理，或者链接已经过期。</p>
      </div>

      <template v-else>
        <div class="pagehead" style="margin-bottom:12px">
          <div class="t1">
            <h1 style="font-size:15px">#{{ job.id }} {{ job.name }}</h1>
            <p>{{ job.tg }} · {{ job.at }} 开始 · {{ job.du === '—' ? '未结束' : '耗时 ' + job.du }}</p>
          </div>
          <div class="acts">
            <StatusPill :state="job.st" />
            <button v-if="job.st === 'pending'" class="btn sm" @click="router.push('/approve')">去审批</button>
            <button v-else-if="job.st === 'run'" class="btn ghost sm" @click="toast('原型里没有接中止')">中止执行</button>
            <button v-else class="btn ghost sm" @click="toast('原型里没有接重跑')">再执行一次</button>
          </div>
        </div>

        <div class="grid2">
          <div>
            <div class="card" style="overflow:hidden;margin-bottom:12px">
              <div class="sec"><h2>执行日志</h2><span class="tiny">{{ job.logs.length }} 行</span></div>
              <div class="logbox">
                <div v-if="!job.logs.length" class="ln">
                  <span class="msg" style="color:#9A978E">
                    {{ job.st === 'pending' ? '等待审批，尚未开始执行' : '暂无日志' }}
                  </span>
                </div>
                <div v-for="(l, i) in job.logs" :key="i" class="ln">
                  <span class="lv" :class="'lv-' + l[0]">{{ ACT_LABEL[l[0]] }}</span>
                  <span class="msg">{{ l[1] }}</span>
                </div>
              </div>
            </div>

            <div class="card">
              <div class="sec"><h2>参数</h2><span class="tiny mono">idem: job-{{ job.id }}</span></div>
              <div style="padding:2px 16px 14px">
                <table class="ptab" style="table-layout:fixed">
                  <tbody>
                    <tr v-for="p in job.params" :key="p[0]">
                      <td>{{ p[0] }}</td><td class="mono">{{ p[1] }}</td>
                    </tr>
                  </tbody>
                </table>
              </div>
            </div>
          </div>

          <div>
            <div class="card" style="margin-bottom:12px">
              <div class="sec"><h2>执行信息</h2></div>
              <dl class="dl" style="grid-template-columns:78px 1fr;padding:12px 16px;font-size:12.5px">
                <dt class="dim">发起人</dt><dd>{{ job.by }}</dd>
                <dt class="dim">审批人</dt><dd>{{ job.apr || '—' }}</dd>
                <dt class="dim">目标</dt><dd>{{ job.tg }}</dd>
                <dt class="dim">并发锁</dt><dd class="mono" style="font-size:11.5px">{{ job.tg }}</dd>
                <dt class="dim">申请原因</dt><dd style="font-size:12px">{{ job.reason }}</dd>
              </dl>
            </div>
            <div class="card">
              <div class="sec"><h2>状态机</h2></div>
              <div style="padding:12px 16px 16px">
                <div v-for="(s, i) in steps(job.st)" :key="i" class="tl" :class="s.cls">
                  <div class="line" /><div class="dot" /><div class="tx">{{ s.n }}</div>
                </div>
              </div>
            </div>
          </div>
        </div>
      </template>
    </template>

    <template v-else>
      <PageHead title="作业" sub="执行能力只在这里，别的平台调它，不自己写">
        <button v-if="showCreate" class="btn" :class="{ 'is-off': !can('job:execute') }" @click="create">
          发起作业
        </button>
      </PageHead>

      <SubNav site="job" :pages="pages" :current="page.k" />

      <template v-if="!page.done">
        <TodoPanel :page="page" />
      </template>

      <template v-else-if="page.k === 'library'">
        <div class="tplgrid">
          <div v-for="t in TPLS" :key="t.n" class="card tpl">
            <div style="display:flex;justify-content:space-between;align-items:center">
              <h3>{{ t.n }}</h3><RiskChip :risk="t.r" />
            </div>
            <p>{{ t.d }}</p>
            <div class="m">
              <span>K8s Job</span><span>需审批</span>
              <button class="btn ghost sm" :class="{ 'is-off': !can('job:execute') }" @click="create">发起</button>
            </div>
          </div>
        </div>
      </template>

      <template v-else>
        <div class="card">
          <table>
            <thead>
              <tr><th>ID</th><th>作业</th><th>目标</th><th>状态</th><th>发起人</th><th>耗时</th></tr>
            </thead>
            <tbody>
              <tr v-for="j in JOBS" :key="j.id" style="cursor:pointer" @click="router.push('/job/runs/' + j.id)">
                <td class="mono dim">#{{ j.id }}</td>
                <td>{{ j.name }}</td>
                <td class="dim">{{ j.tg }}</td>
                <td><StatusPill :state="j.st" /></td>
                <td class="dim">{{ j.by }}</td>
                <td class="dim mono">{{ j.du }}</td>
              </tr>
            </tbody>
          </table>
        </div>
      </template>
    </template>
  </div>
</template>
