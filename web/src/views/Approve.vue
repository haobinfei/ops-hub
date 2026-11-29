<script setup>
import { computed, onMounted, watch } from 'vue';
import { useRoute } from 'vue-router';
import PageHead from '../components/PageHead.vue';
import RiskChip from '../components/RiskChip.vue';
import { store, can, toast, loadApprovals } from '../lib/store';
import { api } from '../lib/api';

const route = useRoute();
const list = computed(() => store.approvals.filter((a) => can(a.cap)));

watch(
  () => route.params.id,
  (id) => { if (id) store.drawerId = id; },
  { immediate: true },
);

onMounted(() => { store.picked = []; loadApprovals().catch(() => {}); });

function togglePick(id, on) {
  store.picked = on ? [...new Set([...store.picked, id])] : store.picked.filter((x) => x !== id);
}

async function batch() {
  const ids = [...store.picked];
  if (!ids.length) return;
  let ok = 0;
  for (const id of ids) {
    try {
      await api.decideApproval(id, 'approve', '');
      ok += 1;
    } catch (e) {
      toast(`${id} 失败：${e.message}`);
    }
  }
  store.picked = [];
  await loadApprovals().catch(() => {});
  toast(`已批量通过 ${ok} 项`);
}

function open(id) {
  store.drawerId = id;
}
</script>

<template>
  <div class="page">
    <PageHead title="审批" sub="跨 4 个域的待决策，一处收口">
      <span class="tiny">高风险逐个 · 低风险可批量</span>
    </PageHead>

    <div v-if="!list.length" class="card tpanel">
      <div style="font-size:13px;font-weight:500">没有待你决策的单子</div>
      <p class="tiny" style="margin-top:6px">列表按能力清单过滤。当前身份没有 job:approve / release:approve / asset:write 中的任何一项。</p>
      <div class="thint">审批人由模板声明（比如 pg-owner）解析出来，不是发起人手挑的。</div>
    </div>

    <template v-else>
      <div v-if="store.picked.length" class="batchbar">
        已选 <b>{{ store.picked.length }}</b> 项（均为非高风险）
        <div class="sb2">
          <button class="btn ghost sm" @click="store.picked = []">取消选择</button>
          <button class="btn sm" @click="batch">批量通过</button>
        </div>
      </div>

      <div class="card">
        <table>
          <thead>
            <tr><th></th><th>域</th><th>对象</th><th>风险</th><th>影响面</th><th>等待</th><th>申请人</th></tr>
          </thead>
          <tbody>
            <tr
              v-for="a in list"
              :key="a.id"
              :class="{ picked: store.picked.includes(a.id) }"
              style="cursor:pointer"
              @click="open(a.id)"
            >
              <td style="width:30px" @click.stop>
                <span v-if="a.risk === 'high'" class="tiny" title="高风险不可批量">—</span>
                <input
                  v-else
                  type="checkbox"
                  class="selbox"
                  :checked="store.picked.includes(a.id)"
                  @change="togglePick(a.id, $event.target.checked)"
                />
              </td>
              <td><span class="dtag">{{ a.d }}</span></td>
              <td>
                <div class="cell-main">{{ a.t }}</div>
                <div class="cell-sub mono">{{ a.id }}</div>
              </td>
              <td><RiskChip :risk="a.risk" /></td>
              <td class="dim"><div class="appimp" :title="a.impact">{{ a.impact }}</div></td>
              <td :class="a.wait > a.sla ? '' : 'dim'" :style="a.wait > a.sla ? 'color:var(--danger)' : ''">
                {{ a.wait }} 分钟
              </td>
              <td class="dim">{{ a.by }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <p class="tiny" style="margin-top:10px">点一行看参数快照与同类历史 —— 只有需要深挖时才跳去站点。</p>
    </template>
  </div>
</template>
