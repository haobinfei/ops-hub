<script setup>
import { computed } from 'vue';
import { useRoute } from 'vue-router';
import Icon from './Icon.vue';
import { store, can } from '../lib/store';
import { DOMAINS, GROUPS, domainOfPath } from '../domains';

const route = useRoute();
const current = computed(() => domainOfPath(route.path).key);

// 分组与可见性全部由注册表推导：加一个域只改 domains.js
const groups = computed(() =>
  GROUPS.map((g) => ({
    ...g,
    items: DOMAINS.filter((d) => d.group === g.key && can(d.cap)),
  })).filter((g) => g.items.length),
);

function badge(d) {
  if (d.badge === 'approvals') return store.approvals.filter((a) => can(a.cap)).length;
  if (d.key === 'alert') return can('alert:read') ? 2 : 0;
  return store.approvals.filter((a) => can(a.cap) && a.domain === d.key).length;
}
</script>

<template>
  <nav class="sidenav">
    <template v-for="g in groups" :key="g.key">
      <div class="navgrp">{{ g.name }}</div>
      <RouterLink
        v-for="d in g.items"
        :key="d.key"
        :to="d.path"
        class="nav-item"
        :class="{ active: current === d.key }"
      >
        <Icon :name="d.icon" /><span>{{ d.name }}</span>
        <span v-if="badge(d)" class="nav-badge" :class="{ hot: d.key === 'alert' }">{{ badge(d) }}</span>
      </RouterLink>
    </template>
  </nav>
</template>
