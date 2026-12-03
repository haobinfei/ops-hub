package faulttree

// 按单求值：从「这张单命中了哪些规则」推出「这属于哪一类故障」。
//
// 与 portal 的语义一致，三个关键点：
//   - 分支按 position 排序，第一个命中且**验证通过**的分支就是类别；
//   - 指标条件查不到 ≠ 条件不满足：前者记 Skipped（证据不足），后者直接落选；
//   - unless 是禁止门，命中即排除该分支（记录原因，值班人知道「不用查什么」）。
//
// 与 portal 的差异：多支持一种 `patterns` 条件（glob），这样现有的
// fault_rule_map 可以直接种成分支，不必为 85 条规则逐个写精确名。

import (
	"context"
	"encoding/json"
	"fmt"
	"path"
	"strings"
)

// EvalAlert 求值输入里的一条告警（只保留判定需要的字段）。
type EvalAlert struct {
	Rule   string
	Notify Notify // 空 = 未声明（按症状处理）
}

// MetricQuery 取一个表达式的最新标量值。nil = 不查指标（指标条件算未校验）。
type MetricQuery interface {
	Scalar(ctx context.Context, expr string) (float64, error)
}

// Cond 分支的一个条件。四选一。
type Cond struct {
	Rule     string   `json:"rule,omitempty"`
	Any      []string `json:"any,omitempty"`
	Patterns []string `json:"patterns,omitempty"`
	Metric   string   `json:"metric,omitempty"`
	GT       *float64 `json:"gt,omitempty"`
	LT       *float64 `json:"lt,omitempty"`
}

// BranchSpec 解析后的分支。
type BranchSpec struct {
	ID      string
	Class   string
	All     []Cond
	Unless  []string
	Runbook string
	Pos     int
}

// Result 一次求值的结论。
type Result struct {
	Class    string   `json:"class"`
	Runbook  string   `json:"runbook"`
	Symptoms []string `json:"symptoms"`
	Evidence []string `json:"evidence"`
	Excluded []string `json:"excluded"`
	Skipped  []string `json:"skipped"`
}

// ParseBranch 解析库里的分支定义。无条件/空指标阈值一律报错：
// 无条件分支会吞掉所有故障，缺阈值会让分支恒成立——都不能静默放行。
func ParseBranch(id, class string, conditions []byte, pos int) (BranchSpec, error) {
	var raw struct {
		All     []Cond   `json:"all"`
		Unless  []string `json:"unless"`
		Runbook string   `json:"runbook"`
	}
	if len(conditions) > 0 {
		if err := json.Unmarshal(conditions, &raw); err != nil {
			return BranchSpec{}, fmt.Errorf("分支 %s 的条件不是合法 JSON: %w", id, err)
		}
	}
	spec := BranchSpec{ID: id, Class: class, All: raw.All, Unless: raw.Unless, Runbook: raw.Runbook, Pos: pos}
	for i, c := range spec.All {
		if c.Rule == "" && len(c.Any) == 0 && len(c.Patterns) == 0 && c.Metric == "" {
			return BranchSpec{}, fmt.Errorf("分支 %s 第 %d 个条件为空", id, i+1)
		}
		if c.Metric != "" && c.GT == nil && c.LT == nil {
			return BranchSpec{}, fmt.Errorf("分支 %s 第 %d 个指标条件缺 gt/lt 阈值", id, i+1)
		}
	}
	if len(spec.All) == 0 {
		return BranchSpec{}, fmt.Errorf("分支 %s 没有任何条件", id)
	}
	return spec, nil
}

// Evaluate 按分支顺序判定类别。
func (r *Resolver) Evaluate(ctx context.Context, alerts []EvalAlert, q MetricQuery) Result {
	res := Result{}
	if err := r.ensure(ctx); err != nil {
		return res
	}
	r.mu.RLock()
	branches := make([]Branch, len(r.branches))
	copy(branches, r.branches)
	r.mu.RUnlock()

	present := make(map[string]bool, len(alerts))
	for _, a := range alerts {
		name := strings.TrimSpace(a.Rule)
		if name == "" {
			continue
		}
		present[name] = true
		if a.Notify.IsEvidence() {
			res.Evidence = append(res.Evidence, name)
		} else {
			res.Symptoms = append(res.Symptoms, name)
		}
	}

	for _, b := range branches {
		spec, err := ParseBranch(b.ID, b.FaultClass, b.Conditions, b.Position)
		if err != nil {
			continue // 配置错误的分支跳过，不能让一张单的求值炸掉
		}
		if hit := firstMatch(present, spec.Unless); hit != "" {
			res.Excluded = append(res.Excluded, spec.Class+"（禁止门命中 "+hit+"）")
			continue
		}
		ok, hasMetric, unevaluable := true, false, false
		for _, c := range spec.All {
			switch {
			case c.Rule != "":
				if !present[strings.TrimSpace(c.Rule)] {
					ok = false
				}
			case len(c.Any) > 0:
				if firstPresent(present, c.Any) == "" {
					ok = false
				}
			case len(c.Patterns) > 0:
				if !anyPattern(present, c.Patterns) {
					ok = false
				}
			case c.Metric != "":
				if q == nil {
					hasMetric, unevaluable = true, true
					continue
				}
				v, err := q.Scalar(ctx, c.Metric)
				if err != nil {
					// 查询失败不等于条件不满足：这一支既不能确认也不能排除
					hasMetric, unevaluable = true, true
					continue
				}
				if c.GT != nil && !(v > *c.GT) {
					ok = false
				}
				if c.LT != nil && !(v < *c.LT) {
					ok = false
				}
			default:
				ok = false
			}
			if !ok {
				break
			}
		}
		if !ok {
			continue
		}
		if hasMetric {
			if unevaluable {
				res.Skipped = append(res.Skipped, spec.Class+"（指标查询失败）")
			} else {
				res.Skipped = append(res.Skipped, spec.Class)
			}
			continue
		}
		res.Class = spec.Class
		res.Runbook = spec.Runbook
		if res.Runbook == "" {
			res.Runbook = b.Runbook
		}
		return res
	}
	return res
}

func firstPresent(present map[string]bool, list []string) string {
	for _, r := range list {
		if r = strings.TrimSpace(r); r != "" && present[r] {
			return r
		}
	}
	return ""
}

// firstMatch 与 firstPresent 一样，但列表项支持 glob（unless 里写 "Redis*"
// 比罗列每个环境的完整规则名可维护）。
func firstMatch(present map[string]bool, list []string) string {
	for _, raw := range list {
		p := strings.TrimSpace(raw)
		if p == "" {
			continue
		}
		if present[p] {
			return p
		}
		for rule := range present {
			if ok, _ := path.Match(p, rule); ok {
				return rule
			}
		}
	}
	return ""
}

func anyPattern(present map[string]bool, patterns []string) bool {
	for rule := range present {
		for _, p := range patterns {
			if ok, _ := path.Match(strings.TrimSpace(p), rule); ok {
				return true
			}
		}
	}
	return false
}
