<script setup>
import { computed } from 'vue';
const props = defineProps({ risk: { type: String, default: 'low' } });
const MAP = { low: ['low', '低'], mid: ['mid', '中'], high: ['high', '高'] };
const v = computed(() => MAP[props.risk] || MAP.low);
</script>

<template>
  <span class="risk" :class="'risk-' + v[0]">{{ v[1] }}</span>
</template>
