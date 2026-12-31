-- 清理已入库的代理转发边（ADR 0010 追记）。
--
-- 真机数据确认：Cilium L7 环境下 cilium-envoy（DaemonSet，hostNetwork）向后端
-- Pod 的连接会被采集为普通边，污染业务拓扑。入库侧已加 comm 黑名单过滤
-- （cilium-envoy / envoy / kube-proxy），此处清理存量。

DELETE FROM core_agent_netflows WHERE comm IN ('cilium-envoy', 'envoy', 'kube-proxy');
