package core

// 资源作用域：core_team_ns 的 (cluster, namespace) → 团队名 归属。
//
// 主键是 (cluster, namespace)，cluster='*' 是通配行（所有集群都生效）：
// 精确行优先于通配行；同一 namespace 在不同集群可以归不同团队。
// 存量数据在 0067 迁移里回填为 '*'，升级后原归属不失效。

import (
	"context"
	"sort"
)

// clusterNS 是一次告警/资产上的「集群 + 命名空间」二元组。
// Cluster 为空表示上游标签没带 cluster（只能命中通配行）。
type clusterNS struct {
	Cluster   string `json:"cluster"`
	Namespace string `json:"namespace"`
}

// teamScopes 是 (cluster, namespace) → 团队名的内存映射。
type teamScopes struct {
	exact map[[2]string]string // (cluster, namespace) → team_name
	wild  map[string]string    // namespace → team_name（cluster='*'）
}

// TeamOf 查某个 (cluster, namespace) 归哪个团队；没有归属返回空串。
// 精确匹配优先，回退到 '*' 通配行。cluster 为空时只命通配行。
func (sc teamScopes) TeamOf(cluster, namespace string) string {
	if t, ok := sc.exact[[2]string{cluster, namespace}]; ok {
		return t
	}
	return sc.wild[namespace]
}

// loadTeamScopes 读取整张 core_team_ns（表很小，十几行）。
func (s *Server) loadTeamScopes(ctx context.Context) (teamScopes, error) {
	sc := teamScopes{exact: map[[2]string]string{}, wild: map[string]string{}}
	rows, err := s.db.Query(ctx, `SELECT cluster, namespace, team_name FROM core_team_ns`)
	if err != nil {
		return sc, err
	}
	defer rows.Close()
	for rows.Next() {
		var cluster, ns, team string
		if err := rows.Scan(&cluster, &ns, &team); err != nil {
			return sc, err
		}
		if cluster == "*" {
			sc.wild[ns] = team
		} else {
			sc.exact[[2]string{cluster, ns}] = team
		}
	}
	return sc, rows.Err()
}

// scopeClusterOption 是团队页「挂载命名空间」下拉的选项：一个集群及其 namespace 列表。
type scopeClusterOption struct {
	Cluster    string   `json:"cluster"`
	Namespaces []string `json:"namespaces"`
}

// scopeOptions 返回「集群 → 可用 namespace」下拉选项。
//
// 以指标里的 kube_namespace_labels 为准，并并入 core_team_ns 已挂载的条目：
// 指标查不到 / 指标后端不可用时，已挂载的仍然留在选项里，不会从下拉里消失。
// cluster='*' 的通配行不进 clusters（前端固定提供「所有集群」选项并取全集群 namespace 并集），
// 它们单独放在 wildcardNamespaces 里，保证指标不可用时通配挂载仍有候选可選。
func (s *Server) scopeOptions(ctx context.Context) ([]scopeClusterOption, []string) {
	set := map[string]map[string]bool{}
	wildSet := map[string]bool{}
	add := func(cluster, ns string) {
		if cluster == "" || ns == "" {
			return
		}
		if cluster == "*" {
			wildSet[ns] = true
			return
		}
		if set[cluster] == nil {
			set[cluster] = map[string]bool{}
		}
		set[cluster][ns] = true
	}

	if rows, err := s.db.Query(ctx, `SELECT cluster, namespace FROM core_team_ns`); err == nil {
		for rows.Next() {
			var c, n string
			if rows.Scan(&c, &n) == nil {
				add(c, n)
			}
		}
		rows.Close()
	}
	if s.vm != nil {
		if samples, err := s.vm.query(ctx, `count by (cluster, namespace) (kube_namespace_labels)`); err == nil {
			for _, x := range samples {
				add(x.Metric["cluster"], x.Metric["namespace"])
			}
		}
	}

	clusters := make([]string, 0, len(set))
	for c := range set {
		clusters = append(clusters, c)
	}
	sort.Strings(clusters)
	out := make([]scopeClusterOption, 0, len(clusters))
	for _, c := range clusters {
		nss := make([]string, 0, len(set[c]))
		for n := range set[c] {
			nss = append(nss, n)
		}
		sort.Strings(nss)
		out = append(out, scopeClusterOption{Cluster: c, Namespaces: nss})
	}
	wild := make([]string, 0, len(wildSet))
	for n := range wildSet {
		wild = append(wild, n)
	}
	sort.Strings(wild)
	return out, wild
}
