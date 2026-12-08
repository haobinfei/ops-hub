<script setup>
// 拓扑节点详情：右侧弹窗。
//
// 纯展示 + 一个「修复」动作（由父页决定怎么提交）。
// 修复从详情里发起，是为了避免「点一下卡片就改了生产」。
import { computed } from 'vue';
import { useEsc } from '../lib/useEsc';

const props = defineProps({
  node: { type: Object, required: true },
  nodes: { type: Array, default: () => [] },
  repairing: { type: String, default: '' },
});
const emit = defineEmits(['close', 'repair']);

const STATUS_META = {
  ok: { cls: 'ok', label: '正常' },
  drifted: { cls: 'warn', label: '漂移' },
  missing: { cls: 'bad', label: '已丢失' },
  unmanaged: { cls: 'idle', label: '未纳管' },
};
const statusOf = (n) => STATUS_META[n?.status] || { cls: 'idle', label: n?.status };
const typeLabel = (t) => ({ vpc: 'VPC', vswitch: '交换机', ecs: 'ECS', security_group: '安全组' }[t] || t);

const ATTR_LABEL = {
  private_ip: '私网 IP', public_ip: '公网 IP', instance_type: '规格',
  zone: '可用区', availability_zone: '可用区', status: '云侧状态',
  cidr: '网段', description: '描述', charge_type: '计费方式', spot_strategy: '抢占策略',
  engine: '引擎', engine_version: '引擎版本',
};

// 安全组「关联了几台机器」：从节点关系里数，不额外查云
const sgMembers = computed(() => {
  const n = props.node;
  if (!n || n.type !== 'security_group') return 0;
  return (props.nodes || []).filter((x) => (x.security_group_ids || []).includes(n.id)).length;
});

const fmtAttr = (v) => {
  if (v === null || v === undefined || v === '') return '—';
  if (typeof v === 'object') {
    // tags 这类字典按 k=v 展示，比 JSON 好读
    return Object.entries(v).map(([k, x]) => `${k}=${x}`).join('  ');
  }
  return String(v);
};

// 组件挂载即弹窗打开，卸载即关闭：Esc 由自己接管（不能依赖父页的状态）
useEsc(() => true, () => emit('close'));
</script>

<template>
  <div class="modal-bg" @click.self="emit('close')">
    <div class="modal mid" role="dialog" aria-modal="true">
      <div class="inline">
        <span class="pill" :class="statusOf(node).cls">{{ statusOf(node).label }}</span>
        <span class="tiny dim">{{ typeLabel(node.type) }}</span>
      </div>
      <h3 class="mono nodename">{{ node.name || node.id }}</h3>
      <div class="tiny mono dim">{{ node.id }}</div>

      <table class="nodetbl">
        <tbody>
          <tr v-if="node.vpc_id && node.type !== 'vpc'"><td class="dim kv">VPC</td><td class="mono tiny">{{ node.vpc_id }}</td></tr>
          <tr v-if="node.vswitch_id && node.type !== 'vswitch'"><td class="dim">交换机</td><td class="mono tiny">{{ node.vswitch_id }}</td></tr>
          <tr v-if="node.type === 'ecs'">
            <td class="dim">安全组</td>
            <td class="mono tiny">
              {{ node.security_group_ids && node.security_group_ids.length ? node.security_group_ids.join('、') : '—' }}
            </td>
          </tr>
          <tr v-if="node.type === 'security_group'">
            <td class="dim">关联实例</td><td class="mono tiny">{{ sgMembers }} 台</td>
          </tr>
          <tr v-if="node.workspace"><td class="dim">所属目录</td><td class="mono tiny">{{ node.workspace }}</td></tr>
          <tr v-if="node.address"><td class="dim">IaC 地址</td><td class="mono tiny">{{ node.address }}</td></tr>
          <tr v-for="(v, k) in (node.attrs || {})" v-show="k !== 'rules'" :key="k">
            <td class="dim">{{ ATTR_LABEL[k] || k }}</td>
            <td class="mono tiny">{{ fmtAttr(v) }}</td>
          </tr>
        </tbody>
      </table>

      <div v-if="node.attrs && node.attrs.rules && node.attrs.rules.length" class="rules">
        <div class="tiny dim mb-6">
          安全组规则（{{ node.attrs.rules.length }} 条，来自云侧实时读取）
        </div>
        <table>
          <thead>
            <tr>
              <th style="width:56px">方向</th>
              <th style="width:60px">协议</th>
              <th style="width:92px">端口</th>
              <th>来源 / 目标</th>
              <th style="width:66px">策略</th>
              <th style="width:56px">优先级</th>
            </tr>
          </thead>
          <tbody>
            <tr v-for="(r, i) in node.attrs.rules" :key="i">
              <td class="tiny">{{ String(r.direction).toLowerCase() === 'ingress' ? '入站' : '出站' }}</td>
              <td class="mono tiny">{{ r.ip_protocol }}</td>
              <td class="mono tiny">{{ r.port_range }}</td>
              <td class="mono tiny">{{ String(r.direction).toLowerCase() === 'ingress' ? (r.source || '—') : (r.dest || '—') }}</td>
              <td>
                <span class="pill" :class="String(r.policy).toLowerCase() === 'accept' ? 'ok' : 'bad'">
                  {{ String(r.policy).toLowerCase() === 'accept' ? '允许' : '拒绝' }}
                </span>
              </td>
              <td class="mono tiny">{{ r.priority }}</td>
            </tr>
          </tbody>
        </table>
      </div>
      <p v-else-if="node.type === 'security_group'" class="tiny dim mt-10">
        还没有规则明细：点「云账号 → 立即同步」重新采集一次清单即可拉到。
      </p>

      <p v-if="node.status === 'missing'" class="tiny hint hint-bad">
        云端已经没有这个资源。state 里还留着它，修复会用上次成功部署的代码把它重建回来。
      </p>
      <p v-else-if="node.status === 'drifted'" class="tiny hint hint-warn">
        云端与代码不一致。修复只作用于这一个资源，不会带上未部署的改动。
      </p>
      <p v-else-if="node.status === 'unmanaged'" class="tiny dim hint">
        这个资源不在任何 state 里，说明它是绕过 IaC 建的。只能 import 或删除，平台不能"修复"它。
      </p>

      <div class="acts">
        <button class="btn ghost sm" @click="emit('close')">关闭</button>
        <button
          v-if="(node.status === 'drifted' || node.status === 'missing') && node.workspace_id && node.address"
          class="btn sm" :disabled="repairing === node.id" @click="emit('repair', node)"
        >{{ repairing === node.id ? '提交中…' : '修复这个资源' }}</button>
      </div>
    </div>
  </div>
</template>

<style scoped>
.nodename { margin: 8px 0 4px; }
.nodetbl { margin-top: 12px; }
.nodetbl .kv { width: 110px; }
.rules { margin-top: 14px; }
.hint { margin-top: 10px; }
.hint-bad { color: var(--danger); }
.hint-warn { color: var(--warn); }
.acts { display: flex; gap: 8px; justify-content: flex-end; margin-top: 14px; }
</style>
