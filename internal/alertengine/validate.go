package alertengine

import (
	"fmt"
	"sort"
	"strings"
)

// 规则级因果边（ADR 0003 §3）。本版开放编辑的生效型：causes / suppresses / implies；
// explains / masks 只留术语、不参与环检测与当前收敛判定。
const (
	EdgeCauses     = "causes"
	EdgeSuppresses = "suppresses"
	EdgeImplies    = "implies"
	EdgeExplains   = "explains"
	EdgeMasks      = "masks"

	ScopeGlobal        = "global"
	ScopeSameCluster   = "same_cluster"
	ScopeSameNode      = "same_node"
	ScopeSameService   = "same_service"
	ScopeDependsOn     = "depends_on"
	RuleScopeEntity    = "entity"
	RuleScopeObject    = "object"
	SignalThreshold    = "threshold"
	SignalPoint        = "point"
	SignalAvailability = "availability"
)

// RuleEdge 一条规则级边。From/To 是规则 id（不可变的规则身份）。
type RuleEdge struct {
	From  string `json:"from_rule" yaml:"from_rule"`
	To    string `json:"to_rule" yaml:"to_rule"`
	Kind  string `json:"kind" yaml:"kind"`
	Scope string `json:"scope" yaml:"scope"`
	// Equal 是抑制边的等值维度（逗号分隔）；causes/implies 可为空。
	// 抑制边为空不生效（失败即不抑制）。
	Equal string `json:"equal,omitempty" yaml:"equal,omitempty"`
	Note  string `json:"note,omitempty" yaml:"note,omitempty"`
}

func validEdgeKind(k string) bool {
	switch k {
	case EdgeCauses, EdgeSuppresses, EdgeImplies, EdgeExplains, EdgeMasks:
		return true
	}
	return false
}

func validEdgeScope(s string) bool {
	switch s {
	case ScopeGlobal, ScopeSameCluster, ScopeSameNode, ScopeSameService, ScopeDependsOn:
		return true
	}
	return false
}

func validRuleScope(s string) bool {
	return s == "" || s == RuleScopeEntity || s == RuleScopeObject
}

func validSignal(s string) bool {
	return s == "" || s == SignalThreshold || s == SignalPoint || s == SignalAvailability
}

// ValidateRules 是发布前校验的唯一实现（ADR 0003 §5.2）。
// 任何一条失败都返回可读原因；返回错误即整版拒绝发布。
func ValidateRules(rules []Rule, edges []RuleEdge) error {
	if len(rules) == 0 {
		return fmt.Errorf("版本里没有任何规则")
	}
	seen := make(map[string]string, len(rules))
	byID := make(map[string]Rule, len(rules))
	for _, r := range rules {
		id := strings.TrimSpace(r.ID)
		if id == "" {
			return fmt.Errorf("有规则缺 id")
		}
		if prev, dup := seen[id]; dup {
			return fmt.Errorf("规则 id 重复：%s（%s 与 %s）", id, prev, r.Name)
		}
		seen[id] = r.Name
		byID[id] = r
		if strings.TrimSpace(r.Expr) == "" {
			return fmt.Errorf("规则 %s：expr 为空", id)
		}
		if !severityRe.MatchString(strings.TrimSpace(r.Severity)) {
			return fmt.Errorf("规则 %s：severity %q 非法（只允许 S1/S2/S3）", id, r.Severity)
		}
		if r.Recover <= 0 {
			return fmt.Errorf("规则 %s：recover 不能为 0（防抖第一道防线）", id)
		}
		if strings.TrimSpace(r.TeamName) == "" {
			return fmt.Errorf("规则 %s：缺 team", id)
		}
		if r.Datasource != "" && r.Datasource != "vm" && r.Datasource != "loki" {
			return fmt.Errorf("规则 %s：datasource %q 非法（只允许 vm / loki）", id, r.Datasource)
		}
		if r.Datasource == "loki" {
			if _, ok := parseCondition(r.Expr); !ok {
				return fmt.Errorf("规则 %s：loki 规则的 expr 必须带比较条件（如 > 10）", id)
			}
		}
		switch strings.TrimSpace(r.Notify) {
		case "ticket", "evidence":
		default:
			return fmt.Errorf("规则 %s：notify %q 非法（只允许 ticket / evidence）", id, r.Notify)
		}
		if !validRuleScope(r.Scope) {
			return fmt.Errorf("规则 %s：scope %q 非法（entity / object 或留空）", id, r.Scope)
		}
		if !validSignal(r.Signal) {
			return fmt.Errorf("规则 %s：signal %q 非法（threshold / point / availability 或留空）", id, r.Signal)
		}
	}

	adj := map[string][]string{}
	referenced := map[string]string{}
	for _, e := range edges {
		if !validEdgeKind(e.Kind) {
			return fmt.Errorf("边 %s → %s：kind %q 非法", e.From, e.To, e.Kind)
		}
		if !validEdgeScope(e.Scope) {
			return fmt.Errorf("边 %s → %s：scope %q 非法", e.From, e.To, e.Scope)
		}
		from, to := strings.TrimSpace(e.From), strings.TrimSpace(e.To)
		if from == "" || to == "" {
			return fmt.Errorf("边缺端点：%q → %q", e.From, e.To)
		}
		if from == to {
			return fmt.Errorf("边自环：%s → %s", from, to)
		}
		if _, ok := byID[from]; !ok {
			return fmt.Errorf("边 %s → %s：from 规则 %s 不存在", from, to, from)
		}
		if _, ok := byID[to]; !ok {
			return fmt.Errorf("边 %s → %s：to 规则 %s 不存在", from, to, to)
		}
		if e.Kind == EdgeSuppresses && strings.TrimSpace(e.Equal) == "" {
			return fmt.Errorf("抑制边 %s → %s 必须填等值维度（空 equal 不抑制）", from, to)
		}
		if e.Kind == EdgeCauses || e.Kind == EdgeSuppresses || e.Kind == EdgeImplies {
			referenced[from] = e.Kind
			referenced[to] = e.Kind
		}
		if e.Kind == EdgeCauses {
			adj[from] = append(adj[from], to)
		}
	}
	// 被 causes/suppresses/implies 引用的规则不得停用。
	for id, kind := range referenced {
		if r, ok := byID[id]; ok && !r.Enabled {
			return fmt.Errorf("规则 %s 被 %s 边引用，不得停用", id, kind)
		}
	}
	// causes 环检测：给出环路径（A → B → C → A）。有环就没有最上游。
	ids := make([]string, 0, len(adj))
	for id := range adj {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	const (
		white = 0
		gray  = 1
		black = 2
	)
	color := map[string]int{}
	var stack []string
	var cycle []string
	var dfs func(string) bool
	dfs = func(u string) bool {
		color[u] = gray
		stack = append(stack, u)
		next := append([]string(nil), adj[u]...)
		sort.Strings(next)
		for _, v := range next {
			switch color[v] {
			case white:
				if dfs(v) {
					return true
				}
			case gray:
				// 截出环：从栈里 v 的位置到当前 u，再加上 v。
				at := 0
				for i, x := range stack {
					if x == v {
						at = i
						break
					}
				}
				cycle = append(append([]string(nil), stack[at:]...), v)
				return true
			}
		}
		stack = stack[:len(stack)-1]
		color[u] = black
		return false
	}
	for _, id := range ids {
		if color[id] == white && dfs(id) {
			return fmt.Errorf("causes 边存在环：%s", strings.Join(cycle, " → "))
		}
	}
	return nil
}

// CyclePath 只返回 causes 子图的环路径；无环返回 nil（给发布报错与测试复用）。
func CyclePath(edges []RuleEdge) []string {
	adj := map[string][]string{}
	for _, e := range edges {
		if e.Kind == EdgeCauses {
			adj[e.From] = append(adj[e.From], e.To)
		}
	}
	color := map[string]int{}
	var stack []string
	var out []string
	var dfs func(string) bool
	dfs = func(u string) bool {
		color[u] = 1
		stack = append(stack, u)
		for _, v := range adj[u] {
			if color[v] == 0 {
				if dfs(v) {
					return true
				}
			} else if color[v] == 1 {
				at := 0
				for i, x := range stack {
					if x == v {
						at = i
						break
					}
				}
				out = append(append([]string(nil), stack[at:]...), v)
				return true
			}
		}
		stack = stack[:len(stack)-1]
		color[u] = 2
		return false
	}
	ids := make([]string, 0, len(adj))
	for id := range adj {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	for _, id := range ids {
		if color[id] == 0 && dfs(id) {
			return out
		}
	}
	return nil
}
