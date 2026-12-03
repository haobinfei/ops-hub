<script setup>
const PATHS = {
  home: '<path d="M2.8 7.2 8 3.2l5.2 4v5.3a1 1 0 0 1-1 1H3.8a1 1 0 0 1-1-1z"/>',
  bell: '<path d="M4 6.9a4 4 0 0 1 8 0c0 2.5.7 3.4 1.1 3.8H2.9C3.3 10.3 4 9.4 4 6.9z"/><path d="M6.5 12.4a1.6 1.6 0 0 0 3 0"/>',
  terminal: '<rect x="2.6" y="3.2" width="10.8" height="9.6" rx="1.4"/><path d="M5.2 6.4 6.8 8l-1.6 1.6M8.8 9.8h2"/>',
  rocket: '<path d="M8 2.4 12.6 6 8 9.6 3.4 6z"/><path d="M3.4 9.6 8 13.2l4.6-3.6"/>',
  server: '<rect x="2.8" y="3.4" width="10.4" height="3.6" rx="1"/><rect x="2.8" y="9" width="10.4" height="3.6" rx="1"/><circle cx="5" cy="5.2" r=".55"/><circle cx="5" cy="10.8" r=".55"/>',
  users: '<circle cx="6" cy="5.6" r="2.2"/><path d="M2.4 12.4c0-2 1.6-3.4 3.6-3.4s3.6 1.4 3.6 3.4"/><path d="M10.6 4.2a2.2 2.2 0 0 1 0 4.2"/><path d="M12 12.4c0-1.4-.5-2.5-1.5-3.1"/>',
  shield: '<path d="M8 2.4 13 4.1v4.2c0 2.6-1.9 4.4-5 5.3-3.1-.9-5-2.7-5-5.3V4.1z"/><path d="M5.9 8.1 7.4 9.6l2.9-2.9"/>',
  inbox: '<path d="M2.8 9.4 4.5 3.6h7l1.7 5.8v2.5a1 1 0 0 1-1 1H3.8a1 1 0 0 1-1-1z"/><path d="M2.8 9.4h3l.8 1.5h2.8l.8-1.5h3"/>',
  search: '<circle cx="7" cy="7" r="4.2"/><path d="M10.2 10.2 13.4 13.4"/>',
  ticket: '<path d="M2.8 4.6h10.4v2.2a1.4 1.4 0 0 0 0 2.8v2.2H2.8V8.9a1.4 1.4 0 0 0 0-2.8z"/><path d="M8 6v4"/>',
  layers: '<path d="M8 2.6 13.8 5.5 8 8.4 2.2 5.5 8 2.6Z"/><path d="M2.2 8.2 8 11.1l5.8-2.9"/><path d="M2.2 10.9 8 13.8l5.8-2.9"/>',
  cloud: '<path d="M4.7 12.2a2.7 2.7 0 0 1-.3-5.4 3.7 3.7 0 0 1 7.1-.6 2.5 2.5 0 0 1 .4 5z"/>',
  'git-branch': '<circle cx="5" cy="3.4" r="1.4"/><circle cx="5" cy="12.6" r="1.4"/><circle cx="11.6" cy="6.4" r="1.4"/><path d="M5 4.8v6.4M5 8c0-1 2.4-1.6 5.2-1.6"/><path d="M11.6 6.4v3"/>',
};
defineProps({ name: { type: String, required: true }, size: { type: Number, default: 15 } });
</script>

<template>
  <svg :width="size" :height="size" viewBox="0 0 16 16" fill="none" stroke="currentColor"
       stroke-width="1.4" stroke-linecap="round" stroke-linejoin="round" v-html="PATHS[name]" />
</template>
