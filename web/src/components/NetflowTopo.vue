<script setup>
/**
 * 服务动态拓扑（ADR 0010）：四元组聚合边 → 分层交互图。
 *
 * 数据来自父页拉的 GET /api/v1/netflow-topology（身份 → 身份:端口 的业务边），
 * 这里只做派生与渲染：分层布局、活跃/空闲/新增三态、上下游聚焦、端口明细。
 *
 * 为什么 SVG 主体不走 Vue 模板：节点位置与连线几何每帧都在动（缓动 + 流量粒子），
 * 60fps 的 DOM 写入放进响应式系统只会白耗一遍 diff —— 所以模板只画静态外壳
 * （工具条 / 图例 / 侧栏 / 表格），节点与连线在挂载后命令式创建、按 id 复用，
 * 位置由 requestAnimationFrame 直接写 transform。数据变化仍然由 watch 驱动。
 *
 * 「动态事件」是两次数据刷新之间对比出来的（30s 自动刷新或手动刷新），
 * 不是服务端推送 —— 过滤条件变化不产生事件，那只是视图子集在变。
 */
import { computed, nextTick, onBeforeUnmount, onMounted, ref, watch } from 'vue';
import StateBlock from './StateBlock.vue';
import { useEsc } from '../lib/useEsc';

const props = defineProps({
  edges: { type: Array, default: () => [] },   // NetflowTopoEdge[]（src/src_kind/dst/dst_kind/dst_port/count/active/first_seen/last_seen/sample_comm）
  loading: { type: Boolean, default: false },
  sinceMinutes: { type: Number, default: 15 },
  snapshotAt: { type: String, default: '' },   // 身份快照时间（VM kube-state-metrics，5 分钟刷新）
  // 服务目录里应用绑定的命名空间（GET /api/v1/assets，platform.io/app_id 标签的 Deployment 分布）。
  // 「只看应用命名空间」的范围来源；空 = 服务目录拉不到，开关禁用。
  appNamespaces: { type: Array, default: () => [] },
});
const emit = defineEmits(['refresh']);

// ---------- 常量 ----------
const NEW_MS = 10 * 60 * 1000;              // first_seen 在 10 分钟内 = 新增依赖
const W = 220, H = 58, GX = 112, GY = 22;   // 节点尺寸与层间/层内间距
const PORT_NAME = {
  3306: 'MySQL', 5432: 'PostgreSQL', 6379: 'Redis', 9092: 'Kafka', 9200: 'Elasticsearch',
  27017: 'MongoDB', 5672: 'RabbitMQ', 443: 'HTTPS', 80: 'HTTP', 8080: 'HTTP', 9090: 'Prometheus', 9100: 'node_exporter',
};
const KIND_LABEL = { service: 'Service', pod: '工作负载', host: '节点自身', trace: '链路服务', unknown: '未识别 IP' };

// 链路边（trace）的 first_seen 是后端零值时间，解析出来是负数 —— 统一归为「未知」，不参与新增判定
const parseTs = (s) => { const t = Date.parse(s); return isNaN(t) || t <= 0 ? -1 : t; };
const nsOf = (s) => { const i = s.indexOf('/'); return i > 0 ? s.slice(0, i) : ''; };
const nameOf = (s) => { const i = s.indexOf('/'); return i > 0 ? s.slice(i + 1) : s; };
const trunc = (s, n) => (s.length > n ? s.slice(0, n - 1) + '…' : s);
const portName = (p) => PORT_NAME[p] || '';
const fmtCount = (n) => (n >= 1000 ? (n / 1000).toFixed(n >= 10000 ? 1 : 2) + 'k' : String(n));
const fmtAgo = (ms) => {
  if (ms < 0) return '—';
  const s = Math.max(0, (Date.now() - ms) / 1000);
  return s < 60 ? '刚刚' : s < 3600 ? Math.round(s / 60) + ' 分钟前' : s < 86400 ? Math.round(s / 3600) + ' 小时前' : Math.round(s / 86400) + ' 天前';
};
const fmtClock = (ms) => { const d = new Date(ms), p = (n) => String(n).padStart(2, '0'); return `${p(d.getHours())}:${p(d.getMinutes())}:${p(d.getSeconds())}`; };
const snapshotAgo = computed(() => fmtAgo(parseTs(props.snapshotAt)));

// ---------- 视图状态（模板响应式） ----------
const view = ref('graph');                    // graph | table
const ns = ref(''); const search = ref('');
const activeOnly = ref(false), showTrace = ref(true), showUnknown = ref(true);
const appNsOnly = ref(false);
const animate = ref(typeof matchMedia === 'function' ? !matchMedia('(prefers-reduced-motion: reduce)').matches : true);
const labels = ref(true);
const selected = ref(null), focus = ref(false);
const nodes = ref([]), aggr = ref([]);        // 派生后的节点与身份对边（过滤 + 折叠之后）
const events = ref([]);
const tip = ref(null);

const stats = computed(() => ({
  nodes: nodes.value.length, edges: aggr.value.length,
  active: aggr.value.filter((e) => e.active).length,
  fresh: aggr.value.filter((e) => e.isNew).length,
}));
const nsList = computed(() =>
  [...new Set(props.edges.flatMap((e) => [nsOf(e.src), nsOf(e.dst)]).filter(Boolean))].sort());
const appNSSet = computed(() => new Set(props.appNamespaces));
// 下拉分组：应用绑定的命名空间排前面（服务目录口径），其余（中间件/系统）收进「其他」
const nsListSplit = computed(() => {
  const app = [], other = [];
  for (const n of nsList.value) (appNSSet.value.has(n) ? app : other).push(n);
  return { app, other };
});
const sel = computed(() => (selected.value ? nodes.value.find((n) => n.id === selected.value) || null : null));
const ups = computed(() => (sel.value ? aggr.value.filter((e) => e.dst === sel.value.id) : []));
const downs = computed(() => (sel.value ? aggr.value.filter((e) => e.src === sel.value.id) : []));
const topList = computed(() => {
  const top = aggr.value.slice(0, 8), max = top.length ? top[0].count : 1;
  return top.map((e) => ({ ...e, pct: Math.max(4, Math.round((e.count / max) * 100)) }));
});
const freshList = computed(() => aggr.value.filter((e) => e.isNew));

useEsc(() => !!selected.value, () => { selected.value = null; focus.value = false; derive('filter'); });

// ---------- 引擎状态（非响应式：每帧写 DOM，不进 Vue） ----------
const svgEl = ref(null), vpEl = ref(null), gNodesEl = ref(null), gEdgesEl = ref(null);
const canvasEl = ref(null);   // 可见性判断用 div：SVG 元素没有 offsetParent
const nodeEls = new Map(), edgeEls = new Map();
const pos = {}, target = {}, pinned = new Set();
let k = 1, tx = 0, ty = 0, autoFit = true;
let hover = null;
let alive = true, raf = 0, drag = null;
const uid = 'nft' + Math.random().toString(36).slice(2, 8);
const SVGNS = 'http://www.w3.org/2000/svg';
function el(tag, attrs, parent) {
  const e = document.createElementNS(SVGNS, tag);
  for (const kk in attrs) e.setAttribute(kk, attrs[kk]);
  if (parent) parent.appendChild(e);
  return e;
}

// ---------- 派生：原始边 →（过滤/聚焦）→ 节点 + 身份对边 ----------
function derive(reason) {
  const now = Date.now(), win = (props.sinceMinutes || 15) * 60000, q = search.value.trim().toLowerCase();
  let pass = (props.edges || []).filter((e) => {
    if (e.src === e.dst) return false;
    const isTrace = e.sample_comm === 'trace';
    if (!showTrace.value && isTrace) return false;
    if (!showUnknown.value && (e.src_kind === 'unknown' || e.dst_kind === 'unknown')) return false;
    if (activeOnly.value && !e.active) return false;  // active 由服务端按 last_seen 算好
    if (ns.value && nsOf(e.src) !== ns.value && nsOf(e.dst) !== ns.value) return false;
    // 「只看应用命名空间」：只保留发起方在服务目录应用命名空间里的边。
    // 目的端不限制 —— MySQL/Redis 这些直连依赖正是这张拓扑的价值所在；
    // hostNetwork 调用方显示为节点（无命名空间），开着开关时会被滤掉。
    if (appNsOnly.value && appNSSet.value.size && !appNSSet.value.has(nsOf(e.src))) return false;
    if (q && !e.src.toLowerCase().includes(q) && !e.dst.toLowerCase().includes(q)) return false;
    return true;
  });

  // 聚焦：只保留选中节点上下游 2 跳内的边
  if (focus.value && selected.value) {
    const adj = new Map();
    for (const e of pass) {
      if (!adj.has(e.src)) adj.set(e.src, []);
      if (!adj.has(e.dst)) adj.set(e.dst, []);
      adj.get(e.src).push(e.dst); adj.get(e.dst).push(e.src);
    }
    const keep = new Set([selected.value]);
    let frontier = [selected.value];
    for (let hop = 0; hop < 2; hop++) {
      const next = [];
      for (const u of frontier) for (const v of adj.get(u) || []) if (!keep.has(v)) { keep.add(v); next.push(v); }
      frontier = next;
    }
    pass = pass.filter((e) => keep.has(e.src) && keep.has(e.dst));
  }

  const nodeMap = new Map(), pairs = new Map();
  const touch = (name, kind) => {
    let n = nodeMap.get(name);
    if (!n) {
      n = { id: name, ns: nsOf(name), name: nameOf(name), kinds: new Set(), inE: 0, outE: 0,
        count: 0, active: false, isNew: false, first: -1, last: -1, ports: new Set(), portNames: [] };
      nodeMap.set(name, n);
    }
    n.kinds.add(kind);
    return n;
  };
  for (const e of pass) {
    const s = touch(e.src, e.src_kind), d = touch(e.dst, e.dst_kind);
    const id = e.src + '\u0000' + e.dst;
    let g = pairs.get(id);
    if (!g) {
      g = { id, src: e.src, dst: e.dst, ports: [], count: 0, raw: 0, active: false, isNew: false,
        first: -1, last: -1, traceOnly: true, hasTrace: false };
      pairs.set(id, g);
    }
    const first = parseTs(e.first_seen), last = parseTs(e.last_seen);
    const isTrace = e.sample_comm === 'trace';
    let p = g.ports.find((x) => x.port === e.dst_port && x.trace === isTrace);
    if (!p) { p = { port: e.dst_port, trace: isTrace, count: 0, first, last: -1, comms: new Set(), dirs: new Set() }; g.ports.push(p); }
    p.count += e.count;
    if (first >= 0 && (p.first < 0 || first < p.first)) p.first = first;
    if (last >= 0 && last > p.last) p.last = last;
    if (e.sample_comm) p.comms.add(e.sample_comm);
    p.dirs.add(e.direction);
    g.count += e.count; g.raw++;
    if (first >= 0 && (g.first < 0 || first < g.first)) g.first = first;
    if (last >= 0 && last > g.last) g.last = last;
    if (e.active) g.active = true;
    if (!isTrace && first >= 0 && now - first <= NEW_MS) g.isNew = true;
    if (!isTrace) g.traceOnly = false; else g.hasTrace = true;
    if (e.dst_port) d.ports.add(e.dst_port);
  }

  const arr = [...pairs.values()].sort((a, b) => (b.active - a.active) || (b.count - a.count));
  for (const g of arr) {
    g.ports.sort((a, b) => b.count - a.count);
    const s = nodeMap.get(g.src), d = nodeMap.get(g.dst);
    s.outE++; d.inE++; s.count += g.count; d.count += g.count;
    if (g.first >= 0 && (s.first < 0 || g.first < s.first)) s.first = g.first;
    if (g.first >= 0 && (d.first < 0 || g.first < d.first)) d.first = g.first;
    if (g.last >= 0 && g.last > s.last) s.last = g.last;
    if (g.last >= 0 && g.last > d.last) d.last = g.last;
    if (g.active) { s.active = true; d.active = true; }
    if (g.isNew) { s.isNew = true; d.isNew = true; }
  }
  for (const n of nodeMap.values()) {
    n.kind = n.kinds.has('service') ? 'service' : n.kinds.has('pod') ? 'pod' : n.kinds.has('host') ? 'host' : n.kinds.has('trace') ? 'trace' : 'unknown';
    const mw = [...n.ports].map(portName).filter(Boolean);
    // 同一身份既作为调用方（Pod 归属）又作为被调方（Service ClusterIP）是常态，两种角色都写出来
    n.kindLabel = n.kind === 'unknown' && mw.length ? mw[0]
      : n.kinds.has('pod') && n.kinds.has('service') ? '工作负载·Service' : KIND_LABEL[n.kind];
    n.portNames = [...n.ports].map((p) => p + (portName(p) ? '（' + portName(p) + '）' : ''));
  }
  // 消失的节点把坐标也丢掉，否则同名节点再出现会从旧位置飘过来
  for (const id of Object.keys(pos)) if (!nodeMap.has(id)) { delete pos[id]; delete target[id]; pinned.delete(id); }
  if (selected.value && !nodeMap.has(selected.value)) { selected.value = null; focus.value = false; }

  if (reason === 'data') diffEvents(arr);
  nodes.value = [...nodeMap.values()];
  aggr.value = arr;
  layout();
}

// ---------- 事件流：只在数据刷新时对比（过滤变化不产生事件） ----------
let lastPairs = new Map(), lastSince = props.sinceMinutes;
function pushEvent(type, text) {
  events.value.unshift({ t: Date.now(), clock: fmtClock(Date.now()), type, text });
  if (events.value.length > 50) events.value.pop();
}
function diffEvents(arr) {
  if (props.sinceMinutes !== lastSince) { lastSince = props.sinceMinutes; lastPairs = new Map(arr); return; }
  if (lastPairs.size) {
    const ids = new Set(arr.map((g) => g.id));
    for (const g of arr) {
      const st = lastPairs.get(g.id);
      if (!st) pushEvent('new', `新增依赖 ${nameOf(g.src)} → ${nameOf(g.dst)}:${g.ports[0] ? g.ports[0].port : '—'}`);
      else if (!st.active && g.active) pushEvent('wake', `${nameOf(g.src)} → ${nameOf(g.dst)} 重新有流量`);
    }
    for (const [id, st] of lastPairs) {
      if (ids.has(id) || !st.real) continue;  // trace 服务图边随采样抖动，不报「消失」
      pushEvent('gone', `依赖消失 ${nameOf(st.src)} → ${nameOf(st.dst)}:${st.port}`);
    }
  }
  lastPairs = new Map(arr.map((g) => [g.id, {
    active: g.active, real: !g.traceOnly, src: g.src, dst: g.dst,
    port: g.ports[0] ? g.ports[0].port : '—',
  }]));
}

// ---------- 布局：分层（调用方在左、被调方在右）+ 层内重心排序 ----------
function layout() {
  const ids = nodes.value.map((n) => n.id);
  const outs = new Map(ids.map((v) => [v, []])), ins = new Map(ids.map((v) => [v, []]));
  for (const e of aggr.value) { outs.get(e.src).push(e); ins.get(e.dst).push(e); }

  // DFS 找回边并剔除，保证剩下的图是 DAG，才能做最长路径分层
  const back = new Set(), color = new Map();
  const dfs = (u) => {
    color.set(u, 1);
    for (const e of outs.get(u)) {
      const v = e.dst;
      if (color.get(v) === 1) back.add(e.id);
      else if (!color.has(v)) dfs(v);
    }
    color.set(u, 2);
  };
  ids.forEach((v) => { if (!color.has(v)) dfs(v); });

  const rank = new Map(ids.map((v) => [v, 0])), indeg = new Map(ids.map((v) => [v, 0]));
  for (const e of aggr.value) if (!back.has(e.id)) indeg.set(e.dst, indeg.get(e.dst) + 1);
  const queue = ids.filter((v) => indeg.get(v) === 0);
  while (queue.length) {
    const u = queue.shift(), r = rank.get(u);
    for (const e of outs.get(u)) {
      if (back.has(e.id)) continue;
      if (r + 1 > rank.get(e.dst)) rank.set(e.dst, r + 1);
      indeg.set(e.dst, indeg.get(e.dst) - 1);
      if (indeg.get(e.dst) === 0) queue.push(e.dst);
    }
  }

  const layers = [];
  for (const v of ids) { const r = rank.get(v); (layers[r] = layers[r] || []).push(v); }
  layers.forEach((l) => l.sort((a, b) => (outs.get(b).length - outs.get(a).length) || a.localeCompare(b)));
  const bary = (v, posMap, rel, fallback) => {
    const rels = rel.get(v); if (!rels.length) return fallback;
    let sum = 0, cnt = 0;
    for (const e of rels) { const o = e.src === v ? e.dst : e.src; if (posMap.has(o)) { sum += posMap.get(o); cnt++; } }
    return cnt ? sum / cnt : fallback;
  };
  for (let it = 0; it < 4; it++) {
    for (let r = 1; r < layers.length; r++) {
      const pm = new Map(layers[r - 1].map((v, i) => [v, i]));
      layers[r] = layers[r].map((v, i) => [v, bary(v, pm, ins, i)]).sort((a, b) => a[1] - b[1]).map((x) => x[0]);
    }
    for (let r = layers.length - 2; r >= 0; r--) {
      const pm = new Map(layers[r + 1].map((v, i) => [v, i]));
      layers[r] = layers[r].map((v, i) => [v, bary(v, pm, outs, i)]).sort((a, b) => a[1] - b[1]).map((x) => x[0]);
    }
  }

  const maxLen = Math.max(1, ...layers.map((l) => l.length));
  const colH = maxLen * (H + GY) - GY;
  layers.forEach((l, r) => {
    const total = l.length * (H + GY) - GY, top = (colH - total) / 2;
    l.forEach((v, i) => {
      // 手动拖过的节点钉在原处：重排只动其他节点
      if (pinned.has(v) && pos[v]) { target[v] = pos[v]; return; }
      const t = { x: r * (W + GX), y: top + i * (H + GY) };
      target[v] = t;
      if (!pos[v]) pos[v] = { x: t.x, y: t.y };
    });
  });
}

function fitView() {
  autoFit = true;
  fit();
}
function fit() {
  if (!svgEl.value) return;
  const pts = nodes.value.map((n) => target[n.id] || pos[n.id]).filter(Boolean);
  if (!pts.length) return;
  const minX = Math.min(...pts.map((p) => p.x)), maxX = Math.max(...pts.map((p) => p.x)) + W;
  const minY = Math.min(...pts.map((p) => p.y)), maxY = Math.max(...pts.map((p) => p.y)) + H;
  // 底部留给图例与操作提示，免得左下角的节点被盖住
  const r = svgEl.value.getBoundingClientRect(), padX = 44, padTop = 30, padBottom = 150;
  const wk = (r.width - padX * 2) / (maxX - minX), hk = (r.height - padTop - padBottom) / (maxY - minY);
  k = Math.max(0.3, Math.min(1.25, wk, hk));
  tx = (r.width - (maxX - minX) * k) / 2 - minX * k;
  ty = padTop + ((r.height - padTop - padBottom) - (maxY - minY) * k) / 2 - minY * k;
  applyVp();
}
function applyVp() {
  if (vpEl.value) vpEl.value.setAttribute('transform', `translate(${tx.toFixed(1)},${ty.toFixed(1)}) scale(${k.toFixed(3)})`);
}

// ---------- SVG 元素（命令式创建，按 id 复用） ----------
function createNodeEl(n) {
  const g = el('g', { class: 'nf-node' });
  g._card = el('rect', { class: 'card', width: W, height: H, rx: 10 }, g);
  g._ring = el('circle', { class: 'ring', cx: 16, cy: 20, r: 4 }, g);
  el('circle', { class: 'dot', cx: 16, cy: 20, r: 4 }, g);
  g._nm = el('text', { class: 'nm', x: 27, y: 24 }, g);
  g._io = el('text', { class: 'io', x: W - 12, y: 23, 'text-anchor': 'end' }, g);
  g._ns = el('text', { class: 'ns', x: 14, y: 43 }, g);
  g._kd = el('text', { class: 'kd', x: W - 12, y: 43, 'text-anchor': 'end' }, g);
  g._nb = el('g', { class: 'nb' }, g);
  el('rect', { x: W - 40, y: -9, width: 34, height: 16, rx: 8 }, g._nb);
  const t = el('text', { x: W - 23, y: 2.5, 'text-anchor': 'middle' }, g._nb);
  t.textContent = 'NEW';
  el('title', {}, g);
  g.addEventListener('pointerenter', () => { hover = n.id; applyDim(); });
  g.addEventListener('pointerleave', () => { if (hover === n.id) { hover = null; applyDim(); } });
  return g;
}
function updateNodeEl(g, n, fresh) {
  const base = ['nf-node', 'k-' + n.kind, n.active ? 'on' : 'idle'];
  if (fresh) base.push('enter');
  g._base = base.join(' ');
  g._id = n.id;
  g._nm.textContent = trunc(n.name, 17);
  g._ns.textContent = n.ns || (n.kind === 'unknown' ? '集群外 / 未匹配身份' : '—');
  g._kd.textContent = n.kindLabel;
  g._io.textContent = `↑${n.inE} ↓${n.outE}`;
  g._nb.style.display = n.isNew ? '' : 'none';
  g.querySelector('title').textContent = `${n.id}\n${n.kindLabel} · 上游 ${n.inE} · 下游 ${n.outE} · 连接 ${n.count}`;
}
function createEdgeEl(e) {
  const g = el('g', { class: 'nf-edge' });
  g._hit = el('path', { class: 'hit' }, g);
  g._line = el('path', { class: 'line' }, g);
  g._lab = el('text', { class: 'elabel', 'text-anchor': 'middle' }, g);
  g._parts = [];
  g.addEventListener('pointerenter', () => { hover = e.id; applyDim(); showTip(e); });
  g.addEventListener('pointermove', moveTip);
  g.addEventListener('pointerleave', () => { if (hover === e.id) { hover = null; applyDim(); } tip.value = null; });
  return g;
}
function updateEdgeEl(g, e) {
  const base = ['nf-edge', e.active ? 'active' : 'idle'];
  if (e.traceOnly) base.push('trace');
  if (e.isNew) base.push('new');
  g._base = base.join(' ');
  g._id = e.id;
  const real = e.ports.filter((p) => !p.trace && p.port);
  const pl = real.length ? real : e.ports;
  const head = pl.length ? (pl[0].port ? String(pl[0].port) : '—') + (pl.length > 1 ? ` +${pl.length - 1}` : '') : '—';
  g._lab.textContent = head + ' · ' + fmtCount(e.count) + (e.hasTrace && !e.traceOnly ? ' · 链路' : '');
  g._lab.style.display = labels.value ? '' : 'none';
  g._line.setAttribute('marker-end', `url(#${uid}-${e.isNew ? 'm-new' : e.traceOnly ? 'm-trace' : e.active ? 'm-active' : 'm-idle'})`);
  g._line.style.strokeWidth = (1.2 + Math.min(2.6, Math.log10(e.count + 1) * 0.75)).toFixed(2);
  const want = e.active && animate.value ? Math.max(1, Math.min(4, 1 + Math.floor(Math.log2(e.count + 1) / 2))) : 0;
  if (g._parts.length !== want) {
    g._parts.forEach((c) => c.remove());
    g._parts = [];
    for (let i = 0; i < want; i++) g._parts.push(el('circle', { class: 'pt', r: 2.6 }, g));
  }
  g._want = want;
}
function syncDom() {
  if (!gNodesEl.value) return;
  const liveN = new Set(nodes.value.map((n) => n.id));
  for (const [id, g] of nodeEls) if (!liveN.has(id)) { g.remove(); nodeEls.delete(id); }
  for (const n of nodes.value) {
    let g = nodeEls.get(n.id);
    const fresh = !g;
    if (!g) { g = createNodeEl(n); nodeEls.set(n.id, g); }
    updateNodeEl(g, n, fresh);
    // 表格↔拓扑图切换会重建 SVG 分支：映射表里的旧元素已脱离文档，必须重新挂回去
    if (g.parentNode !== gNodesEl.value) gNodesEl.value.appendChild(g);
  }
  const liveE = new Set(aggr.value.map((e) => e.id));
  for (const [id, g] of edgeEls) if (!liveE.has(id)) { g.remove(); edgeEls.delete(id); }
  for (const e of aggr.value) {
    let g = edgeEls.get(e.id);
    if (!g) { g = createEdgeEl(e); edgeEls.set(e.id, g); }
    updateEdgeEl(g, e);
    if (g.parentNode !== gEdgesEl.value) gEdgesEl.value.appendChild(g);
  }
  applyDim();
}
function applyDim() {
  const f = hover || selected.value;
  let ns2 = null, es = null;
  if (f) {
    ns2 = new Set([f]); es = new Set();
    if (nodeEls.has(f)) {
      for (const e of aggr.value) if (e.src === f || e.dst === f) { es.add(e.id); ns2.add(e.src); ns2.add(e.dst); }
    } else {
      const e = aggr.value.find((x) => x.id === f);
      if (e) { es.add(f); ns2.add(e.src); ns2.add(e.dst); }
    }
  }
  for (const n of nodes.value) {
    const g = nodeEls.get(n.id); if (!g) continue;
    let c = g._base;
    if (ns2) c += ns2.has(n.id) ? ' hl' : ' dim';
    if (n.id === selected.value) c += ' sel';
    g.setAttribute('class', c);
  }
  for (const e of aggr.value) {
    const g = edgeEls.get(e.id); if (!g) continue;
    g.setAttribute('class', g._base + (es ? (es.has(e.id) ? ' hl' : ' dim') : ''));
  }
}

// ---------- 每帧：节点缓动 + 连线几何 + 流量粒子 ----------
function edgePath(s, t) {
  const x1 = s.x + W, y1 = s.y + H / 2, x2 = t.x - 7, y2 = t.y + H / 2;
  if (x2 - x1 > 24) {
    const c = Math.max(36, (x2 - x1) / 2);
    return `M${x1},${y1} C${x1 + c},${y1} ${x2 - c},${y2} ${x2},${y2}`;
  }
  // 回边或同层：从下方绕过去
  const dy = Math.max(64, Math.abs(y2 - y1) / 2 + 56);
  return `M${x1},${y1} C${x1 + 96},${y1 + dy} ${x2 - 96},${y2 + dy} ${x2},${y2}`;
}
let lastTs = 0;
function frame(ts) {
  if (!alive) return;
  raf = requestAnimationFrame(frame);
  const dt = Math.min(0.05, (ts - lastTs) / 1000 || 0); lastTs = ts;
  const cv = canvasEl.value;
  if (!cv || cv.offsetParent === null) return;  // 表格视图时画布被卸载，跳过本帧
  for (const n of nodes.value) {
    const p = pos[n.id], t = target[n.id];
    if (!p || !t || pinned.has(n.id)) continue;
    const dx = t.x - p.x, dy = t.y - p.y;
    if (Math.abs(dx) > 0.25 || Math.abs(dy) > 0.25) { p.x += dx * Math.min(1, dt * 9 + 0.1); p.y += dy * Math.min(1, dt * 9 + 0.1); }
    else { p.x = t.x; p.y = t.y; }
  }
  for (const n of nodes.value) {
    const g = nodeEls.get(n.id), p = pos[n.id];
    if (g && p) g.setAttribute('transform', `translate(${p.x.toFixed(1)},${p.y.toFixed(1)})`);
  }
  for (const e of aggr.value) {
    const g = edgeEls.get(e.id), s = pos[e.src], t = pos[e.dst];
    if (!g || !s || !t) continue;
    const d = edgePath(s, t);
    if (g._d !== d) {
      g._d = d;
      g._hit.setAttribute('d', d); g._line.setAttribute('d', d);
      g._len = g._line.getTotalLength();
    }
    if (labels.value) {
      const m = g._line.getPointAtLength(g._len * 0.5);
      g._lab.setAttribute('x', m.x.toFixed(1)); g._lab.setAttribute('y', (m.y - 6).toFixed(1));
    }
    if (g._want) {
      const speed = 46 + 30 * Math.log10(e.count + 1);
      g._parts.forEach((c, i) => {
        const u = ((ts / 1000 * speed / g._len) + i / g._parts.length) % 1;
        const pt = g._line.getPointAtLength(u * g._len);
        c.setAttribute('cx', pt.x.toFixed(1)); c.setAttribute('cy', pt.y.toFixed(1));
      });
    }
  }
}

// ---------- 悬浮提示 ----------
function showTip(e) {
  tip.value = {
    x: 0, y: 0, e,
    title: `${e.src} → ${e.dst}`,
    meta: [
      { k: '连接', v: String(e.count) },
      { k: '原始边', v: String(e.raw) },
      { k: '首次', v: fmtAgo(e.first) },
      { k: '状态', v: (e.active ? '活跃' : '空闲') + (e.isNew ? ' · 新增' : '') },
    ],
    rows: e.ports.map((p) => ({
      port: p.port || '—',
      pname: portName(p.port),
      src: p.trace ? '链路' : (p.dirs.has('in') && p.dirs.has('out') ? '采集·双向' : p.dirs.has('in') ? '采集·入向' : '采集'),
      count: p.count, ago: fmtAgo(p.last), comms: [...p.comms].join('/'),
    })),
  };
}
function moveTip(ev) {
  const t = tip.value; if (!t) return;
  const w = 320, h = 200;
  t.x = Math.min(window.innerWidth - w - 12, ev.clientX + 14);
  t.y = Math.min(window.innerHeight - h - 12, ev.clientY + 14);
}

// ---------- 交互 ----------
function select(id) { selected.value = id; if (!id) focus.value = false; applyDim(); }
function clearSel() { selected.value = null; focus.value = false; derive('filter'); }
function toggleFocus() { focus.value = !focus.value; derive('filter'); }
function relayout() { pinned.clear(); layout(); fitView(); }

function onPointerDown(ev) {
  const g = ev.target.closest && ev.target.closest('.nf-node');
  if (g) {
    const p = pos[g._id];
    drag = { type: 'node', id: g._id, sx: ev.clientX, sy: ev.clientY, ox: p.x, oy: p.y, moved: false };
  } else {
    drag = { type: 'pan', sx: ev.clientX, sy: ev.clientY, ox: tx, oy: ty, moved: false };
    svgEl.value.classList.add('panning');
  }
  try { svgEl.value.setPointerCapture(ev.pointerId); } catch { /* 拖拽不需要捕获也能工作 */ }
}
function onPointerMove(ev) {
  if (!drag) return;
  const dx = ev.clientX - drag.sx, dy = ev.clientY - drag.sy;
  if (Math.abs(dx) > 3 || Math.abs(dy) > 3) drag.moved = true;
  if (!drag.moved) return;
  autoFit = false;
  if (drag.type === 'pan') { tx = drag.ox + dx; ty = drag.oy + dy; applyVp(); }
  else {
    const p = pos[drag.id];
    p.x = drag.ox + dx / k; p.y = drag.oy + dy / k;
    pinned.add(drag.id); target[drag.id] = { x: p.x, y: p.y };
  }
}
function onPointerUp() {
  if (!drag) return;
  const d = drag; drag = null;
  svgEl.value.classList.remove('panning');
  if (!d.moved) {
    if (d.type === 'node') select(selected.value === d.id ? null : d.id);
    else select(null);
  }
}
function onWheel(ev) {
  ev.preventDefault();
  const r = svgEl.value.getBoundingClientRect(), mx = ev.clientX - r.left, my = ev.clientY - r.top;
  const nk = Math.max(0.25, Math.min(2.4, k * Math.exp(-ev.deltaY * 0.0015)));
  tx = mx - (mx - tx) * nk / k; ty = my - (my - ty) * nk / k; k = nk;
  autoFit = false; applyVp();
}
function onDblClick(ev) {
  if (!(ev.target.closest && ev.target.closest('.nf-node'))) fitView();
}
function onResize() { if (autoFit) fit(); }

// ---------- watchers：数据 → derive；过滤 → derive；开关 → syncDom ----------
watch(() => props.edges, () => derive('data'), { immediate: true });
watch([ns, search, activeOnly, showTrace, showUnknown, appNsOnly], () => derive('filter'));
watch([animate, labels], () => syncDom());
watch([nodes, aggr], () => { syncDom(); if (autoFit) fit(); }, { flush: 'post' });
watch(view, async (v) => {
  if (v !== 'graph') return;
  await nextTick();
  // 切回拓扑图：分支重挂载后画布是空的，先同步一次元素；
  // 画布隐藏期间 getTotalLength 拿到的是 0，几何要强制重算
  syncDom();
  for (const g of edgeEls.values()) g._d = null;
  fitView();
});

// SVG 是条件渲染的（空态/表格视图下不存在），交互监听跟着 ref 走；
// 一次性 onMounted 里拿不到 svgEl（挂载时可能还停在空态分支），监听器会全部丢失。
function bindSvg(s) {
  if (!s) return;
  s.addEventListener('pointerdown', onPointerDown);
  s.addEventListener('pointermove', onPointerMove);
  s.addEventListener('pointerup', onPointerUp);
  s.addEventListener('wheel', onWheel, { passive: false });
  s.addEventListener('dblclick', onDblClick);
}
function unbindSvg(s) {
  if (!s) return;
  s.removeEventListener('pointerdown', onPointerDown);
  s.removeEventListener('pointermove', onPointerMove);
  s.removeEventListener('pointerup', onPointerUp);
  s.removeEventListener('wheel', onWheel);
  s.removeEventListener('dblclick', onDblClick);
}
watch(svgEl, (s, old) => { unbindSvg(old); bindSvg(s); });

onMounted(() => {
  window.addEventListener('resize', onResize);
  bindSvg(svgEl.value);   // 空态起步时为 null，等分支挂载后由 watch 接手
  raf = requestAnimationFrame(frame);
});
onBeforeUnmount(() => {
  alive = false;
  cancelAnimationFrame(raf);
  unbindSvg(svgEl.value);
  window.removeEventListener('resize', onResize);
});
</script>

<template>
  <div class="nf-topo">
    <div class="nf-toolbar">
      <div class="seg">
        <button :class="{ on: view === 'graph' }" @click="view = 'graph'">拓扑图</button>
        <button :class="{ on: view === 'table' }" @click="view = 'table'">表格</button>
      </div>
      <template v-if="view === 'graph'">
        <select v-model="ns">
          <option value="">全部命名空间</option>
          <optgroup v-if="nsListSplit.app.length" label="应用命名空间（服务目录）">
            <option v-for="n in nsListSplit.app" :key="n" :value="n">{{ n }}</option>
          </optgroup>
          <optgroup v-if="nsListSplit.other.length" label="其他">
            <option v-for="n in nsListSplit.other" :key="n" :value="n">{{ n }}</option>
          </optgroup>
        </select>
        <input v-model="search" type="text" placeholder="搜索服务 / IP" />
        <label><input v-model="activeOnly" type="checkbox" /> 只看活跃</label>
        <label><input v-model="showTrace" type="checkbox" /> 链路边</label>
        <label><input v-model="showUnknown" type="checkbox" /> 未识别 IP</label>
        <label :title="appNamespaces.length ? '发起方在服务目录应用命名空间里；目的端（MySQL/Redis 等）不限制'
                       : '服务目录为空或拉取失败，无法判定应用命名空间'">
          <input v-model="appNsOnly" type="checkbox" :disabled="!appNamespaces.length" /> 只看应用命名空间
        </label>
        <label><input v-model="animate" type="checkbox" /> 流量动画</label>
        <label><input v-model="labels" type="checkbox" /> 端口标签</label>
      </template>
      <span class="sp"></span>
      <span class="nf-stat">
        节点 <b>{{ stats.nodes }}</b> · 业务边 <b>{{ stats.edges }}</b> ·
        <b class="ok">活跃 {{ stats.active }}</b> · <b class="bad">新增 {{ stats.fresh }}</b>
      </span>
      <button v-if="view === 'graph'" class="btn ghost sm" @click="relayout">重新布局</button>
      <button v-if="view === 'graph'" class="btn ghost sm" @click="fitView">适应画布</button>
      <button class="btn ghost sm" :disabled="loading" @click="emit('refresh')">刷新</button>
    </div>

    <StateBlock v-if="loading && !aggr.length" kind="loading" variant="card" :rows="3" />
    <StateBlock v-else-if="!nodes.length" kind="empty"
                title="没有可聚合的边"
                desc="原始边列表里有数据但没有拓扑时，通常是 VM 快照未配置或 IP 匹配不上。" />

    <div v-else-if="view === 'graph'" ref="canvasEl" class="nf-body">
      <div class="nf-canvas">
        <svg ref="svgEl" class="nf-svg">
          <defs>
            <pattern :id="uid + '-dots'" width="24" height="24" patternUnits="userSpaceOnUse">
              <circle cx="2" cy="2" r="1.1" class="grid-dot" />
            </pattern>
            <marker :id="uid + '-m-active'" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto"><path d="M0,1 L9,5 L0,9 z" class="mk-active" /></marker>
            <marker :id="uid + '-m-idle'" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto"><path d="M0,1 L9,5 L0,9 z" class="mk-idle" /></marker>
            <marker :id="uid + '-m-new'" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto"><path d="M0,1 L9,5 L0,9 z" class="mk-new" /></marker>
            <marker :id="uid + '-m-trace'" viewBox="0 0 10 10" refX="9" refY="5" markerWidth="7" markerHeight="7" orient="auto"><path d="M0,1 L9,5 L0,9 z" class="mk-trace" /></marker>
          </defs>
          <g ref="vpEl">
            <rect x="-8000" y="-8000" width="20000" height="20000" :fill="`url(#${uid}-dots)`" />
            <g ref="gEdgesEl"></g>
            <g ref="gNodesEl"></g>
          </g>
        </svg>
        <div v-if="tip" class="nf-tip" :style="{ left: tip.x + 'px', top: tip.y + 'px' }">
          <div class="h">{{ tip.title }}</div>
          <div class="r"><span v-for="m in tip.meta" :key="m.k"><span class="k">{{ m.k }}</span> <b>{{ m.v }}</b></span></div>
          <div v-for="(row, i) in tip.rows" :key="i" class="p">
            <div class="r"><span class="k">端口</span> <b>{{ row.port }}</b> <span v-if="row.pname">{{ row.pname }}</span> <span class="src">{{ row.src }}</span></div>
            <div class="r"><span class="k">连接</span> <b>{{ row.count }}</b> <span class="k">最近</span> <b>{{ row.ago }}</b> <span v-if="row.comms" class="comm">{{ row.comms }}</span></div>
          </div>
        </div>
        <div class="nf-legend">
          <div class="row"><span class="dot" style="background:var(--brand)"></span>Service（ClusterIP）</div>
          <div class="row"><span class="dot" style="background:var(--ok)"></span>工作负载（Pod 归属）</div>
          <div class="row"><span class="dot" style="background:var(--warn)"></span>节点自身</div>
          <div class="row"><span class="dot" style="background:var(--text-3)"></span>未识别 IP</div>
          <div class="row"><span class="ln"></span>活跃 · 粒子 = 流量</div>
          <div class="row"><span class="ln idle"></span>空闲（15 分钟无流量）</div>
          <div class="row"><span class="ln new"></span>新增依赖（10 分钟内）</div>
          <div class="row"><span class="ln trace"></span>链路追踪服务图</div>
        </div>
        <div class="nf-hint">拖节点移动 · 滚轮缩放 · 拖空白平移 · 双击空白适应 · 点节点看上下游 · Esc 取消</div>
      </div>

      <aside class="nf-side">
        <div class="nf-detail">
          <template v-if="sel">
            <div class="nf-title">{{ sel.name }}</div>
            <div class="nf-chips">
              <span class="chip">{{ sel.ns || '无命名空间' }}</span>
              <span class="chip">{{ sel.kindLabel }}</span>
              <span class="chip" :class="{ ok: sel.active }">{{ sel.active ? '活跃' : '空闲' }}</span>
              <span v-if="sel.isNew" class="chip bad">新增</span>
            </div>
            <div class="nf-kv">
              <div><b>{{ ups.length }}</b><span>上游</span></div>
              <div><b>{{ downs.length }}</b><span>下游</span></div>
              <div><b>{{ fmtCount(sel.count) }}</b><span>连接</span></div>
              <div><b>{{ fmtAgo(sel.first) }}</b><span>首次发现</span></div>
            </div>
            <div class="nf-acts">
              <button class="btn ghost sm" @click="toggleFocus">{{ focus ? '退出聚焦' : '只看上下游 2 跳' }}</button>
              <button class="btn ghost sm" @click="clearSel">取消选中</button>
            </div>
            <h3>上游（谁在调它）</h3>
            <ul v-if="ups.length" class="nf-rel">
              <li v-for="e in ups" :key="e.id" @click="select(e.src)">
                <span class="s" :class="{ on: e.active }"></span>
                <span class="n">{{ nameOf(e.src) }} <small>{{ nsOf(e.src) }}</small>
                  <em v-if="e.isNew">NEW</em></span>
                <span class="m">{{ e.ports.filter((p) => p.port).map((p) => p.port).join(',') || '—' }} · {{ fmtCount(e.count) }} · {{ fmtAgo(e.last) }}</span>
              </li>
            </ul>
            <p v-else class="nf-none">没有被观测到的调用方</p>
            <h3>下游（它在调谁）</h3>
            <ul v-if="downs.length" class="nf-rel">
              <li v-for="e in downs" :key="e.id" @click="select(e.dst)">
                <span class="s" :class="{ on: e.active }"></span>
                <span class="n">{{ nameOf(e.dst) }} <small>{{ nsOf(e.dst) }}</small>
                  <em v-if="e.isNew">NEW</em></span>
                <span class="m">{{ e.ports.filter((p) => p.port).map((p) => p.port).join(',') || '—' }} · {{ fmtCount(e.count) }} · {{ fmtAgo(e.last) }}</span>
              </li>
            </ul>
            <p v-else class="nf-none">没有下游依赖 —— 不代表它不依赖任何东西，只代表窗口内没有连接</p>
            <p v-if="sel.kind === 'unknown'" class="nf-none">
              身份快照里没有这个 IP（集群外或快照未覆盖），按端口猜中间件类型：{{ sel.portNames.join('、') || '—' }}
            </p>
          </template>
          <template v-else>
            <div class="nf-title">概览</div>
            <div class="nf-chips">
              <span class="chip">身份快照 {{ snapshotAgo }}</span>
              <span class="chip">{{ aggr.length }} 条业务边</span>
            </div>
            <h3>调用量 Top</h3>
            <ul v-if="topList.length" class="nf-rel">
              <li v-for="e in topList" :key="e.id" @click="select(e.src)">
                <span class="s" :class="{ on: e.active }"></span>
                <span class="n">{{ nameOf(e.src) }} → {{ nameOf(e.dst) }}
                  <em v-if="e.isNew">NEW</em>
                  <span class="bar2"><i :style="{ width: e.pct + '%' }"></i></span>
                </span>
                <span class="m">{{ fmtCount(e.count) }}</span>
              </li>
            </ul>
            <p v-else class="nf-none">窗口内没有边</p>
            <h3>新增依赖</h3>
            <ul v-if="freshList.length" class="nf-rel">
              <li v-for="e in freshList" :key="e.id" @click="select(e.src)">
                <span class="s on"></span>
                <span class="n">{{ nameOf(e.src) }} → {{ nameOf(e.dst) }}:{{ e.ports[0] ? e.ports[0].port : '—' }}</span>
                <span class="m">{{ fmtAgo(e.first) }}</span>
              </li>
            </ul>
            <p v-else class="nf-none">10 分钟内没有新依赖</p>
            <p class="nf-none">
              点节点看上下游；悬停连线看端口明细。身份来自 VM kube-state-metrics 快照，与采集窗口相互独立；
              同名的工作负载（作为调用方）与 Service（作为被调方）合并成一个节点。
              「只看应用命名空间」的范围来自服务目录（platform.io/app_id 标签的 Deployment），
              hostNetwork 调用方按节点显示、不在其中。
            </p>
          </template>
        </div>
        <div class="nf-events">
          <h3>动态事件</h3>
          <p v-if="!events.length" class="nf-none">暂无 —— 事件在两次刷新之间对比产生（自动刷新或手动刷新）</p>
          <ul v-else>
            <li v-for="(ev, i) in events" :key="ev.t + '-' + i" :class="ev.type">
              <span class="t">{{ ev.clock }}</span><span class="x">{{ ev.text }}</span>
            </li>
          </ul>
        </div>
      </aside>
    </div>

    <div v-else class="nf-tablewrap">
      <table>
        <thead>
          <tr>
            <th>源（发起方）</th><th>目的（接收方）</th><th style="width:70px">端口</th>
            <th style="width:90px">次数</th><th style="width:80px">原始边</th><th style="width:80px">来源</th>
            <th style="width:70px">状态</th><th style="width:110px">首次</th><th style="width:110px">最近活跃</th>
          </tr>
        </thead>
        <tbody>
          <tr v-for="e in aggr" :key="e.id">
            <td class="mono">{{ e.src }}</td>
            <td class="mono">{{ e.dst }}</td>
            <td>{{ e.ports.map((p) => p.port || '—').join(', ') }}</td>
            <td>{{ e.count }}</td>
            <td>{{ e.raw }}</td>
            <td><span class="pill" :class="{ ok: e.hasTrace }">{{ e.traceOnly ? '链路' : e.hasTrace ? '采集+链路' : '采集' }}</span></td>
            <td><span class="pill" :class="{ ok: e.active }">{{ e.active ? '活跃' : '空闲' }}</span></td>
            <td><span v-if="e.isNew" class="pill bad">新增</span><template v-else>—</template></td>
            <td class="tiny">{{ fmtAgo(e.first) }}</td>
            <td class="tiny">{{ fmtAgo(e.last) }}</td>
          </tr>
          <tr v-if="!aggr.length"><td colspan="10" class="tiny">窗口内没有边</td></tr>
        </tbody>
      </table>
    </div>
  </div>
</template>

<style scoped>
/* 布局壳（模板元素走 scoped；命令式创建的 SVG 图元全部挂在 :deep 下，颜色用 token，暗色自动跟随） */
.nf-topo { min-width: 0; }
.nf-toolbar { display: flex; align-items: center; gap: 10px; flex-wrap: wrap; padding: 10px 18px; border-bottom: 1px solid var(--divider); }
.nf-toolbar select, .nf-toolbar input[type=text] { height: 30px; padding: 0 9px; border: 1px solid var(--border-2); border-radius: var(--r-sm); background: var(--surface); color: var(--text); font-size: 12.5px; }
.nf-toolbar input[type=text] { width: 160px; }
.nf-toolbar label { display: inline-flex; align-items: center; gap: 5px; font-size: 12px; color: var(--text-2); cursor: pointer; user-select: none; }
.nf-toolbar label input { width: auto; margin: 0; }
.nf-toolbar .sp { flex: 1; }
.seg { display: inline-flex; border: 1px solid var(--border-2); border-radius: var(--r-sm); overflow: hidden; }
.seg button { height: 28px; padding: 0 11px; border: 0; background: var(--surface); cursor: pointer; font-size: 12.5px; }
.seg button.on { background: var(--brand-soft); color: var(--brand); font-weight: 600; }
.nf-stat { font-size: 12px; color: var(--text-2); white-space: nowrap; }
.nf-stat b { font-family: var(--mono); font-weight: 600; color: var(--text); }
.nf-stat b.ok { color: var(--ok); }
.nf-stat b.bad { color: var(--danger); }

.nf-body { display: flex; height: clamp(420px, 56vh, 660px); min-height: 0; }
.nf-canvas { position: relative; flex: 1; min-width: 0; overflow: hidden; }
.nf-svg { width: 100%; height: 100%; display: block; cursor: grab; touch-action: none; }
.nf-svg.panning { cursor: grabbing; }
.nf-side { flex: none; width: 340px; display: flex; flex-direction: column; border-left: 1px solid var(--divider); min-height: 0; }
.nf-detail { flex: 1; min-height: 0; overflow: auto; padding: 12px 16px; }
.nf-events { flex: none; height: 176px; border-top: 1px solid var(--divider); padding: 10px 16px; overflow: auto; }
@media (max-width: 1200px) {
  .nf-body { flex-direction: column; height: auto; }
  .nf-canvas { height: 460px; }
  .nf-side { width: auto; border-left: 0; border-top: 1px solid var(--divider); }
}

/* 侧栏内容 */
.nf-detail h3, .nf-events h3 { font-size: 12px; font-weight: 600; color: var(--text-3); margin: 10px 0 8px; }
.nf-title { font-size: 15px; font-weight: 600; word-break: break-all; }
.nf-chips { display: flex; gap: 6px; flex-wrap: wrap; margin: 6px 0 10px; }
.chip { padding: 1px 8px; border-radius: var(--r-pill); background: var(--surface-2); color: var(--text-2); font-size: 11px; }
.chip.ok { color: var(--ok); }
.chip.bad { color: var(--danger); }
.nf-kv { display: grid; grid-template-columns: repeat(4, 1fr); gap: 8px; margin-bottom: 10px; }
.nf-kv > div { padding: 8px 9px; border: 1px solid var(--border); border-radius: var(--r-sm); background: var(--surface-2); }
.nf-kv b { display: block; font-size: 15px; font-family: var(--mono); font-weight: 600; }
.nf-kv span { font-size: 11px; color: var(--text-3); }
.nf-acts { display: flex; gap: 8px; margin-bottom: 4px; }
.nf-rel { list-style: none; margin: 0 0 8px; padding: 0; }
.nf-rel li { display: flex; align-items: center; gap: 8px; padding: 6px 9px; border: 1px solid var(--border); border-radius: var(--r-sm); margin-bottom: 6px; cursor: pointer; }
.nf-rel li:hover { background: var(--surface-2); border-color: var(--border-2); }
.nf-rel .n { flex: 1; min-width: 0; font-size: 12px; overflow: hidden; text-overflow: ellipsis; white-space: nowrap; }
.nf-rel .n small { color: var(--text-3); margin-left: 4px; }
.nf-rel .n em { font-style: normal; font-size: 10px; color: var(--danger); font-weight: 700; margin-left: 4px; }
.nf-rel .m { font-family: var(--mono); font-size: 11px; color: var(--text-2); white-space: nowrap; }
.nf-rel .s { width: 7px; height: 7px; border-radius: 50%; background: var(--border-2); flex: none; }
.nf-rel .s.on { background: var(--ok); }
.nf-rel .bar2 { display: block; height: 4px; border-radius: 2px; background: var(--surface-2); margin-top: 4px; overflow: hidden; }
.nf-rel .bar2 i { display: block; height: 100%; background: var(--brand); }
.nf-none { color: var(--text-3); font-size: 12px; line-height: 1.7; margin: 0 0 10px; }
.nf-events ul { list-style: none; margin: 0; padding: 0; }
.nf-events li { display: flex; gap: 8px; font-size: 11.5px; padding: 3px 0; color: var(--text-2); }
.nf-events li .t { font-family: var(--mono); color: var(--text-3); flex: none; }
.nf-events li.new .x { color: var(--danger); font-weight: 600; }
.nf-events li.gone .x { color: var(--text-3); text-decoration: line-through; }
.nf-events li.wake .x { color: var(--ok); }

/* 表格视图 */
.nf-tablewrap { max-height: 560px; overflow: auto; }
.nf-tablewrap table { width: 100%; border-collapse: collapse; font-size: 12px; }
.nf-tablewrap th, .nf-tablewrap td { text-align: left; padding: 7px 18px; border-bottom: 1px solid var(--divider); white-space: nowrap; }
.nf-tablewrap th { position: sticky; top: 0; background: var(--surface-2); color: var(--text-3); font-weight: 600; z-index: 1; }
.nf-tablewrap td.mono { font-family: var(--mono); font-size: 11.5px; }
.pill { display: inline-block; padding: 1px 7px; border-radius: var(--r-pill); font-size: 11px; background: var(--surface-2); color: var(--text-2); }
.pill.ok { color: var(--ok); }
.pill.bad { color: var(--danger); }

/* ---------- SVG 图元：命令式创建，用 :deep 匹配 ---------- */
.nf-canvas :deep(.grid-dot) { fill: var(--border-2); opacity: 0.45; }
.nf-canvas :deep(.nf-node) { cursor: pointer; }
.nf-canvas :deep(.nf-node .card) { fill: var(--surface); stroke: var(--border-2); stroke-width: 1.2; }
.nf-canvas :deep(.nf-node text) { pointer-events: none; }
.nf-canvas :deep(.nf-node .nm) { font-size: 12.5px; font-weight: 600; fill: var(--text); }
.nf-canvas :deep(.nf-node .ns) { font-size: 11px; fill: var(--text-3); }
.nf-canvas :deep(.nf-node .kd) { font-size: 10.5px; fill: var(--text-3); }
.nf-canvas :deep(.nf-node .io) { font-size: 10.5px; fill: var(--text-2); font-family: var(--mono); }
.nf-canvas :deep(.nf-node .dot) { fill: var(--text-3); }
.nf-canvas :deep(.nf-node .ring) { fill: none; stroke: var(--text-3); stroke-width: 1.5; opacity: 0; }
.nf-canvas :deep(.nf-node.k-service .dot) { fill: var(--brand); }
.nf-canvas :deep(.nf-node.k-pod .dot) { fill: var(--ok); }
.nf-canvas :deep(.nf-node.k-host .dot) { fill: var(--warn); }
.nf-canvas :deep(.nf-node.k-trace .dot) { fill: var(--brand-hover); }
.nf-canvas :deep(.nf-node.k-service .ring) { stroke: var(--brand); }
.nf-canvas :deep(.nf-node.k-pod .ring) { stroke: var(--ok); }
.nf-canvas :deep(.nf-node.k-host .ring) { stroke: var(--warn); }
.nf-canvas :deep(.nf-node.k-trace .ring) { stroke: var(--brand-hover); }
.nf-canvas :deep(.nf-node.on .ring) { animation: nf-ring 1.8s cubic-bezier(0.2, 0.8, 0.2, 1) infinite; }
.nf-canvas :deep(.nf-node.idle) { opacity: 0.62; }
.nf-canvas :deep(.nf-node.idle .card) { stroke-dasharray: 4 3; }
.nf-canvas :deep(.nf-node.hl .card) { stroke: var(--brand); }
.nf-canvas :deep(.nf-node.sel .card) { stroke: var(--brand); stroke-width: 2; }
.nf-canvas :deep(.nf-node.dim) { opacity: 0.16; }
.nf-canvas :deep(.nf-node.enter) { animation: nf-pop 0.45s cubic-bezier(0.2, 0.8, 0.2, 1); }
.nf-canvas :deep(.nf-node .nb rect) { fill: var(--danger); }
.nf-canvas :deep(.nf-node .nb text) { font-size: 9.5px; font-weight: 700; fill: #fff; letter-spacing: 0.4px; }
.nf-canvas :deep(.ring), .nf-canvas :deep(.dot) { transform-box: fill-box; transform-origin: center; }

.nf-canvas :deep(.nf-edge .line) { fill: none; stroke: var(--text-3); stroke-width: 1.4; }
.nf-canvas :deep(.nf-edge.active .line) { stroke: var(--brand); }
.nf-canvas :deep(.nf-edge.idle .line) { stroke-dasharray: 4 4; opacity: 0.6; }
.nf-canvas :deep(.nf-edge.trace .line) { stroke: var(--brand-hover); stroke-dasharray: 2 3; }
.nf-canvas :deep(.nf-edge.new .line) { stroke: var(--danger); }
.nf-canvas :deep(.nf-edge.hl .line) { stroke-width: 2.8; }
.nf-canvas :deep(.nf-edge.dim) { opacity: 0.1; }
.nf-canvas :deep(.nf-edge .hit) { fill: none; stroke: transparent; stroke-width: 16; pointer-events: stroke; cursor: pointer; }
.nf-canvas :deep(.nf-edge .elabel) { font-size: 10px; fill: var(--text-2); font-family: var(--mono); paint-order: stroke; stroke: var(--surface); stroke-width: 4px; stroke-linejoin: round; pointer-events: none; }
.nf-canvas :deep(.nf-edge .pt) { fill: var(--brand); }
.nf-canvas :deep(.nf-edge.new .pt) { fill: var(--danger); }
.nf-canvas :deep(.nf-edge.trace .pt) { fill: var(--brand-hover); }
.mk-active { fill: var(--brand); }
.mk-idle { fill: var(--text-3); }
.mk-new { fill: var(--danger); }
.mk-trace { fill: var(--brand-hover); }

@keyframes nf-ring { 0% { opacity: 0.7; transform: scale(1); } 100% { opacity: 0; transform: scale(2.6); } }
@keyframes nf-pop { from { opacity: 0; } to { opacity: 1; } }

/* 图例 / 提示 / 悬浮卡 */
.nf-legend { position: absolute; left: 14px; bottom: 12px; display: flex; flex-direction: column; gap: 5px; padding: 9px 11px; border: 1px solid var(--border); border-radius: var(--r-sm); background: var(--surface); opacity: 0.94; font-size: 11px; color: var(--text-2); pointer-events: none; }
.nf-legend .row { display: flex; align-items: center; gap: 7px; }
.nf-legend .dot { width: 9px; height: 9px; border-radius: 50%; }
.nf-legend .ln { width: 26px; height: 0; border-top: 2px solid var(--brand); }
.nf-legend .ln.idle { border-top: 2px dashed var(--text-3); }
.nf-legend .ln.new { border-top-color: var(--danger); }
.nf-legend .ln.trace { border-top: 2px dotted var(--brand-hover); }
.nf-hint { position: absolute; right: 14px; bottom: 12px; font-size: 11px; color: var(--text-3); background: var(--surface); border: 1px solid var(--border); border-radius: var(--r-sm); padding: 6px 10px; opacity: 0.94; pointer-events: none; }
.nf-tip { position: fixed; z-index: 50; width: max-content; max-width: 340px; padding: 9px 11px; border: 1px solid var(--border-2); border-radius: var(--r-sm); background: var(--surface); box-shadow: var(--sh-md); font-size: 11.5px; pointer-events: none; }
.nf-tip .h { font-weight: 600; margin-bottom: 5px; word-break: break-all; }
.nf-tip .r { display: flex; gap: 10px; flex-wrap: wrap; color: var(--text-2); }
.nf-tip .r .k { color: var(--text-3); }
.nf-tip .r b { color: var(--text); font-family: var(--mono); font-weight: 600; }
.nf-tip .p { margin-top: 5px; padding-top: 5px; border-top: 1px dashed var(--divider); }
.nf-tip .comm { color: var(--text-3); }
</style>
