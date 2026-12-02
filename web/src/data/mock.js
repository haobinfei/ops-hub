// 尚未接入后端的域用这份示例数据。接入时按域替换即可，
// 视图层只依赖数据结构，不依赖来源。

export const SITES = {
  home:    { name: '概览', path: '/home', cap: null },
  approve: { name: '审批', path: '/approve', cap: null },
  alert:   { name: '告警', path: '/alert', cap: 'alert:read' },
  job:     { name: '作业', path: '/job', cap: 'job:read' },
  release: { name: '效能', path: '/release', cap: 'release:read' },
  asset:   { name: '资产', path: '/asset', cap: 'asset:read' },
  iam:     { name: '用户与权限', path: '/iam', cap: 'iam:manage' },
};

export const DOMAINS = [
  { key: 'alert', name: '告警', caps: [
    { c: 'alert:read', d: '查看告警、规则与状态' },
    { c: 'alert:silence', d: '新建静默、关闭告警' },
  ]},
  { key: 'job', name: '作业', caps: [
    { c: 'job:read', d: '查看模板与执行记录' },
    { c: 'job:execute', d: '发起作业' },
    { c: 'job:approve', d: '审批他人提交的作业' },
  ]},
  { key: 'release', name: '效能', caps: [
    { c: 'release:read', d: '查看发布单与灰度' },
    { c: 'release:create', d: '创建发布单' },
    { c: 'release:approve', d: '审批发布' },
  ]},
  { key: 'asset', name: '资产', caps: [
    { c: 'asset:read', d: '查看台账与依赖' },
    { c: 'asset:export', d: '导出数据' },
    { c: 'asset:write', d: '修改归属与标签' },
  ]},
  { key: 'iam', name: '平台', caps: [
    { c: 'iam:manage', d: '管理用户、角色与权限' },
    { c: 'audit:read', d: '查看审计流水' },
  ]},
];

export const ALL_CAPS = DOMAINS.flatMap((d) => d.caps.map((x) => x.c));

export const CAP_DOMAIN = DOMAINS.reduce((acc, d) => {
  d.caps.forEach((x) => { acc[x.c] = d.key; });
  return acc;
}, {});

export const ROLES = [
  { id: 'sre', name: 'SRE', builtin: true, desc: '平台与中间件的全部能力，可审批高风险作业', caps: [...ALL_CAPS] },
  { id: 'oncall', name: '值班 oncall', builtin: true, desc: '能处置告警、执行常规作业，不参与审批',
    caps: ['alert:read', 'alert:silence', 'job:read', 'job:execute', 'release:read', 'asset:read'] },
  { id: 'release', name: '发布工程师', builtin: true, desc: '负责发布单与灰度，作业域只读',
    caps: ['alert:read', 'job:read', 'release:read', 'release:create', 'release:approve', 'asset:read'] },
  { id: 'audit', name: '只读审计', builtin: true, desc: '只读作业、效能、资产，不含告警域',
    caps: ['job:read', 'release:read', 'asset:read', 'audit:read'] },
];

export const PEOPLE = [
  { id: 'fei', name: '费皓斌', avatar: '费', account: 'fei.haobin', group: 'sre', roleId: 'sre', active: true, last: '刚刚' },
  { id: 'li', name: '李维', avatar: '李', account: 'li.wei', group: 'sre', roleId: 'oncall', active: true, last: '26 分钟前' },
  { id: 'wang', name: '王锐', avatar: '王', account: 'wang.rui', group: 'release', roleId: 'release', active: true, last: '1 小时前' },
  { id: 'chen', name: '陈静', avatar: '陈', account: 'chen.jing', group: 'audit', roleId: 'audit', active: true, last: '昨天' },
  { id: 'zhao', name: '赵磊', avatar: '赵', account: 'zhao.lei', group: 'sre', roleId: 'audit', active: false, last: '3 天前' },
];

export const PAGES = {
  alert: [
    { k: 'active', n: '活跃告警', done: true },
    { k: 'rules', n: '规则', d: [
      '规则清单：PromQL、for、阈值、所属团队（只读，源在 alerting/rules/*.yaml）',
      '改动一律跳 Git / MR，这里不提供编辑入口',
      '每条规则最近 7 天的触发次数与误报标记',
      '规则与 runbook 的绑定关系',
    ]},
    { k: 'silence', n: '静默', d: [
      '静默列表：匹配的 label、范围、到期时间、发起人',
      '到期自动解除，不留永久静默',
      '静默期间被抑制的告警条数',
    ]},
    { k: 'notify', n: '通知与值班', d: [
      '值班表：谁在 now、下一次交接时间',
      '路由规则：哪个团队走哪个渠道',
      '升级策略与送达成功率',
    ]},
  ],
  job: [
    { k: 'runs', n: '执行记录', done: true },
    { k: 'library', n: '作业库', done: true },
    { k: 'audit', n: '审计', d: [
      '谁、什么时候、对什么目标、参数是什么、退出码多少',
      '失败与中止的原因分类',
      '能不能重放：同样参数再执行一次会怎样',
    ]},
  ],
  release: [
    { k: 'list', n: '发布单', done: true },
    { k: 'canary', n: '灰度看板', d: [
      '5xx 比例、p99、样本数三条曲线，和阈值画在同一张图上',
      '观察窗剩余时间、当前流量比例',
      '判据不达标时的自动回滚入口',
    ]},
    { k: 'history', n: '版本历史', d: [
      '版本时间线：谁发的、关联哪条 MR、合入了哪些 commit',
      '每个版本在各环境的当前状态',
      '回滚到任意历史版本的操作入口',
    ]},
    { k: 'matrix', n: '应用矩阵', d: [
      '应用 × 环境 的网格，格子里是当前版本 + 健康度',
      '一眼看出哪个环境落后了几个版本',
      '跨环境差异对比（配置、镜像、副本）',
    ]},
  ],
  // 服务域 = 业务应用（有负责人、有等级、有上下游依赖的那一层）
  service: [
    { k: 'list', n: '应用', done: true },
  ],
  // 资产域 = 基础设施（中间件、服务器、机房）
  // 服务器在前：这块的日常入口是「哪台机器出问题」，不是「哪个中间件」
  asset: [
    { k: 'nodes', n: '服务器', done: true },
    { k: 'middleware', n: '中间件', done: true },
  ],
};

export const ALERTS = [
  { lv: 'P1', t: 'serving p99 5xx 比例 2.3%', tg: 'serving-next', du: '6 分钟', act: '去作业', go: 'job/library' },
  { lv: 'P1', t: 'PG 连接数 174 / 200（87%）', tg: 'pg-ha-primary', du: '12 分钟', act: '连接池自检', go: 'job/library' },
  { lv: 'P2', t: 'Loki 丢弃日志突增', tg: 'obs', du: '18 分钟', act: '看日志', go: 'alert' },
  { lv: 'P3', t: '证书 21 天后到期', tg: '*.ss-vip.cn', du: '2 小时', act: '建工单', go: 'asset' },
];

export const JOBS = [
  { id: 1025, name: '清 Redis 缓存', tg: 'redis-0', st: 'pending', by: '王锐', du: '—', at: '15:20', apr: '—',
    reason: '大促预热，清掉旧 session 前缀。',
    params: [['实例', 'redis-0'], ['前缀', 'session:'], ['dry-run', '是']], logs: [] },
  { id: 1024, name: 'PG 表 VACUUM', tg: 'pg-ha', st: 'ok', by: '费皓斌', du: '1m 12s', at: '14:02', apr: '—',
    reason: '对账耗时从 19s 涨到 60s，先回收死元组。',
    params: [['数据库', 'appdb'], ['表', 'public.orders'], ['ANALYZE', '是']],
    logs: [
      ['info', '连接 pg-ha-primary / appdb'],
      ['run', 'VACUUM (ANALYZE) public.orders'],
      ['run', '扫描 1,284,331 行，死元组 214,882'],
      ['ok', '回收 1.2GB，统计信息已更新'],
      ['ok', '作业结束，退出码 0'],
    ]},
  { id: 1023, name: '清 Redis 缓存', tg: 'redis-0', st: 'run', by: '费皓斌', du: '—', at: '15:18', apr: '李维',
    reason: '测试环境验证过，清理测试账号残留的 session。',
    params: [['实例', 'redis-0'], ['前缀', 'session:'], ['dry-run', '否']],
    logs: [
      ['info', '连接 redis-0 (10.43.12.7:6379)'],
      ['run', 'SCAN MATCH session:* → 命中 8,204 keys'],
      ['run', '批次 4/9 已删除 3,600 keys'],
    ]},
  { id: 1022, name: '调整副本数', tg: 'serving-next', st: 'pending', by: '李维', du: '—', at: '15:10', apr: '—',
    reason: '压测要跑 500 并发，绿侧先加一个副本。',
    params: [['目标', 'serving-next'], ['副本数', '3']], logs: [] },
  { id: 1020, name: 'PG 逻辑备份', tg: 'pg-ha', st: 'bad', by: '费皓斌', du: '3m 05s', at: '08:40', apr: '—',
    reason: '每日例行备份。',
    params: [['数据库', 'appdb'], ['保留天数', '7']],
    logs: [
      ['info', '开始 pg_dump appdb'],
      ['run', '已导出 42%'],
      ['err', '上传对象存储失败：connection reset by peer'],
      ['err', '重试 3 次后仍失败，退出码 1'],
    ]},
];

export const TPLS = [
  { n: 'PG 表 VACUUM', d: '回收死元组，对账慢了先跑这个', r: 'low', tag: '低风险' },
  { n: '建索引（CONCURRENTLY）', d: '在线建索引，不锁表，需审批', r: 'mid', tag: '中风险' },
  { n: '清 Redis 缓存', d: '按前缀删除，必须双人审批', r: 'high', tag: '高风险' },
  { n: '调整副本数', d: '写 Git 改副本，注意池子乘积', r: 'high', tag: '高风险' },
  { n: '滚动重启', d: 'restartedAt 属于 drift，窗口是两段', r: 'high', tag: '高风险' },
  { n: '清理已完成 Job', d: '清掉 Completed / Failed 的 Job', r: 'low', tag: '低风险' },
];

export const RELEASES = [
  { v: 'v1.8.3', app: 'serving-next', st: 'run', sl: '灰度 10% 观察中', by: '费皓斌', tm: '21 分钟' },
  { v: 'v1.9.0', app: 'home-edge', st: 'warn', sl: '待审批', by: '王锐', tm: '1 小时' },
  { v: 'v1.8.2', app: 'serving', st: 'ok', sl: '已完成', by: '李维', tm: '昨天' },
  { v: 'v1.7.9', app: 'home-edge', st: 'bad', sl: '已回滚', by: '王锐', tm: '2 天前' },
];

export const ASSETS = [
  { n: 'serving', k: '服务', env: 'k8s-test', own: '费皓斌', in: '3 实例', dep: 'pg-ha, redis-0', ch: '12 分钟前' },
  { n: 'pg-ha', k: '中间件', env: '本地集群', own: '李维', in: '1 主 1 备', dep: '—', ch: '今天 14:02' },
  { n: 'redis-0', k: '中间件', env: '本地集群', own: '李维', in: '1 实例', dep: '—', ch: '昨天' },
  { n: 'home-edge', k: '服务', env: 'k8s-test', own: '王锐', in: '2 实例', dep: 'pg-ha', ch: '3 天前' },
  { n: 'gitops', k: '平台组件', env: '本地集群', own: '费皓斌', in: '—', dep: '—', ch: '8 分钟前' },
];

export const APPROVALS = [
  { id: 'AP-2211', d: '作业', domain: 'job', cap: 'job:approve', go: '/job/runs/1022',
    t: '调整副本数 · serving-next', by: '李维', wait: 27, sla: 30, risk: 'high',
    reason: '压测要跑 500 并发，绿侧先加一个副本。',
    impact: '绿侧 2 → 3 副本，连接池 3 × 101 = 303，超过 PG 的 max_connections(200)',
    params: [{ k: '目标', v: 'serving-next', def: 'serving' }, { k: '副本数', v: '3', def: '2' }],
    hist: { n: 6, ok: 5, avg: '42s', note: '上一次未同步调 PG 参数，连接被拒，5 分钟后恢复' } },
  { id: 'AP-2210', d: '作业', domain: 'job', cap: 'job:approve', go: '/job/runs/1025',
    t: '清 Redis 缓存 · redis-0', by: '王锐', wait: 22, sla: 30, risk: 'high',
    reason: '大促预热，清掉旧 session 前缀，预计释放 8200 个 key。',
    impact: '按 session: 前缀删除 8204 个 key，redis-0 上的用户会被踢下线重新登录',
    params: [{ k: '实例', v: 'redis-0', def: 'redis-0' }, { k: '前缀', v: 'session:', def: '（空）' }, { k: 'dry-run', v: '否', def: '是' }],
    hist: { n: 9, ok: 9, avg: '12s', note: '近 30 天无事故' } },
  { id: 'AP-2209', d: '效能', domain: 'release', cap: 'release:approve', go: '/release/list',
    t: 'v1.9.0 home-edge · 升主侧', by: '王锐', wait: 68, sla: 60, risk: 'mid',
    reason: '绿侧观察 40 分钟，5xx 0.02%，p99 210ms，判据全过。',
    impact: '主侧 100% 流量切到 v1.9.0，旧版本保留 30 分钟可回滚',
    params: [{ k: '版本', v: 'v1.9.0', def: 'v1.8.7' }, { k: '目标', v: 'serving', def: 'serving-next' }],
    hist: { n: 12, ok: 11, avg: '—', note: '1 次回滚：v1.8.4 因 5xx 超阈值' } },
  { id: 'AP-2208', d: '资产', domain: 'asset', cap: 'asset:write', go: '/asset/list',
    t: 'pg-ha 归属变更', by: '王锐', wait: 180, sla: 240, risk: 'low',
    reason: '李维接手中间件，把 owner 从王锐转给李维。',
    impact: '只改台账里的 owner 字段，不影响运行中的实例',
    params: [{ k: '对象', v: 'pg-ha', def: '（空）' }, { k: 'owner', v: '李维', def: '王锐' }],
    hist: { n: 3, ok: 3, avg: '—', note: '归属变更不影响可用性' } },
  { id: 'AP-2207', d: '作业', domain: 'job', cap: 'job:approve', go: '/job/runs',
    t: '清理已完成 Job · fault-demo', by: '定时任务', wait: 4, sla: 60, risk: 'low',
    reason: '每日清理，保留最近 3 个。',
    impact: '删除 fault-demo 下 12 个 Completed 状态的 Job，不影响运行中的',
    params: [{ k: '命名空间', v: 'fault-demo', def: '（空）' }, { k: '保留', v: '3', def: '3' }],
    hist: { n: 30, ok: 30, avg: '11s', note: '同类作业从未失败' } },
  { id: 'AP-2206', d: '作业', domain: 'job', cap: 'job:approve', go: '/job/runs',
    t: '清理已完成 Job · obs', by: '定时任务', wait: 4, sla: 60, risk: 'low',
    reason: '每日清理，保留最近 3 个。',
    impact: '删除 obs 下 7 个 Completed 状态的 Job',
    params: [{ k: '命名空间', v: 'obs', def: '（空）' }, { k: '保留', v: '3', def: '3' }],
    hist: { n: 30, ok: 29, avg: '9s', note: '1 次超时，重跑成功' } },
];

export const CLIENTS = [
  { name: '运维中枢（壳）', clientId: 'ops-shell', type: 'public + PKCE',
    redirect: 'https://ops.local/auth/callback', scopes: ['openid', 'profile', 'groups', 'caps'], status: 'active', last: '2 分钟前' },
  { name: 'Grafana', clientId: 'grafana', type: 'confidential',
    redirect: 'https://grafana.ops.local/login/generic_oauth', scopes: ['openid', 'email', 'groups'], status: 'active', last: '5 分钟前' },
  { name: '作业 CLI', clientId: 'job-cli', type: 'confidential',
    redirect: 'http://127.0.0.1:8123/callback', scopes: ['openid', 'caps'], status: 'active', last: '1 小时前' },
  { name: '旧 Wiki', clientId: 'wiki-legacy', type: 'confidential',
    redirect: 'http://wiki.ops.local/oauth2/callback', scopes: ['openid', 'profile'], status: 'disabled', last: '32 天前' },
];

export const CHANGES = [
  { t: '今天 15:12', who: '费皓斌', text: '把「王锐」从 SRE 调整为 发布工程师' },
  { t: '昨天 20:04', who: '费皓斌', text: '给角色「值班 oncall」移除 job:approve' },
  { t: '11-26 10:31', who: '李维', text: '新建角色「只读审计」' },
  { t: '11-26 10:28', who: '李维', text: '把「陈静」加入 只读审计' },
];

export const INDEX = [
  { d: '告警', cap: 'alert:read', t: 'serving p99 5xx 比例 2.3%', s: 'P1 · serving-next · 6 分钟', go: '/alert/active' },
  { d: '告警', cap: 'alert:read', t: 'PG 连接数 87%', s: 'P1 · pg-ha-primary · 12 分钟', go: '/alert/active' },
  { d: '告警', cap: 'alert:read', t: '证书 21 天后到期', s: 'P3 · *.ss-vip.cn', go: '/alert/active' },
  { d: '作业', cap: 'job:read', t: 'PG 表 VACUUM', s: '模板 · pg-ha · 低风险', go: '/job/library' },
  { d: '作业', cap: 'job:read', t: '#1024 PG 表 VACUUM', s: '成功 · 费皓斌 · 1m 12s', go: '/job/runs/1024' },
  { d: '作业', cap: 'job:read', t: '滚动重启', s: '模板 · 高风险 · 需双人审批', go: '/job/library' },
  { d: '效能', cap: 'release:read', t: 'v1.8.3 serving-next', s: '灰度 10% 观察中', go: '/release/list' },
  { d: '效能', cap: 'release:read', t: 'v1.9.0 home-edge', s: '待审批 · 王锐', go: '/release/list' },
  { d: '资产', cap: 'asset:read', t: 'serving', s: '服务 · k8s-test · owner 费皓斌', go: '/asset/list' },
  { d: '资产', cap: 'asset:read', t: 'pg-ha', s: '中间件 · 本地集群 · owner 李维', go: '/asset/list' },
  { d: '资产', cap: 'asset:read', t: 'redis-0', s: '中间件 · 本地集群 · owner 李维', go: '/asset/list' },
];

export const STATE_META = {
  pending_approval: { cls: 'warn', label: '待审批' },
  queued: { cls: 'idle', label: '排队中' },
  running: { cls: 'run', label: '运行中' },
  succeeded: { cls: 'ok', label: '成功' },
  failed: { cls: 'bad', label: '失败' },
  aborted: { cls: 'idle', label: '已中止' },
  // 作业域的五个新状态。lost 与 unknown 语义不同，不能都叫「失败」：
  //   lost    = 确定没跑成，可以重跑
  //   unknown = 不知道跑没跑，只能人判
  partial: { cls: 'warn', label: '部分失败' },
  canceled: { cls: 'idle', label: '已取消' },
  lost: { cls: 'bad', label: '失联' },
  unknown: { cls: 'warn', label: '结果未知' },
  ok: { cls: 'ok', label: '成功' },
  run: { cls: 'run', label: '运行中' },
  pending: { cls: 'warn', label: '待审批' },
  bad: { cls: 'bad', label: '失败' },
  warn: { cls: 'warn', label: '待审批' },
  idle: { cls: 'idle', label: '已结束' },
};
