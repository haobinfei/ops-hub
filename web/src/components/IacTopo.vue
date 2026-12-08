<script setup>
// 资源拓扑：VPC → 交换机 → 资源 的分层画布。
//
// 纯展示组件：数据由父页拉，这里只负责布局与点击选中。
// 不引第三方图库 —— 结构只有三层，自己算坐标反而更可控（也不用多几百 KB）。
import { computed } from 'vue';
import StateBlock from './StateBlock.vue';

const props = defineProps({
  accounts: { type: Array, default: () => [] },
  account: { type: String, default: '' },
  nodes: { type: Array, default: () => [] },
  edges: { type: Array, default: () => [] },
  summary: { type: Object, default: () => ({}) },
  repairing: { type: String, default: '' },
  loading: { type: Boolean, default: false },
});
const emit = defineEmits(['update:account', 'select', 'discover', 'check', 'refresh']);

const STATUS_META = {
  ok: { cls: 'ok', label: '正常' },
  drifted: { cls: 'warn', label: '漂移' },
  missing: { cls: 'bad', label: '已丢失' },
  unmanaged: { cls: 'idle', label: '未纳管' },
};
const typeLabel = (t) => ({ vpc: 'VPC', vswitch: '交换机', ecs: 'ECS', security_group: '安全组' }[t] || t);

// 状态色不写死 hex：类名映射到 token（.st-* / .sk-*），暗色下自动跟随
const statusCls = (n) => `st-${n?.status || 'unmanaged'}`;
const strokeCls = (n) => `sk-${n?.status || 'unmanaged'}`;
const shortName = (n) => {
  let s = n.name || n.id || '';
  // 没有云侧名字时（例如资源已被删），TF 地址退化成 "module.ecs.alicloud_instance.this"，
  // 去掉 module 前缀和模块名，只留 "alicloud_instance.this" —— 短一些但还能认出是什么
  if (s.startsWith('module.')) {
    const parts = s.split('.');
    s = parts.slice(-2).join('.');
  }
  return s.length > 24 ? s.slice(0, 23) + '…' : s;
};

// ---- 拓扑布局 ----
// 简单的分层布局：VPC 框 → 每个交换机的列 → 列内资源卡片。
const G = { pad: 18, titleH: 24, swW: 240, swGap: 16, nodeH: 56, nodeGap: 8,
  sgH: 26, sgW: 150, sgGap: 10, head: 20 };

const topoSvg = computed(() => {
  const ns = props.nodes || [];
  const groups = [];

  const build = (key, title, vpc, members) => {
    const real = members.filter((n) => n.type !== 'vpc'); // VPC 的 vpc_id 指向自己，必须排除
    const switches = real.filter((n) => n.type === 'vswitch')
      .map((sw) => ({ sw, nodes: real.filter((n) => n.vswitch_id === sw.id && n.type !== 'vswitch') }));
    const sgs = real.filter((n) => n.type === 'security_group');
    const loose = real.filter((n) => n.type !== 'vswitch' && n.type !== 'security_group' && !n.vswitch_id);
    return { key, title, vpc, status: vpc ? vpc.status : 'unmanaged', switches, sgs, loose,
      sgBoxes: {}, nodes: [] };
  };

  for (const vpc of ns.filter((n) => n.type === 'vpc')) {
    groups.push(build(vpc.id, vpc.name || vpc.id, vpc, ns.filter((n) => n.vpc_id === vpc.id)));
  }
  const orphans = ns.filter((n) => n.type !== 'vpc' && !n.vpc_id);
  if (orphans.length) groups.push(build('__orphan__', '无 VPC 归属', null, orphans));

  let y = 0;
  let width = 0;
  const edges = [];

  for (const g of groups) {
    const swH = g.switches.map((sw) => G.head + Math.max(sw.nodes.length, 1) * (G.nodeH + G.nodeGap));
    const looseH = g.loose.length ? G.head + g.loose.length * (G.nodeH + G.nodeGap) : 0;
    const sgRowH = g.sgs.length ? G.sgH + 10 : 0;
    const bodyH = Math.max(swH.length ? Math.max(...swH) : 0, looseH, 10);
    const contentW = g.switches.length
      ? g.switches.length * G.swW + (g.switches.length - 1) * G.swGap
      : G.swW;
    const sgW = g.sgs.length ? g.sgs.length * G.sgW + (g.sgs.length - 1) * G.sgGap : 0;
    g.x = 0; g.y = y;
    g.w = Math.max(contentW, sgW, 240) + G.pad * 2;
    g.h = G.pad * 2 + G.titleH + sgRowH + bodyH;
    width = Math.max(width, g.w);

    // 安全组：VPC 顶部一行
    g.sgs.forEach((sg, i) => {
      g.sgBoxes[sg.id] = {
        x: G.pad + i * (G.sgW + G.sgGap), y: g.y + G.pad + G.titleH, w: G.sgW, h: G.sgH, node: sg,
      };
    });

    const top = g.y + G.pad + G.titleH + sgRowH;
    g.switches.forEach((sw, i) => {
      const x = G.pad + i * (G.swW + G.swGap);
      const h = swH[i];
      sw.box = { x, y: top, w: G.swW, h };
      sw.nodes.forEach((n, j) => {
        const nb = { x: x + 6, y: top + G.head + j * (G.nodeH + G.nodeGap), w: G.swW - 12, h: G.nodeH, node: n };
        g.nodes.push(nb);
        (n.security_group_ids || []).forEach((sgID) => {
          const sb = g.sgBoxes[sgID];
          if (sb) edges.push({ x1: nb.x + nb.w / 2, y1: nb.y, x2: sb.x + sb.w / 2, y2: sb.y + sb.h });
        });
      });
    });

    // 没有交换机归属的资源（例如被删掉的实例、或未建交换机的资源）
    if (g.loose.length) {
      g.loose.forEach((n, j) => {
        const nb = { x: G.pad, y: top + G.head + j * (G.nodeH + G.nodeGap), w: G.swW, h: G.nodeH, node: n };
        g.nodes.push(nb);
      });
    }
    y = g.y + g.h + 14;
  }

  return { width: width || 400, height: y || 200, groups, edges };
});
</script>

<template>
  <div class="card">
    <div class="topobar">
      <select class="sel topoacct" :value="account" @change="emit('update:account', $event.target.value)">
        <option value="">选择云账号</option>
        <option v-for="a in accounts" :key="a.id" :value="a.id">{{ a.name }}</option>
      </select>
      <span class="pill ok">正常 {{ summary.ok || 0 }}</span>
      <span class="pill warn">漂移 {{ summary.drifted || 0 }}</span>
      <span class="pill bad">已丢失 {{ summary.missing || 0 }}</span>
      <span class="pill idle">未纳管 {{ summary.unmanaged || 0 }}</span>
      <button class="btn ghost sm" @click="emit('discover')">扫描目录</button>
      <button class="btn sm" @click="emit('check')">立即检测</button>
      <button class="btn ghost sm" @click="emit('refresh')">刷新</button>
      <span class="tiny dim">虚线 = 安全组归属；点卡片看详情，修复在详情里</span>
    </div>

    <StateBlock v-if="loading" kind="loading" variant="card" :rows="3" />
    <StateBlock
      v-else-if="!nodes.length" kind="empty" title="还没有资源数据"
      desc="先去「云账号」点一次「立即同步」采集清单，这里才有拓扑可看。"
    />

    <div v-else class="ovauto">
      <svg :viewBox="`0 0 ${topoSvg.width} ${topoSvg.height}`" :width="topoSvg.width"
           :height="topoSvg.height" class="topo">
        <g v-for="g in topoSvg.groups" :key="g.key">
          <rect :x="g.x" :y="g.y" :width="g.w" :height="g.h" rx="10" class="grp"
                :class="{ dash: !g.vpc }" />
          <text :x="g.x + 14" :y="g.y + 17" font-size="12.5" font-weight="600" class="ttl"
                :class="{ link: !!g.vpc }"
                @click="g.vpc ? emit('select', g.vpc) : null">
            {{ g.title }}
          </text>
          <text :x="g.x + g.w - 14" :y="g.y + 17" text-anchor="end" font-size="11"
                :class="'st-' + (g.status || 'unmanaged')">
            {{ (STATUS_META[g.status] || {}).label || '' }}
          </text>

          <!-- 安全组：VPC 顶部一行 -->
          <g v-for="sg in g.sgs" :key="sg.id" class="clickable" @click="emit('select', sg)">
            <rect :x="g.sgBoxes[sg.id].x" :y="g.sgBoxes[sg.id].y"
                  :width="g.sgBoxes[sg.id].w" :height="G.sgH" rx="6" class="box"
                  :class="strokeCls(sg)" />
            <text :x="g.sgBoxes[sg.id].x + 9" :y="g.sgBoxes[sg.id].y + 17" font-size="11" class="cap">
              安全组 · {{ shortName(sg) }}
              <title>{{ sg.name }}（{{ sg.id }}）</title>
            </text>
          </g>

          <!-- 交换机框 -->
          <g v-for="sw in g.switches" :key="sw.sw.id" class="clickable" @click="emit('select', sw.sw)">
            <rect :x="sw.box.x" :y="sw.box.y" :width="sw.box.w" :height="sw.box.h" rx="8"
                  class="box" :class="strokeCls(sw.sw)" stroke-opacity="0.45" />
            <text :x="sw.box.x + 10" :y="sw.box.y + 14" font-size="11" class="cap">
              交换机 · {{ shortName(sw.sw) }}
              <title>{{ sw.sw.name }}（{{ sw.sw.id }}）</title>
            </text>
            <text v-if="!sw.nodes.length" :x="sw.box.x + 10" :y="sw.box.y + 36" font-size="10.5" class="cap2">
              暂无纳管资源
            </text>
          </g>

          <!-- 资源卡片 -->
          <g v-for="b in g.nodes" :key="b.node.id" class="clickable" @click="emit('select', b.node)">
            <rect :x="b.x" :y="b.y" :width="b.w" :height="b.h" rx="7" class="box"
                  :class="strokeCls(b.node)" stroke-width="1.2" />
            <circle :cx="b.x + 12" :cy="b.y + 15" r="3.5" :class="statusCls(b.node)" />
            <text :x="b.x + 21" :y="b.y + 19" font-size="11.5" class="ttl">
              {{ shortName(b.node) }}
              <title>{{ b.node.name || b.node.id }}{{ b.node.address ? ' · ' + b.node.address : '' }}</title>
            </text>
            <text :x="b.x + 12" :y="b.y + 36" font-size="10.5" class="cap2">
              {{ typeLabel(b.node.type) }} · {{ (STATUS_META[b.node.status] || {}).label }}
              <template v-if="b.node.security_group_ids && b.node.security_group_ids.length">
                · 安全组 {{ b.node.security_group_ids.length }}
              </template>
              <template v-else-if="b.node.workspace">
                · {{ b.node.workspace }}
              </template>
            </text>
            <text v-if="repairing === b.node.id" :x="b.x + b.w - 10" :y="b.y + 19" text-anchor="end"
                  font-size="10" class="st-warn">提交中…</text>
          </g>
        </g>

        <line v-for="(e, i) in topoSvg.edges" :key="'e' + i" :x1="e.x1" :y1="e.y1" :x2="e.x2" :y2="e.y2"
              class="edge" stroke-width="1" stroke-dasharray="3 3" />
      </svg>
    </div>
  </div>

  <p class="tiny dim mt-10">
    结构：VPC → 交换机 → 资源；虚线是安全组归属。
    未纳管 = 云端有、state 里没有，只能 import 或删除；已丢失 = state 里有、云端没有（被删或被抢占式回收）。
  </p>
</template>

<style scoped>
.topobar { display: flex; gap: 10px; align-items: center; margin-bottom: 12px; flex-wrap: wrap; }
.topoacct { width: 180px; }
.topo .link { cursor: pointer; }
</style>
