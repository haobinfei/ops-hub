<script setup>
import { computed, ref } from 'vue';
import { useRouter } from 'vue-router';
import RiskChip from './RiskChip.vue';
import { store, toast, loadApprovals } from '../lib/store';
import { api } from '../lib/api';

const router = useRouter();
const note = ref('');

const a = computed(() => store.approvals.find((x) => x.id === store.drawerId) || null);
const rate = computed(() => (a.value ? Math.round((a.value.hist.ok / a.value.hist.n) * 100) : 0));

function close() {
  store.drawerId = null;
  note.value = '';
  if (router.currentRoute.value.params.id) router.replace('/approve');
}

const busy = ref(false);

async function decide(ok) {
  if (!a.value || busy.value) return;
  if (!ok && note.value.trim().length < 4) {
    toast('驳回要写清原因，至少 4 个字');
    return;
  }
  const id = a.value.id;
  const by = a.value.by;
  busy.value = true;
  try {
    const res = await api.decideApproval(id, ok ? 'approve' : 'reject', note.value.trim());
    store.picked = store.picked.filter((x) => x !== id);
    await loadApprovals().catch(() => {});
    if (!ok) {
      close();
      toast(`已驳回 ${id}`);
      return;
    }
    // 双人审批：第一票之后单据还在待决策里，不能告诉用户「已经通过了」
    if (res && res.status === 'pending') {
      toast(`已记录你的票（${res.got}/${res.required}），还需要其他人批`);
      return;
    }
    close();
    toast(`已通过 ${id}，${by} 会收到通知`);
  } catch (e) {
    toast(e.message || '处理失败');
  } finally {
    busy.value = false;
  }
}

function jump() {
  const go = a.value?.go;
  close();
  if (go) router.push(go);
}
</script>

<template>
  <div v-if="a" class="dr-bg" @click="close" />
  <aside v-if="a" class="drawer" @click.stop>
    <header>
      <div style="display:flex;align-items:center;gap:8px;margin-bottom:5px">
        <span class="dtag">{{ a.d }}</span>
        <RiskChip :risk="a.risk" />
        <span class="tiny mono">{{ a.id }}</span>
      </div>
      <h2>{{ a.t }}</h2>
      <p>{{ a.by }} 发起 · 已等 {{ a.wait }} 分钟 · SLA {{ a.sla }} 分钟</p>
    </header>

    <div class="dbody">
      <div class="dsec">
        <h3>申请原因</h3>
        <div style="font-size:12.5px;line-height:1.7">{{ a.reason }}</div>
      </div>

      <div class="dsec">
        <h3>参数快照<span class="tiny">高亮项与默认值不同</span></h3>
        <table class="ptab">
          <tbody>
            <tr v-for="p in a.params" :key="p.k" :class="{ chg: p.v !== p.def }">
              <td>{{ p.k }}</td>
              <td class="mono">
                {{ p.v }}
                <span v-if="p.v !== p.def" class="chgmark">默认 {{ p.def }}</span>
              </td>
            </tr>
          </tbody>
        </table>
      </div>

      <div v-if="a.required > 1" class="dsec">
        <h3>双人审批<span class="tiny">{{ a.got }} / {{ a.required }} 人已批</span></h3>
        <div v-for="d in a.decisions" :key="d.by" class="tiny" style="line-height:1.9">
          · {{ d.by }} {{ d.decision === 'approve' ? '通过' : '驳回' }}
          <span v-if="d.comment">：{{ d.comment }}</span>
        </div>
        <div v-if="!a.decisions?.length" class="tiny">还没有人批。同一个人不能占两个名额。</div>
      </div>

      <div class="dsec">
        <h3>影响面</h3>
        <div class="dnote" :class="a.risk === 'high' ? 'warn' : 'ok'">{{ a.impact }}</div>
      </div>

      <div v-if="a.hist" class="dsec">
        <h3>同类历史</h3>
        <div class="hstats">
          <div><b>{{ a.hist.ok }}/{{ a.hist.n }}</b>成功</div>
          <div><b>{{ rate }}%</b>成功率</div>
          <div><b>{{ a.hist.avg }}</b>平均耗时</div>
        </div>
        <p class="tiny" style="margin-top:8px">{{ a.hist.note }}</p>
      </div>

      <div class="dsec">
        <h3>审批意见<span class="tiny">驳回必填，至少 4 个字</span></h3>
        <textarea v-model="note" placeholder="写清判断依据，会进入审计" />
      </div>
    </div>

    <footer>
      <button v-if="a.go" class="btn ghost sm" @click="jump">去{{ a.d }}站看</button>
      <div class="right">
        <button class="btn ghost sm" @click="decide(false)">驳回</button>
        <button class="btn sm" @click="decide(true)">通过</button>
      </div>
    </footer>
  </aside>
</template>
