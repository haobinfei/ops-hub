// 数据入口的唯一出口。
//
// 作业域已经接了真实接口（返回 Promise），其余仍是示例数据。
// 约定：每个方法返回纯数据，不做权限过滤（过滤在视图/store 里用 can() 做）。
import { api } from './api';
import {
  ALERTS, RELEASES, ASSETS, CLIENTS, CHANGES, ROLES, PEOPLE, INDEX,
} from '../data/mock';

export const ds = {
  alerts: () => ALERTS,
  releases: () => RELEASES,
  assets: () => ASSETS,
  clients: () => CLIENTS,
  changes: () => CHANGES,
  roles: () => ROLES,
  people: () => PEOPLE,
  searchIndex: () => INDEX,

  // 作业域：走真实接口。作业是唯一「点一下会改变世界」的域，
  // 它必须接真后端，示例数据在这里没有意义（也是唯一不能靠 mock 演示的域）。
  jobs: () => api.listJobs().then((r) => r.jobs || []),
  jobTemplates: (all = false) =>
    api.listJobTemplates(all).then((r) => r.templates || []),
  createJobTemplate: (payload) => api.createJobTemplate(payload),
  toggleJobTemplate: (id, enabled) => api.patchJobTemplate(id, { enabled }),
  job: (id) => api.getJob(id),
  jobLogs: (id) => api.jobLogs(id).then((r) => r.lines || []),
  createJob: (payload) => api.createJob(payload),
  cancelJob: (id) => api.cancelJob(id),
  // 目标选择用：只保留在线 agent（离线的选了也跑不了，服务端也会拒）
  agents: () => api.listAgents().then((r) => r.agents || []),

  // 基础设施域：全走真实接口。这个域没有「示例数据」的意义 ——
  // 一条假的工作区会让人以为资源真的被纳管了。
  iacAccounts: () => api.iacAccounts().then((r) => r.accounts || []),
  iacCreateAccount: (payload) => api.iacCreateAccount(payload).then((r) => r.account),
  iacWorkspaces: () => api.iacWorkspaces().then((r) => ({
    workspaces: r.workspaces || [], teams: r.teams || [], global: !!r.global,
  })),
  iacCreateWorkspace: (payload) => api.iacCreateWorkspace(payload).then((r) => r.workspace),
  iacPatchWorkspace: (id, payload) => api.iacPatchWorkspace(id, payload),
  iacRuns: (wsID) => api.iacRuns(wsID).then((r) => r.runs || []),
  iacRun: (id) => api.iacRun(id).then((r) => r.run),
  iacRunLogs: (id) => api.iacRunLogs(id).then((r) => r.lines || []),
  iacCreateRun: (payload) => api.iacCreateRun(payload).then((r) => r.run),
  iacCancelRun: (id) => api.iacCancelRun(id),
  iacResources: (wsID) => api.iacResources(wsID).then((r) => r.resources || []),
  iacDrift: (wsID) => api.iacDrift(wsID).then((r) => r.items || []),
  // 清单与拓扑：ds 是视图唯一的数据入口，新增接口必须在这里也补一行 ——
  // 只在 api.js 里加，视图调 ds.xxx 会得到 "is not a function"，
  // 而且报错在运行时，构建完全不会提醒。
  iacInventory: (accountId) => api.iacInventory(accountId).then((r) => r.items || []),
  iacInventoryCatalog: () => api.iacInventoryCatalog(),
  iacInventorySync: (payload) => api.iacInventorySync(payload),
  iacPatchAccount: (id, payload) => api.iacPatchAccount(id, payload),
  iacRepair: (payload) => api.iacRepair(payload),
  iacTopology: (accountId) => api.iacTopology(accountId),
  iacDriftCheck: (payload) => api.iacDriftCheck(payload),
  iacDiscover: (payload) => api.iacDiscover(payload),
};
