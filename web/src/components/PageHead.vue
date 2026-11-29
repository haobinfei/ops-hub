<script setup>
defineProps({ title: { type: String, required: true }, sub: { type: String, default: '' } });
</script>

<template>
  <div class="pagehead">
    <div class="t1">
      <h1>{{ title }}</h1>
      <p v-if="sub">{{ sub }}</p>
    </div>
    <div class="acts"><slot /></div>
  </div>
</template>
