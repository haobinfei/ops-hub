// 域注册表：新增一个域只改这里 + 加一个 view 文件。
// 路由、侧栏、状态栏都从这份表推导，不再各写一份。
import { PAGES } from './data/mock';

export const DOMAINS = [
  {
    key: 'home', name: '概览', path: '/', pattern: '/', icon: 'home', group: 'workbench', kind: 'shell',
    cap: null, pages: [], view: () => import('./views/Home.vue'),
  },
  {
    key: 'ticket', name: '工单', path: '/ticket', pattern: '/ticket/:id?', icon: 'ticket', group: 'domain', kind: 'service',
    cap: 'ticket:read', pages: [], view: () => import('./views/Tickets.vue'),
  },
  {
    key: 'alert', name: '告警', path: '/alert', pattern: '/alert/:page?', icon: 'bell', group: 'domain', kind: 'service',
    cap: 'alert:read', pages: PAGES.alert, view: () => import('./views/Alert.vue'),
  },
  {
    // 订阅视图（PRD 02 · US-301~302）：研发/业务侧**只读**的「我受影响的故障」。
    //
    // 为什么是独立一个域，而不是塞进「工单」或「告警」的子页：
    //   - 权限档不同。这里只需要 `ticket:read`（+ 评论用的 ticket:comment），
    //     **不需要 alert:read**。塞进告警域的话，没有告警权限的研发根本进不去 ——
    //     而 E3 的目的正是"研发收到通知后要能点进去看，否则还是问运维"。
    //   - 只读。工单域有认领/解决/关闭等写操作，把只读视图放进去等于把
    //     "能不能写"和"要不要显示"混成一个判断。
    //
    // cap 用 ticket:read（不是 alert:read）：与后端 handleMyIncidents 的判权一致，
    // 两边不一致会出现"导航里看得见、点进去 403"这种最难查的错。
    key: 'my-incident', name: '我受影响的故障', path: '/my-incident', pattern: '/my-incident',
    icon: 'radar', group: 'domain', kind: 'service',
    cap: 'ticket:read', pages: [], view: () => import('./views/MyIncidents.vue'),
  },
  {
    key: 'job', name: '作业', path: '/job', pattern: '/job/:page?/:id?', icon: 'terminal', group: 'domain', kind: 'service',
    cap: 'job:read', pages: PAGES.job, view: () => import('./views/Job.vue'),
  },
  {
    key: 'release', name: '效能', path: '/release', pattern: '/release/:page?', icon: 'rocket', group: 'domain', kind: 'service',
    cap: 'release:read', pages: PAGES.release, view: () => import('./views/Release.vue'),
  },
  {
    key: 'service', name: '服务', path: '/service', pattern: '/service/:page?', icon: 'layers', group: 'domain', kind: 'service',
    cap: 'asset:read', pages: PAGES.service, view: () => import('./views/Service.vue'),
  },
  {
    key: 'asset', name: '资产', path: '/asset', pattern: '/asset/:page?', icon: 'server', group: 'domain', kind: 'service',
    cap: 'asset:read', pages: PAGES.asset, view: () => import('./views/Asset.vue'),
  },
  {
    key: 'iac', name: '基础设施', path: '/iac', pattern: '/iac/:page?/:id?', icon: 'cloud', group: 'domain', kind: 'service',
    cap: 'iac:read', pages: [
      // 工作区不再作为用户概念：它是 state 边界，属于内部实现。
      // 资源现状看「资源与拓扑」，发生过什么看「运行记录」。
      { k: 'resources', n: '资源与拓扑', done: true },
      { k: 'runs', n: '运行记录', done: true },
      { k: 'accounts', n: '云账号', done: true },
    ], view: () => import('./views/Iac.vue'),
  },
  {
    key: 'iam', name: '用户与权限', path: '/iam', pattern: '/iam/:tab?', icon: 'shield', group: 'admin', kind: 'shell',
    cap: 'iam:manage', pages: [], view: () => import('./views/Iam.vue'),
  },
  {
    // 规则中心（ADR 0003）：规则 / 因果全图 / 覆盖缺口 / 版本历史。
    // 编辑权 alert:write（与后端写接口判权一致）；域入口按 alert:write 可见。
    key: 'rules', name: '规则与收敛配置', path: '/rules', pattern: '/rules/:page?',
    icon: 'sliders-horizontal', group: 'admin', kind: 'service',
    cap: 'alert:write', pages: PAGES.rules, view: () => import('./views/Rules.vue'),
  },
  {
    // 配置管理（PRD 05 #17 / M6）：判定分支、排查手册、合并维度。
    //
    // 为什么不塞进「故障树」页当子页：那边是一张画布（类别怎么连），
    // 这里是三类表单（每类怎么判定、RCA 看哪些手册、按什么维度合并）。
    // 混在一起会让人以为它们是一件事，而三块的修改频率与影响面完全不同。
    // 权限沿用 iam:manage（与故障树同档）：能改树的人才能改这些。
    key: 'config', name: '配置管理', path: '/config', pattern: '/config/:page?', icon: 'sliders-horizontal',
    group: 'admin', kind: 'service', cap: 'iam:manage', pages: PAGES.config,
    view: () => import('./views/Config.vue'),
  },
  {
    // 模型建议（PRD 05 #18 / M7~M9，US-801~809）。
    //
    // 为什么与「配置管理」分成两页而不是塞进去当子页：
    //   - 配置管理页是"人写配置"，这一页是"模型出建议、人审"。混在一起的话，
    //     页面上分不清哪些配置是人定的、哪些是模型建议来的 —— 而后者默认
    //     处于影子模式、**没有生效**，这是最需要说清的一件事。
    //   - 采纳会真的改配置表，但**纪律判定完全不同**（禁区永不自动）。
    //     放在配置页的"新建"旁边，人会以为它和手填是同一种操作。
    //
    // 权限沿用 iam:manage（与配置管理、故障树同档）：能改配置的人才能采纳。
    key: 'model', name: '模型建议', path: '/model', pattern: '/model/:page?', icon: 'sparkles',
    group: 'admin', kind: 'service', cap: 'iam:manage', pages: PAGES.model,
    view: () => import('./views/Model.vue'),
  },
];

export const GROUPS = [
  { key: 'workbench', name: '工作台' },
  { key: 'domain', name: '运维域' },
  { key: 'admin', name: '管理' },
];

export const byKey = (key) => DOMAINS.find((d) => d.key === key) || null;

/** 当前路由属于哪个域（用于侧栏高亮与状态栏文案） */
export function domainOfPath(path) {
  const key = path.split('/')[1] || 'home';
  return byKey(key) || byKey('home');
}

/** 域内当前页（未指定时落到第一页） */
export function pageOf(domain, param) {
  if (!domain.pages.length) return null;
  return domain.pages.find((p) => p.k === (param || domain.pages[0].k)) || domain.pages[0];
}
