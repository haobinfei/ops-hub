// 所有 HTTP 都走这里：统一 credentials 与错误归一。
// 前端只认 401（需要登录）/ 403（无权限），其余错误原样抛出，由调用方决定怎么提示。

async function request(path, options = {}) {
  const res = await fetch(path, {
    credentials: 'same-origin',
    headers: options.body ? { 'Content-Type': 'application/json' } : undefined,
    ...options,
  });
  const text = await res.text();
  let data = null;
  if (text) {
    try { data = JSON.parse(text); } catch { data = { raw: text }; }
  }
  if (!res.ok) {
    // 后端在 5xx 响应里带 request_id（见 core 的 writeErrCtx）。
    // 把它拼进 message：用户报"页面打不开"时，截图里的 id 就能直接定位日志，
    // 否则只能拿时间戳去猜，而高频接口上时间戳毫无区分度。
    let msg = (data && (data.error || data.error_description)) || `HTTP ${res.status}`;
    if (data && data.request_id) msg += `（请求号 ${data.request_id}）`;
    const err = new Error(msg);
    err.status = res.status;
    err.data = data;
    err.requestId = data && data.request_id;
    throw err;
  }
  return data;
}

export const api = {
  me: () => request('/api/v1/me'), // 能力由 core 按绑定算，不取 authd 的占位
  session: () => request('/api/v1/auth/me'),
  sso: () => request('/api/v1/auth/sso'), // 登录方式探测：飞书配置了才显示扫码入口
  login: (email, password) =>
    request('/api/v1/auth/login', { method: 'POST', body: JSON.stringify({ email, password }) }),
  logout: () => request('/api/v1/auth/logout', { method: 'POST' }),

  listUsers: () => request('/api/v1/users'),
  listTeams: () => request('/api/v1/teams'),
  // 规则中心（ADR 0003）：DB 为唯一真相源，web 直写。
  rules: () => request('/api/v1/rules'),
  ruleDetail: (id) => request(`/api/v1/rules/${encodeURIComponent(id)}`),
  ruleCheckout: (id) => request(`/api/v1/rules/${encodeURIComponent(id)}/checkout`, { method: 'POST', body: '{}' }),
  ruleRelease: (id) => request(`/api/v1/rules/${encodeURIComponent(id)}/release`, { method: 'POST', body: '{}' }),
  saveRuleDraft: (id, payload) =>
    request(`/api/v1/rules/${encodeURIComponent(id)}/draft`, { method: 'POST', body: JSON.stringify(payload) }),
  discardRuleDraft: (id) =>
    request(`/api/v1/rules/${encodeURIComponent(id)}/draft`, { method: 'DELETE' }),
  publishRules: (note = '') =>
    request('/api/v1/rules/publish', { method: 'POST', body: JSON.stringify({ note }) }),
  rollbackRules: (version, note = '') =>
    request('/api/v1/rules/rollback', { method: 'POST', body: JSON.stringify({ version, note }) }),
  ruleGraph: () => request('/api/v1/rules/graph'),
  ruleGaps: () => request('/api/v1/rules/gaps'),
  ruleVersions: () => request('/api/v1/rules/versions'),
  ruleVersion: (version) => request(`/api/v1/rules/versions/${version}`),
  tryRule: (payload) =>
    request('/api/v1/rules/try', { method: 'POST', body: JSON.stringify(payload) }),

  // 排查手册页（原配置管理，ADR 0005）：手册、合并维度、根因调查运行期配置。
  // 分支与手册的写失败一律是 400 + 原因（后端校验），页面直接把 error 显示出来 ——
  // 文案就是"哪个条件不合法"，比"保存失败"有用得多。
  configPlaybooks: () => request('/api/v1/config/playbooks'),
  saveConfigPlaybook: (payload) =>
    request('/api/v1/config/playbooks', { method: 'PUT', body: JSON.stringify(payload) }),
  deleteConfigPlaybook: (name) =>
    request(`/api/v1/config/playbooks/${encodeURIComponent(name)}`, { method: 'DELETE' }),
  // 维度回退链是**只读**的（在合并热路径上，改它等于改语义，走 PR）
  configDimensions: () => request('/api/v1/config/dimensions'),
  // 根因调查运行期配置（断点续跑参数，ADR 0004）：孤儿阈值/重试上限/续跑窗口/checkpoint TTL。
  // 读登录即可，写 iam:manage；rcad 与 rca-agent 直读同一张表，不推送。
  configRCA: () => request('/api/v1/config/rca'),
  saveConfigRCA: (payload) =>
    request('/api/v1/config/rca', { method: 'PUT', body: JSON.stringify(payload) }),
  // 节点四元组采集全局开关（ADR 0010）：读登录、写 iam:manage；agent 心跳下发。
  configNetflow: () => request('/api/v1/config/netflow'),
  saveConfigNetflow: (payload) =>
    request('/api/v1/config/netflow', { method: 'PUT', body: JSON.stringify(payload) }),
  listNetflows: (q) => request('/api/v1/netflows' + (q ? '?' + q : '')),
  netflowTopology: (q) => request('/api/v1/netflow-topology' + (q ? '?' + q : '')),

  searchUsers: (q) => request(`/api/v1/users/search?q=${encodeURIComponent(q)}`),
  addTeamMember: (teamId, ref, role) =>
    request(`/api/v1/teams/${teamId}/members`, { method: 'POST', body: JSON.stringify({ ref, role }) }),
  removeTeamMember: (teamId, userId) =>
    request(`/api/v1/teams/${teamId}/members/${userId}`, { method: 'DELETE' }),
  createUser: (payload) => request('/api/v1/users', { method: 'POST', body: JSON.stringify(payload) }),
  updateUser: (id, payload) =>
    request(`/api/v1/users/${id}`, { method: 'PATCH', body: JSON.stringify(payload) }),
  setPassword: (id, password) =>
    request(`/api/v1/users/${id}/password`, { method: 'POST', body: JSON.stringify({ password }) }),

  overview: () => request('/api/v1/overview'),

  listTickets: ({ status = '', team = '', limit = 50, offset = 0 } = {}) => {
    const q = new URLSearchParams({ limit: String(limit), offset: String(offset) });
    if (status) q.set('status', status);
    if (team) q.set('team', team);
    return request('/api/v1/tickets?' + q.toString());
  },
  getTicket: (id) => request(`/api/v1/tickets/${id}`),
  // 故障实例（方案 B）：工单详情里显示"这次故障还有哪些单"、合并依据、升级倒计时
  getIncident: (id) => request(`/api/v1/incidents/${id}`),
  listIncidents: (status = 'open', limit = 100) =>
    request(`/api/v1/incidents?status=${encodeURIComponent(status)}&limit=${limit}`),
  // 人工反馈与拆分（US-702 / US-105）：标记「并错了 / 不该抑制」、把单拆出实例
  listFeedback: (params = {}) => {
    const q = new URLSearchParams();
    if (params.kind) q.set('kind', params.kind);
    if (params.ticket_id) q.set('ticket_id', params.ticket_id);
    if (params.incident_id) q.set('incident_id', params.incident_id);
    if (params.include_revoked) q.set('include_revoked', '1');
    const s = q.toString();
    return request('/api/v1/merge-feedback' + (s ? '?' + s : ''));
  },
  createFeedback: (payload) =>
    request('/api/v1/merge-feedback', { method: 'POST', body: JSON.stringify(payload) }),
  revokeFeedback: (id) => request(`/api/v1/merge-feedback/${id}`, { method: 'DELETE' }),
  // 拆分：把单从所属实例拆出，并记排斥（同指纹不再并回该实例）
  splitTicket: (id, reason = '') =>
    request(`/api/v1/tickets/${id}/split`, { method: 'POST', body: JSON.stringify({ reason }) }),
  // 并回：拆分是可逆的。会把单并回实例**并撤销排斥记录** —— 只设归属
  // 不撤排斥的话，拒斥门会继续挡住同指纹（排斥门在建单之前查它）。
  // targetIncidentId 可选：显式指定目标实例（ADR 0002 Q5 遗留项）。
  // 留空 = 平台自动选（同键未关闭实例 → 原实例）；有值则后端校验
  // 存在 / 同 merge_key / 对目标实例有 ticket:write，不满足回 400/403。
  mergeBackTicket: (id, reason = '', targetIncidentId = '') =>
    request(`/api/v1/tickets/${id}/merge-back`, {
      method: 'POST',
      body: JSON.stringify({ reason, target_incident_id: targetIncidentId }),
    }),
  ticketEvents: (id) => request(`/api/v1/tickets/${id}/events`),
  ticketRCA: (id) => request(`/api/v1/tickets/${id}/rca`),
  triggerRCA: (id) => request(`/api/v1/tickets/${id}/rca`, { method: 'POST' }),
  acceptRCA: (id, fid) =>
    request(`/api/v1/tickets/${id}/rca/${fid}/accept`, { method: 'POST' }),
  // 实例级根因分析（ADR 0002 Q6）：一次调查覆盖该实例下全部成员工单的告警，
  // 采纳后写回整组。与工单级是两套入口、两套口径（实例级 finding 带 incident_id）。
  incidentRCA: (id) => request(`/api/v1/incidents/${id}/rca`),
  triggerIncidentRCA: (id) =>
    request(`/api/v1/incidents/${id}/rca`, { method: 'POST' }),
  acceptIncidentRCA: (id, fid) =>
    request(`/api/v1/incidents/${id}/rca/${fid}/accept`, { method: 'POST' }),
  createTicket: (payload) => request('/api/v1/tickets', { method: 'POST', body: JSON.stringify(payload) }),
  claimTicket: (id) => request(`/api/v1/tickets/${id}/claim`, { method: 'POST' }),
  assignTicket: (id, assignee_email, assignee_name) =>
    request(`/api/v1/tickets/${id}/assign`, { method: 'POST', body: JSON.stringify({ assignee_email, assignee_name }) }),
  ackTicket: (id) => request(`/api/v1/tickets/${id}/ack`, { method: 'POST', body: '{}' }),
  // 整组确认接手（ADR 0002 Q6）：实例卡片上一个按钮，一次把该实例下 open
  // 的工单全部置 in_progress。不是「一张张点」的批量版 —— 实例层只有这一个
  // 接手动作，工单页的单张 ack 仍保留（拆出来的单不属于任何实例）。
  ackIncident: (id) => request(`/api/v1/incidents/${id}/ack`, { method: 'POST', body: '{}' }),
  reopenTicket: (id, reason) =>
    request(`/api/v1/tickets/${id}/reopen`, { method: 'POST', body: JSON.stringify({ reason }) }),

  resolveTicket: (id, rootCause, resolution) =>
    request(`/api/v1/tickets/${id}/resolve`, { method: 'POST', body: JSON.stringify({ root_cause: rootCause, resolution }) }),
  closeTicket: (id, review = '') =>
    request(`/api/v1/tickets/${id}/close`, { method: 'POST', body: JSON.stringify({ review }) }),
  commentTicket: (id, body) =>
    request(`/api/v1/tickets/${id}/comments`, { method: 'POST', body: JSON.stringify({ body }) }),
  // 「申请接手」（US-302）：**与 claimTicket 是两件事** —— 它不改状态、不停升级倒计时，
  // 只是记一条事件并通知当班运维。研发点错成 claimTicket 就会把这单悄悄变成处理中。
  claimRequestTicket: (id, body = '') =>
    request(`/api/v1/tickets/${id}/claim-request`, { method: 'POST', body: JSON.stringify({ body }) }),

  // 订阅视图（US-301）：我所属团队名下 app 受影响的故障。只读。
  // 返回 { incidents, my_teams, scope_note } —— my_teams 与 scope_note 必须一起显示，
  // 否则"没故障"和"我被算成没团队"在页面上长得一模一样。
  myIncidents: () => request('/api/v1/my-incidents'),

  listAlerts: () => request('/api/v1/alerts'),
  listSilences: () => request('/api/v1/silences'),
  createSilence: (payload) =>
    request('/api/v1/silences', { method: 'POST', body: JSON.stringify(payload) }),
  deleteSilence: (id) => request(`/api/v1/silences/${id}`, { method: 'DELETE' }),
  alertRules: () => request('/api/v1/alerts/rules'),
  // 降噪度量（M0）：窗口内的事件 / 建单 / 被抑制 / 被合并
  alertMetrics: (days = 7) => request(`/api/v1/alerts/metrics?days=${days}`),
  // 分诊与升级策略：升级时长/渠道可配，重启分档与冷却期只读
  alertPolicies: () => request('/api/v1/alert-policies'),
  saveAlertPolicies: (policies) =>
    request('/api/v1/alert-policies', { method: 'PUT', body: JSON.stringify({ policies }) }),
  // 数据质量阈值告警（US-205）：阈值/样本门/冷却期可配，另带当前判定结论。
  // ⚠️ 页面**不要**自己去比 value 与 threshold —— 结论读 metrics.quality[].breaching。
  qualityAlerts: () => request('/api/v1/quality-alerts'),
  saveQualityAlerts: (policies) =>
    request('/api/v1/quality-alerts', { method: 'PUT', body: JSON.stringify({ policies }) }),
  // 值班表：谁在 now、什么时候交接。时间一律 RFC3339，服务端负责算 active_now。
  oncallShifts: () => request('/api/v1/oncall-shifts'),
  createOncallShift: (payload) =>
    request('/api/v1/oncall-shifts', { method: 'POST', body: JSON.stringify(payload) }),
  deleteOncallShift: (id) => request(`/api/v1/oncall-shifts/${id}`, { method: 'DELETE' }),
  // 轮换规则（#7 后半）：写一条规则，平台按固定间隔把班次铺出来。
  // ⚠️ 页面**不要**自己算"现在该谁" —— current / next 由后端按服务端时刻算好下发。
  // 前端算要用浏览器时钟 + 本地时区，与后端不一致时会出现"页面说张三、
  // 通知发给李四"，而这类偏差没有任何报错。
  oncallRosters: () => request('/api/v1/oncall-rosters'),
  saveOncallRoster: (payload) =>
    request('/api/v1/oncall-rosters', { method: 'POST', body: JSON.stringify(payload) }),
  applyOncallRoster: (id) => request(`/api/v1/oncall-rosters/${id}/apply`, { method: 'POST' }),
  deleteOncallRoster: (id) => request(`/api/v1/oncall-rosters/${id}`, { method: 'DELETE' }),
  listAssets: () => request('/api/v1/assets'),
  listMiddleware: () => request('/api/v1/assets/middleware'),
  listNodes: () => request('/api/v1/assets/nodes'),
  upsertServer: (hostname, payload) =>
    request(`/api/v1/assets/servers/${encodeURIComponent(hostname)}`, { method: 'PUT', body: JSON.stringify(payload) }),
  listOwners: () => request('/api/v1/assets/owners'),
  // 应用依赖（合并证据门的可见化）：谁在连哪个中间件
  listDependencies: () => request('/api/v1/assets/dependencies'),
  // 通知模板预览：飞书卡片 JSON + 邮件 HTML
  notifyPreview: (kind = 'firing', severity = 'S1') =>
    request(`/api/v1/notify/preview?kind=${kind}&severity=${severity}`),
  listIdcs: () => request('/api/v1/assets/idcs'),
  upsertIdc: (name, payload) =>
    request(`/api/v1/assets/idcs/${encodeURIComponent(name)}`, { method: 'PUT', body: JSON.stringify(payload) }),
  deleteIdc: (name) =>
    request(`/api/v1/assets/idcs/${encodeURIComponent(name)}`, { method: 'DELETE' }),
  agentInstallCommand: () => request('/api/v1/agents/install-command'),
  listAgents: () => request('/api/v1/agents'),

  // 基础设施域（Terraform）
  iacAccounts: () => request('/api/v1/iac/accounts'),
  iacCreateAccount: (payload) =>
    request('/api/v1/iac/accounts', { method: 'POST', body: JSON.stringify(payload) }),
  iacWorkspaces: () => request('/api/v1/iac/workspaces'),
  iacCreateWorkspace: (payload) =>
    request('/api/v1/iac/workspaces', { method: 'POST', body: JSON.stringify(payload) }),
  iacPatchWorkspace: (id, payload) =>
    request(`/api/v1/iac/workspaces/${id}`, { method: 'PATCH', body: JSON.stringify(payload) }),
  iacRuns: (workspaceId = '') =>
    request('/api/v1/iac/runs' + (workspaceId ? `?workspace_id=${encodeURIComponent(workspaceId)}` : '')),
  iacRun: (id) => request(`/api/v1/iac/runs/${id}`),
  iacRunLogs: (id) => request(`/api/v1/iac/runs/${id}/logs`),
  iacCreateRun: (payload) =>
    request('/api/v1/iac/runs', { method: 'POST', body: JSON.stringify(payload) }),
  iacCancelRun: (id) => request(`/api/v1/iac/runs/${id}/cancel`, { method: 'POST' }),
  iacResources: (workspaceId = '') =>
    request('/api/v1/iac/resources' + (workspaceId ? `?workspace_id=${encodeURIComponent(workspaceId)}` : '')),
  iacInventory: (accountId = '') =>
    request('/api/v1/iac/inventory' + (accountId ? `?account_id=${encodeURIComponent(accountId)}` : '')),
  iacInventoryCatalog: () => request('/api/v1/iac/inventory/catalog'),
  iacDiscover: (payload) =>
    request('/api/v1/iac/discover', { method: 'POST', body: JSON.stringify(payload) }),
  iacDriftCheck: (payload) =>
    request('/api/v1/iac/drift/check', { method: 'POST', body: JSON.stringify(payload) }),
  iacTopology: (accountId) =>
    request('/api/v1/iac/topology?account_id=' + encodeURIComponent(accountId)),
  iacInventorySync: (payload) =>
    request('/api/v1/iac/inventory/sync', { method: 'POST', body: JSON.stringify(payload) }),
  iacPatchAccount: (id, payload) =>
    request(`/api/v1/iac/accounts/${id}`, { method: 'PATCH', body: JSON.stringify(payload) }),
  iacRepair: (payload) =>
    request('/api/v1/iac/repairs', { method: 'POST', body: JSON.stringify(payload) }),
  iacDrift: (workspaceId = '') =>
    request('/api/v1/iac/drift' + (workspaceId ? `?workspace_id=${encodeURIComponent(workspaceId)}` : '')),

  // 作业域
  listJobs: () => request('/api/v1/jobs'),
  getJob: (id) => request(`/api/v1/jobs/${id}`),
  jobLogs: (id) => request(`/api/v1/jobs/${id}/logs`),
  listJobTemplates: (all = false) =>
    request('/api/v1/jobs/templates' + (all ? '?all=1' : '')),
  createJobTemplate: (payload) =>
    request('/api/v1/jobs/templates', { method: 'POST', body: JSON.stringify(payload) }),
  patchJobTemplate: (id, payload) =>
    request(`/api/v1/jobs/templates/${id}`, { method: 'PATCH', body: JSON.stringify(payload) }),
  createJob: (payload) => request('/api/v1/jobs', { method: 'POST', body: JSON.stringify(payload) }),
  cancelJob: (id) => request(`/api/v1/jobs/${id}/cancel`, { method: 'POST' }),
  deleteServer: (hostname) =>
    request(`/api/v1/assets/servers/${encodeURIComponent(hostname)}`, { method: 'DELETE' }),
  effiApps: () => request('/api/v1/effi/apps'),
  effiDelivery: (days = 7) => request(`/api/v1/effi/delivery?days=${days}`),

  // 审计流水：权限变更、审批决策都在这里
  listAudit: (limit = 50) => request(`/api/v1/audit?limit=${limit}`),

  // 权限：角色定义（只读，来自 roles.yaml）+ 团队 + 绑定
  access: () => request('/api/v1/access'),
  createGroup: (payload) => request('/api/v1/teams', { method: 'POST', body: JSON.stringify(payload) }),
  attachNamespace: (groupId, cluster, namespace) =>
    request(`/api/v1/teams/${groupId}/namespaces`, {
      method: 'POST',
      body: JSON.stringify({ cluster, namespace }),
    }),
  detachNamespace: (groupId, cluster, namespace) =>
    request(
      `/api/v1/teams/${groupId}/namespaces/${encodeURIComponent(cluster)}/${encodeURIComponent(namespace)}`,
      { method: 'DELETE' },
    ),
  addBinding: (payload) => request('/api/v1/role-bindings', { method: 'POST', body: JSON.stringify(payload) }),
  deleteBinding: (id) => request(`/api/v1/role-bindings/${id}`, { method: 'DELETE' }),

  listClients: () => request('/api/v1/clients'),
  createClient: (payload) => request('/api/v1/clients', { method: 'POST', body: JSON.stringify(payload) }),
  updateClient: (id, payload) =>
    request(`/api/v1/clients/${encodeURIComponent(id)}`, { method: 'PATCH', body: JSON.stringify(payload) }),
  deleteClient: (id) => request(`/api/v1/clients/${encodeURIComponent(id)}`, { method: 'DELETE' }),

  // 发布域（PRD 07 v0.13）
  releaseApps: () => request('/api/v1/release-apps'),
  releaseApp: (id) => request(`/api/v1/release-apps/${encodeURIComponent(id)}`),
  createReleaseApp: (payload) =>
    request('/api/v1/release-apps', { method: 'POST', body: JSON.stringify(payload) }),
  updateReleaseApp: (id, payload) =>
    request(`/api/v1/release-apps/${encodeURIComponent(id)}`, { method: 'PUT', body: JSON.stringify(payload) }),
  archiveReleaseApp: (id) =>
    request(`/api/v1/release-apps/${encodeURIComponent(id)}`, { method: 'DELETE' }),
  updateReleaseCredential: (id, payload) =>
    request(`/api/v1/release-apps/${encodeURIComponent(id)}/credential`, { method: 'PUT', body: JSON.stringify(payload) }),
  releaseRepoFiles: (payload) =>
    request('/api/v1/release-apps/repo-files', { method: 'POST', body: JSON.stringify(payload) }),
  releaseScan: (payload) =>
    request('/api/v1/release-apps/scan', { method: 'POST', body: JSON.stringify(payload) }),
  releaseCheck: (payload) =>
    request('/api/v1/release-apps/check', { method: 'POST', body: JSON.stringify(payload) }),
  releaseOrders: (app = '', state = '') =>
    request(`/api/v1/releases?app=${encodeURIComponent(app)}${state ? `&state=${encodeURIComponent(state)}` : ''}`),
  createReleaseOrder: (payload) =>
    request('/api/v1/releases', { method: 'POST', body: JSON.stringify(payload) }),
  releaseOrder: (id) => request(`/api/v1/releases/${encodeURIComponent(id)}`),
  releaseAct: (id, action, payload = {}) =>
    request(`/api/v1/releases/${encodeURIComponent(id)}/${action}`, { method: 'POST', body: JSON.stringify(payload) }),
  deliveryVersions: (app = '') =>
    request(`/api/v1/delivery/versions?app=${encodeURIComponent(app)}`),
  // Argo CD Application 列表（向导「绑定 Argo CD 应用」下拉；参数可选按 release-unit 过滤）
  deliveryArgoApps: (releaseUnit = '') =>
    request(`/api/v1/delivery/argo-apps${releaseUnit ? `?releaseUnit=${encodeURIComponent(releaseUnit)}` : ''}`),
  refreshDeliveryVersions: (app = '') =>
    request(`/api/v1/delivery/versions/refresh?app=${encodeURIComponent(app)}`, { method: 'POST', body: '{}' }),
  deliverySides: (app = '') =>
    request(`/api/v1/delivery/sides?app=${encodeURIComponent(app)}`),
};
