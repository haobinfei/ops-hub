package incident

// 依赖证据门（PRD 05 §#2）。
//
// 问题：合并层只按「类别 + 维度」判断，看不到"这个 app 到底用没用这个 DB"。
// 共享资源（集群外 DB）没有 cluster 维度，与业务实例零维度交集，
// 只剩"因果边"这一个依据 —— 那正是误并的来源。
//
// 证据门提供第二条依据：**该资源此刻真实在服务哪些 app**。
// 凭据来自 core_app_dependencies（采集侧从 pg_stat_activity 等指标写入），
// 只有近 10 分钟内真实连过的才算数。
//
// 查不到（没配指标后端 / 采集还没跑）时保守放行：退化为改造前行为，
// 而不是把所有合并都挡掉 —— 但会记一条，静默降级最危险。

import (
	"context"
	"strings"
)

// DepLookup 是证据门需要的查询能力，由 core 实现（它才有数据库与指标）。
type DepLookup interface {
	// ServedApps 返回某共享资源当前的服务方 app_id 列表（近窗口内真实连过的）。
	// 第二个返回值表示"是否拿到了确定的答案"：
	//   true  + 空列表 = 表在、确实没人连（不该并）
	//   false          = 查不到（降级放行）
	ServedApps(ctx context.Context, dep string) ([]string, bool)
}

// SplitDep 拆 "postgresql:pg-prod-01" → ("postgresql", "pg-prod-01")。
func SplitDep(dep string) (string, string) {
	i := strings.IndexByte(dep, ':')
	if i <= 0 || i >= len(dep)-1 {
		return "", ""
	}
	return dep[:i], dep[i+1:]
}

// SameApp 判断依赖表里的 app 与告警里的 app 是不是同一个。
//
// 依赖表的 app_id 来自 pg_stat_activity.application_name，与 catalog 的
// app_id 不保证字面相等（版本后缀、大小写）。这里做宽松匹配：
// 完全相同，或一方是另一方的前缀（app 与 app-v2）。
// 宁可宽一点 —— 这层的误判最多让"多关联一个受影响方"，不会导致误并。
func SameApp(depApp, alertApp string) bool {
	a := strings.ToLower(strings.TrimSpace(depApp))
	b := strings.ToLower(strings.TrimSpace(alertApp))
	if a == "" || b == "" {
		return false
	}
	if a == b {
		return true
	}
	return strings.HasPrefix(a, b) || strings.HasPrefix(b, a)
}

// Evidence 是一次证据门判定。
type Evidence struct {
	// Known 为 false 表示查不到依赖表，调用方应保守放行
	Known bool
	// Served 是该资源当前的服务方（Known=true 时才有意义）
	Served []string
	// Affects 是"这条告警对应的 app 是否确实在用该资源"
	Affects bool
}

// Gate 用证据判断共享资源故障是否影响到某个 app。
type Gate struct {
	lookup DepLookup
}

func NewGate(l DepLookup) *Gate { return &Gate{lookup: l} }

// Check 判断 dep 资源是否服务了 app。
func (g *Gate) Check(ctx context.Context, dep, app string) Evidence {
	if g == nil || g.lookup == nil || dep == "" {
		return Evidence{Known: false}
	}
	served, known := g.lookup.ServedApps(ctx, dep)
	if !known {
		return Evidence{Known: false}
	}
	ev := Evidence{Known: true, Served: served}
	for _, s := range served {
		if SameApp(s, app) {
			ev.Affects = true
			break
		}
	}
	return ev
}

// Allow 是给合并判断用的简版：返回"允许把这条告警与共享资源实例关联吗"。
//
// 语义上只有一种"不允许"：表在、且没有任何 app 在连这个资源。
// （一个没人连的库出现连接打满，本身就不寻常；把它并进业务故障会误导排查。）
func (g *Gate) Allow(ctx context.Context, dep, app string) bool {
	ev := g.Check(ctx, dep, app)
	if !ev.Known {
		return true // 降级放行
	}
	if len(ev.Served) == 0 {
		return false
	}
	return ev.Affects
}
