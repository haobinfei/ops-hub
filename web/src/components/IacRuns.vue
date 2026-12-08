<script setup>
// 运行记录列表：事件流，不是操作台。这里只描述「发生过什么」。
// 点一行进详情（IacRunDetail），这里不做任何写操作。
import { computed, onMounted, ref } from 'vue';
import { useRouter } from 'vue-router';
import StateBlock from './StateBlock.vue';
import StatusPill from './StatusPill.vue';
import IacRunDetail from './IacRunDetail.vue';
import { ds } from '../lib/datasource';

defineProps({
  workspaces: { type: Array, default: () => [] },
  runId: { type: String, default: '' },
});

const router = useRouter();

const runs = ref([]);
const runWs = ref('');
const loading = ref(false);
const err = ref('');
const showSuperseded = ref(false);

const KIND = { plan: '计划', apply: '应用', destroy: '销毁', drift: '漂移检测', repair: '修复漂移', import: '导入' };
const TRIGGER = { manual: '手动', schedule: '定时', repair: '修复后复核', mr: 'MR', retry: '重试' };

// 默认隐藏「已被取代」的计划：它们不可能再被应用，留着只会让人以为有一堆活。
const shownRuns = computed(() =>
  showSuperseded.value ? runs.value : runs.value.filter((r) => r.state !== 'superseded')
);
const supersededCount = computed(() => runs.value.filter((r) => r.state === 'superseded').length);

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

async function refresh() {
  loading.value = true;
  err.value = '';
  try {
    runs.value = await ds.iacRuns(runWs.value);
  } catch (e) {
    err.value = e.message || '加载失败';
  } finally {
    loading.value = false;
  }
}

onMounted(refresh);

// 详情自己取数：列表页只负责「谁点进来」和返回
defineExpose({ refresh });
</script>

<template>
  <template v-if="runId">
    <span class="backlink" @click="router.push('/iac/runs')">← 返回运行记录</span>
    <IacRunDetail :run-id="runId" />
  </template>

  <template v-else>
    <div class="filterbar">
      <span class="lbl">工作区</span>
      <select v-model="runWs" @change="refresh">
        <option value="">全部</option>
        <option v-for="w in workspaces" :key="w.id" :value="w.id">{{ w.name }}</option>
      </select>
      <span class="cnt">共 {{ shownRuns.length }} 条</span>
    </div>

    <div v-if="err" class="card">
      <StateBlock kind="error" title="运行记录加载失败" :desc="err">
        <button class="btn ghost sm" @click="refresh">重试</button>
      </StateBlock>
    </div>

    <div v-else class="card">
      <table>
        <thead>
          <tr>
            <th style="width:130px">
              时间
              <span v-if="supersededCount" class="tiny dim superseded-toggle"
                    @click.stop="showSuperseded = !showSuperseded">
                {{ showSuperseded ? '隐藏' : '显示' }}{{ supersededCount }}条已取代
              </span>
            </th>
            <th>目录</th>
            <th style="width:80px">事件</th>
            <th style="width:80px">触发</th>
            <th style="width:90px">状态</th>
            <th style="width:110px">变更</th>
            <th style="width:78px">提交</th>
            <th style="width:74px">发起人</th>
            <th style="width:64px">耗时</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="r in shownRuns" :key="r.id" class="clickable" @click="router.push(`/iac/runs/${r.id}`)">
            <td class="mono tiny">{{ when(r.created_at) }}</td>
            <td class="mono">{{ r.workspace_name }}</td>
            <td class="dim">{{ KIND[r.kind] || r.kind }}</td>
            <td class="dim tiny">{{ TRIGGER[r.trigger] || r.trigger || '—' }}</td>
            <td><StatusPill :state="r.state" /></td>
            <td class="mono tiny">
              <span class="c-ok">+{{ r.add_count }}</span>
              <span class="mx-1">~{{ r.change_count }}</span>
              <span class="c-bad">-{{ r.destroy_count }}</span>
            </td>
            <td class="mono tiny">{{ r.commit_sha ? r.commit_sha.slice(0, 7) : '—' }}</td>
            <td class="dim tiny">{{ r.requested_by || '—' }}</td>
            <td class="mono tiny dim">{{ dur(r) }}</td>
          </tr>
          <tr v-if="loading">
            <td colspan="9"><StateBlock kind="loading" :rows="4" /></td>
          </tr>
          <tr v-else-if="!shownRuns.length">
            <td colspan="9">
              <StateBlock
                kind="empty" title="还没有运行记录"
                desc="定时漂移检测或平台修复完成后，事件会出现在这里。"
              />
            </td>
          </tr>
        </tbody>
      </table>
    </div>
  </template>
</template>

<style scoped>
.superseded-toggle { cursor: pointer; margin-left: 6px; }
</style>
