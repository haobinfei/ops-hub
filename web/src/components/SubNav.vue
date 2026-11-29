<script setup>
defineProps({
  site: { type: String, required: true },
  pages: { type: Array, required: true },
  current: { type: String, required: true },
});
</script>

<template>
  <div class="subnav">
    <RouterLink
      v-for="p in pages"
      :key="p.k"
      :to="`/${site}/${p.k}`"
      class="subitem"
      :class="{ on: p.k === current }"
    >
      {{ p.n }}<span v-if="!p.done" class="tb">待建</span>
    </RouterLink>
  </div>
</template>
