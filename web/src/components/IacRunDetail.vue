<script setup>
// 一次运行的全貌：日志、变更摘要、运行信息 + 运行中的轮询。
//
// 「apply 只能点这里」是刻意的：应用只接受这条计划产出的 plan 文件，不重新 plan。
import { onMounted, onUnmounted, ref } from 'vue';
import { useRouter } from 'vue-router';
import StateBlock from './StateBlock.vue';
import StatusPill from './StatusPill.vue';
import { ds } from '../lib/datasource';

const props = defineProps({
  runId: { type: String, required: true },
});

const router = useRouter();

const detail = ref(null);
const logs = ref([]);
const loading = ref(false);
const err = ref('');

let ticker = null;
const TERMINAL = ['succeeded', 'failed', 'canceled', 'stale'];
const KIND = { plan: '计划', apply: '应用', destroy: '销毁', drift: '漂移检测', repair: '修复漂移', import: '导入' };
const TRIGGER = { manual: '手动', schedule: '定时', repair: '修复后复核', mr: 'MR', retry: '重试' };

function when(ts) {
  if (!ts) return '—';
  const d = new Date(ts);
  return `${String(d.getMonth() + 1).padStart(2, '0')}-${String(d.getDate()).padStart(2, '0')} ${String(d.getHours()).padStart(2, '0')}:${String(d.getMinutes()).padStart(2, '0')}`;
}

function dur(r) {
  if (!r.started_at) return '—';
  const end = r.finished_at ? new Date(r.finished_at) : new Date();
  const s = Math.max(0, Math.round((end - new Date(r.started_at)) / 1000));
  return s < 60 ? `${s}s` : `${Math.floor(s / 60)}m${s % 60}s`;
}

const summaryOf = (r) => {
  const s = r?.summary || {};
  return { add: s.add || 0, change: s.change || 0, destroy: s.destroy || 0, changes: s.changes || [], truncated: s.truncated };
};

async function load(silent = false) {
  if (!silent) { loading.value = true; err.value = ''; }
  try {
    detail.value = await ds.iacRun(props.runId);
    logs.value = await ds.iacRunLogs(props.runId).catch(() => []);
  } catch (e) {
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}

onMounted(async () => {
  await load();
  // 运行中才轮询。全部终态还每秒请求一次，是拿用户电量和后端 IO 换「看起来实时」。
  ticker = setInterval(() => {
    if (detail.value && !TERMINAL.includes(detail.value.state)) load(true).catch(() => {});
  }, 2500);
});
onUnmounted(() => clearInterval(ticker));
</script>

<template>
  <div v-if="err" class="card">
    <StateBlock kind="error" title="这次运行加载失败" :desc="err">
      <button class="btn ghost sm" @click="load()">重试</button>
    </StateBlock>
  </div>

  <StateBlock v-else-if="loading && !detail" kind="loading" variant="card" :rows="3" />

  <template v-else-if="detail">
    <div class="pagehead runhead">
      <div class="t1">
        <h1 class="runhead-title">
          {{ detail.workspace_name }} · {{ KIND[detail.kind] || detail.kind }}
        </h1>
        <p>
          {{ detail.requested_by || '—' }} · {{ when(detail.created_at) }} 发起 · 耗时 {{ dur(detail) }}
          <span class="mono"> · {{ detail.commit_sha ? detail.commit_sha.slice(0, 7) : '未记录' }}</span>
        </p>
      </div>
      <div class="acts">
        <StatusPill :state="detail.state" />
        <button class="btn ghost sm" @click="load()">刷新</button>
      </div>
    </div>

    <div class="grid2">
      <div>
        <div class="card mb-3">
          <div class="sec">
            <h2>执行日志</h2>
            <span class="tiny">{{ logs.length }} 行</span>
          </div>
          <div class="logbox">
            <div v-if="!logs.length" class="ln">
              <span class="msg dim">暂无日志（排队中或尚未开始）</span>
            </div>
            <div v-for="(l, i) in logs" :key="i" class="ln">
              <span class="msg">{{ l }}</span>
            </div>
          </div>
        </div>

        <div class="card">
          <div class="sec">
            <h2>变更摘要</h2>
            <span class="tiny">
              <span class="c-ok">+{{ summaryOf(detail).add }}</span>
              <span class="mx-1">~{{ summaryOf(detail).change }}</span>
              <span class="c-bad">-{{ summaryOf(detail).destroy }}</span>
            </span>
          </div>
          <table>
            <thead><tr><th>资源</th><th style="width:88px">动作</th></tr></thead>
            <tbody>
              <tr v-for="c in summaryOf(detail).changes" :key="c.address">
                <td class="mono">{{ c.address }}</td>
                <td>
                  <span class="pill" :class="c.actions === 'delete' ? 'bad' : c.actions === 'create' ? 'ok' : 'warn'">
                    {{ c.actions }}
                  </span>
                </td>
              </tr>
              <tr v-if="!summaryOf(detail).changes.length">
                <td colspan="2" class="tiny dim">没有资源变更</td>
              </tr>
              <tr v-if="summaryOf(detail).truncated">
                <td colspan="2" class="tiny dim">明细超过 50 条，已截断（计数仍准确）</td>
              </tr>
            </tbody>
          </table>
        </div>
      </div>

      <div>
        <div class="card mb-3">
          <div class="sec"><h2>运行信息</h2></div>
          <dl class="dl run-dl">
            <dt class="dim">类型</dt><dd>{{ KIND[detail.kind] || detail.kind }}</dd>
            <dt class="dim">触发</dt><dd>{{ TRIGGER[detail.trigger] || detail.trigger }}</dd>
            <dt class="dim">引用</dt><dd class="mono">{{ detail.ref || '—' }}</dd>
            <dt class="dim">提交</dt><dd class="mono">{{ detail.commit_sha || '—' }}</dd>
            <dt class="dim">计划</dt>
            <dd class="mono">
              <a v-if="detail.plan_run_id" class="planlink" @click="router.push(`/iac/runs/${detail.plan_run_id}`)">
                {{ detail.plan_run_id.slice(0, 8) }}
              </a>
              <span v-else>—</span>
            </dd>
            <dt class="dim">state serial</dt><dd class="mono">{{ detail.state_serial ?? '—' }}</dd>
            <dt class="dim">说明</dt><dd>{{ detail.reason || '—' }}</dd>
            <dt class="dim">错误</dt><dd class="errtext">{{ detail.error || '—' }}</dd>
          </dl>
        </div>
        <div class="card tpanel">
          <div class="fs-125 fw-5">为什么 apply 只能点这里</div>
          <p class="tiny mt-6 explain">
            应用只接受这条计划生成的 plan 文件，不会重新 plan。state 在计划之后被改动过，
            就会被判为「计划过期」并要求重跑 —— 否则批的和跑的可能不是同一份。
          </p>
        </div>
      </div>
    </div>
  </template>

  <div v-else class="card tpanel">
    <div class="fs-13 fw-5">没有这条运行记录</div>
  </div>
</template>

<style scoped>
.runhead { margin-bottom: 12px; }
.runhead-title { font-size: 15px; }
.run-dl { grid-template-columns: 82px 1fr; padding: 12px 16px; font-size: 12.5px; }
.planlink { color: var(--brand); cursor: pointer; }
.errtext { color: var(--danger); }
.explain { line-height: 1.7; }
</style>
