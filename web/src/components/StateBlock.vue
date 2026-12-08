<script setup>
/**
 * 统一三态：加载（骨架）/ 空 / 错误 / 无权限。
 * 页面不再各自实现，避免「…」占位和只显示一行灰字。
 * 无权限态不给重试按钮——重试不会让它变得可见。
 */
import Icon from './Icon.vue';

const props = defineProps({
  kind: { type: String, required: true },      // loading | empty | error | noperm
  title: { type: String, default: '' },
  desc: { type: String, default: '' },
  variant: { type: String, default: 'row' },   // 骨架形态：row | table | card
  rows: { type: Number, default: 3 },
});

const META = {
  empty: { icon: 'inbox', title: '这里还没有内容' },
  error: { icon: 'alert', title: '加载失败' },
  noperm: { icon: 'lock', title: '当前身份没有查看权限' },
};
const meta = () => META[props.kind] || META.empty;
</script>

<template>
  <div v-if="kind === 'loading'" aria-busy="true" aria-live="polite">
    <template v-if="variant === 'card'">
      <div v-for="i in rows" :key="i" class="sk-card">
        <div class="sk sk-line w40"></div>
        <div class="sk sk-line"></div>
      </div>
    </template>
    <template v-else>
      <div v-for="i in rows" :key="i" class="sk-row">
        <div class="sk sk-dot"></div>
        <div class="sk-col">
          <div class="sk sk-line"></div>
          <div class="sk sk-line w40"></div>
        </div>
      </div>
    </template>
  </div>

  <div v-else class="state" :class="`is-${kind}`">
    <Icon :name="meta().icon" :size="22" />
    <div class="st">{{ title || meta().title }}</div>
    <div v-if="desc" class="sd">{{ desc }}</div>
    <div v-if="$slots.default" class="sa"><slot /></div>
  </div>
</template>
