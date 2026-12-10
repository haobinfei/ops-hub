<script setup>
import { computed } from 'vue';

// 重启类告警的汇总展示（PRD 02 · US-204）。
//
// 为什么做成组件而不是在两个页面各写一份：工单页与实例页都要显示这块，
// 而"次数怎么念、窗口怎么写、分布怎么画"一旦有两份实现，两页就会给出
// 两种说法（工单页说"7 次"、实例页说"9 次"，因为一个忘了去重）。
// 判据与数字全部由后端下发（ticket.RestartView），这里只负责**措辞与画法**。
const props = defineProps({
  // restart 为 null/undefined 时整个组件不渲染 —— 不是重启类故障时
  // 后端不会下发这个字段，此时不该显示"0 次"（那会被读成"查过了确实没重启"）。
  restart: { type: Object, default: null },
  // compact：工单页空间紧，只在实例页显示完整说明。
  compact: { type: Boolean, default: false },
});

const r = computed(() => props.restart);

// 分档的中文说法。tier 由 faulttree.Notify 下发（ticket|evidence），
// 这里只做翻译 —— 不在前端重新判断"多少次算严重"（那是第二套阈值）。
const tierText = computed(() => {
  if (!r.value) return '';
  if (r.value.tier === 'evidence') return '按当前窗口只会做证据，不建单';
  if (r.value.severity) return `按当前窗口会建 ${r.value.severity} 单`;
  return '按当前窗口会建单，按规则严重度';
});

const tierCls = computed(() => {
  if (!r.value) return 'idle';
  if (r.value.severity === 'S1') return 'bad';
  if (r.value.tier === 'evidence') return 'idle';
  return 'warn';
});

// 时间分布：把相邻间隔画成一组竖条。高度按最大间隔归一化 ——
// 用绝对像素的话，一次"每 3 分钟一下"的抖动在图上会全部顶格、看不出疏密。
const maxInterval = computed(() => {
  const xs = r.value?.interval_seconds || [];
  return xs.length ? Math.max(...xs, 1) : 1;
});

function barHeight(sec) {
  // 4px 是"有这一间隔"的最矮可见高度：间隔为 0 时也要看得出发生了两次
  return `${Math.max(4, Math.round((sec / maxInterval.value) * 28))}px`;
}

const windowText = computed(() => {
  const s = r.value?.window_seconds || 0;
  if (s % 60 === 0) return `${s / 60} 分钟`;
  return `${s} 秒`;
});

const lastText = computed(() => {
  const t = r.value?.last_at;
  if (!t) return '';
  const d = new Date(t);
  if (Number.isNaN(d.getTime())) return '';
  const mins = Math.floor((Date.now() - d.getTime()) / 60000);
  if (mins < 1) return '刚刚';
  if (mins < 60) return `${mins} 分钟前`;
  const hours = Math.floor(mins / 60);
  if (hours < 24) return `${hours} 小时前`;
  return d.toLocaleString();
});
</script>

<template>
  <div v-if="r" class="dsec">
    <h3>
      重启次数
      <span class="tiny">近 {{ windowText }}内的触发次数与分布</span>
    </h3>

    <div class="inline">
      <span class="pill" :class="r.severity === 'S1' ? 'bad' : 'warn'">
        {{ r.count }} 次
      </span>
      <span class="pill" :class="tierCls">{{ tierText }}</span>
      <span v-if="r.oom_count" class="pill bad">其中 OOM {{ r.oom_count }} 次</span>
      <span v-if="lastText" class="tiny dim">最后一次 {{ lastText }}</span>
    </div>

    <!-- 时间分布：每一根竖条 = 相邻两次重启的间隔，越高越疏。
         密集爆发（都在底部）与零星复发（有高条）一眼可分。 -->
    <div v-if="(r.interval_seconds || []).length" class="rbar" :title="`相邻两次重启的间隔：${(r.interval_seconds || []).join('s, ')}s`">
      <span
        v-for="(sec, i) in r.interval_seconds"
        :key="i"
        class="rbar-i"
        :style="{ height: barHeight(sec) }"
      />
    </div>

    <p class="tiny">
      {{ r.reason }}
    </p>
    <!-- 计数口径必须写明，否则同一个数会被读成两件事：
         它数的是"触发了几次"（引擎边沿触发，每条 firing 就是一次真的起来），
         而不是规则报出来的那个触发值 —— 后者在 `restarts_total > 0` 这类
         规则里是累计计数器，拿它当次数会差出一个数量级。 -->
    <p class="tiny dim">
      次数按「告警触发了多少次」统计（引擎边沿触发），不是规则报出的触发值。
      <template v-if="r.max_value">窗口内最大触发值 {{ r.max_value }}，仅供量级参考。</template>
      <template v-if="r.truncated"> 明细已截断，次数仍为完整计数。</template>
    </p>
    <p v-if="!compact" class="tiny dim">
      分档是按**当前**窗口重算的，不是建单那一刻的判定 —— 早先那几次可能已经滑出窗口。
    </p>
  </div>
</template>

<style scoped>
/* 时间分布：一根竖条 = 相邻两次重启的间隔，越高越疏。
   align-items:flex-end 让所有条从底部对齐，密集与稀疏的对比才看得出来。 */
.rbar {
  display: flex;
  align-items: flex-end;
  gap: 3px;
  height: 30px;
  margin: 6px 0 6px;
  padding-bottom: 2px;
  border-bottom: 1px solid var(--divider);
}
.rbar-i {
  flex: 0 0 3px;
  background: var(--warn);
  border-radius: 1px 1px 0 0;
  min-height: 4px;
}
</style>
