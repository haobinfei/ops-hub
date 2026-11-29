<script setup>
defineProps({ page: { type: Object, required: true } });
</script>

<template>
  <div class="card tpanel">
    <div style="display:flex;align-items:center;gap:8px">
      <span class="dtag">待建</span>
      <span style="font-size:13px;font-weight:500">{{ page.n }}</span>
    </div>
    <p class="tiny" style="margin-top:8px">这一页还不在原型里。按现在的设计，它至少要包含：</p>
    <ul class="tlist">
      <li v-for="(line, i) in page.d || []" :key="i">{{ line }}</li>
    </ul>
    <div class="thint">先定这一页的字段和判定标准，再动手做 UI —— 否则做出来还要返工。</div>
  </div>
</template>
