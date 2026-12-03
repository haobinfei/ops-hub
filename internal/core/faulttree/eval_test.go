package faulttree

import (
	"context"
	"encoding/json"
	"testing"
	"time"
)

// 求值器是「工单类别」的唯一来源，错了不会报错，只会让值班人查错方向。
// 这几条用例锁住三个语义：分支顺序、指标未校验、禁止门。

func resolverWith(branches ...Branch) *Resolver {
	r := NewResolver(nil)
	r.loaded = time.Now() // 跳过 ensure 的 DB 重载
	r.classes = map[string]FaultClass{}
	r.branches = branches
	return r
}

func branch(id, class string, pos int, cond string) Branch {
	return Branch{ID: id, FaultClass: class, Position: pos, Enabled: true, Conditions: json.RawMessage(cond)}
}

func TestEvaluatePattern(t *testing.T) {
	r := resolverWith(branch("dependency", "dependency", 1, `{"all":[{"patterns":["Redis*","PostgreSQL*"]}]}`))
	res := r.Evaluate(context.Background(), []EvalAlert{{Rule: "Redis 集群不可用"}}, nil)
	if res.Class != "dependency" {
		t.Fatalf("class=%q skipped=%v", res.Class, res.Skipped)
	}
}

func TestEvaluateNoClassWhenMetricUnverified(t *testing.T) {
	// 指标条件查不了 ≠ 条件满足。给不出类别，比给一个没验证过的类别好。
	r := resolverWith(branch("dependency", "dependency", 1,
		`{"all":[{"patterns":["Redis*"]},{"metric":"redis_cluster_state","lt":1}]}`))
	res := r.Evaluate(context.Background(), []EvalAlert{{Rule: "Redis 集群不可用"}}, nil)
	if res.Class != "" {
		t.Fatalf("未校验的指标不应判定类别: %q", res.Class)
	}
	if len(res.Skipped) == 0 {
		t.Fatal("应当记录 skipped")
	}
}

type fakeMetric float64

func (f fakeMetric) Scalar(context.Context, string) (float64, error) { return float64(f), nil }

func TestEvaluateMetric(t *testing.T) {
	r := resolverWith(branch("dependency", "dependency", 1,
		`{"all":[{"patterns":["Redis*"]},{"metric":"redis_cluster_state","lt":1}]}`))
	res := r.Evaluate(context.Background(), []EvalAlert{{Rule: "Redis 集群不可用"}}, fakeMetric(0))
	if res.Class != "dependency" {
		t.Fatalf("指标满足应命中: %q skipped=%v", res.Class, res.Skipped)
	}
	res = r.Evaluate(context.Background(), []EvalAlert{{Rule: "Redis 集群不可用"}}, fakeMetric(1))
	if res.Class != "" {
		t.Fatalf("指标不满足不应命中: %q", res.Class)
	}
}

func TestEvaluateUnless(t *testing.T) {
	r := resolverWith(branch("service", "service", 1,
		`{"all":[{"patterns":["serving*"]}],"unless":["Redis*"]}`))
	// 禁止门命中：即使规则条件满足也不能判这一类
	res := r.Evaluate(context.Background(), []EvalAlert{
		{Rule: "serving 5xx"}, {Rule: "Redis 集群不可用"},
	}, nil)
	if res.Class != "" {
		t.Fatalf("unless 命中仍给了类别: %q", res.Class)
	}
	if len(res.Excluded) == 0 {
		t.Fatal("应记录被排除的原因")
	}
}

func TestEvaluateOrder(t *testing.T) {
	// position 小的先判：更具体的分支必须排在前面才能生效
	r := resolverWith(
		branch("specific", "service", 1, `{"all":[{"rule":"serving 5xx"}]}`),
		branch("broad", "traffic", 2, `{"all":[{"patterns":["serving*"]}]}`),
	)
	res := r.Evaluate(context.Background(), []EvalAlert{{Rule: "serving 5xx"}}, nil)
	if res.Class != "service" {
		t.Fatalf("应按 position 先命中具体分支: %q", res.Class)
	}
}

func TestEvaluateRunbook(t *testing.T) {
	r := resolverWith(branch("dependency", "dependency", 1,
		`{"all":[{"patterns":["Redis*"]}],"runbook":"先看 redis_cluster_state"}`))
	res := r.Evaluate(context.Background(), []EvalAlert{{Rule: "Redis 集群不可用"}}, nil)
	if res.Runbook == "" {
		t.Fatal("分支里的 runbook 应当带出来")
	}
}
