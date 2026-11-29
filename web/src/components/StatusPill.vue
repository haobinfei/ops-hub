<script setup>
import { computed } from 'vue';
import { STATE_META } from '../data/mock';

const props = defineProps({ state: { type: String, required: true } });
const meta = computed(() => STATE_META[props.state] || { cls: 'idle', label: props.state });
</script>

<template>
  <span class="pill" :class="meta.cls">{{ meta.label }}</span>
</template>
