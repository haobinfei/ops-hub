package alertengine

import (
	"strings"
	"testing"
	"time"
)

func validRule(id string) Rule {
	return Rule{
		ID: id, Name: "规则 " + id, Expr: "up == 0", For: time.Minute, Recover: 5 * time.Minute,
		Severity: "S2", TeamName: "sre", Datasource: "vm", Enabled: true, Notify: "ticket",
	}
}

func TestValidateRulesOK(t *testing.T) {
	rules := []Rule{validRule("a"), validRule("b"), validRule("c")}
	rules[0].Notify = "evidence"
	rules[0].Scope = "entity"
	rules[0].Signal = "availability"
	rules[2].Scope = ""
	rules[2].Signal = ""
	edges := []RuleEdge{
		{From: "a", To: "b", Kind: EdgeCauses, Scope: ScopeSameCluster},
		{From: "b", To: "c", Kind: EdgeSuppresses, Scope: ScopeSameNode, Equal: "node"},
		{From: "a", To: "c", Kind: EdgeImplies, Scope: ScopeGlobal},
	}
	if err := ValidateRules(rules, edges); err != nil {
		t.Fatalf("合法版本不应被拒: %v", err)
	}
}

func TestValidateRulesRejects(t *testing.T) {
	base := []Rule{validRule("a"), validRule("b")}
	cases := []struct {
		name  string
		rules []Rule
		edges []RuleEdge
		want  string
	}{
		{"重复 id", []Rule{validRule("a"), validRule("a")}, nil, "规则 id 重复"},
		{"空 expr", []Rule{func() Rule { r := validRule("a"); r.Expr = "  "; return r }()}, nil, "expr 为空"},
		{"非法 notify", []Rule{func() Rule { r := validRule("a"); r.Notify = "page"; return r }()}, nil, "notify"},
		{"非法 severity", []Rule{func() Rule { r := validRule("a"); r.Severity = "P1"; return r }()}, nil, "severity"},
		{"recover 为 0", []Rule{func() Rule { r := validRule("a"); r.Recover = 0; return r }()}, nil, "recover 不能为 0"},
		{"自环", base, []RuleEdge{{From: "a", To: "a", Kind: EdgeCauses, Scope: ScopeGlobal}}, "自环"},
		{"端点不存在", base, []RuleEdge{{From: "a", To: "missing", Kind: EdgeCauses, Scope: ScopeGlobal}}, "不存在"},
		{"抑制边缺等值维度", base, []RuleEdge{{From: "a", To: "b", Kind: EdgeSuppresses, Scope: ScopeGlobal}}, "等值维度"},
		{"非法 kind", base, []RuleEdge{{From: "a", To: "b", Kind: "bogus", Scope: ScopeGlobal}}, "kind"},
		{"非法 scope", base, []RuleEdge{{From: "a", To: "b", Kind: EdgeCauses, Scope: "sometimes"}}, "scope"},
		{"被引用规则停用", []Rule{func() Rule { r := validRule("a"); r.Enabled = false; return r }(), validRule("b")},
			[]RuleEdge{{From: "a", To: "b", Kind: EdgeCauses, Scope: ScopeGlobal}}, "不得停用"},
		{"空版本", nil, nil, "没有任何规则"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			err := ValidateRules(c.rules, c.edges)
			if err == nil {
				t.Fatalf("应被拒绝（期望原因含 %q）", c.want)
			}
			if !strings.Contains(err.Error(), c.want) {
				t.Fatalf("错误原因应可读且含 %q，得到: %v", c.want, err)
			}
		})
	}
}

func TestValidateRulesCyclePath(t *testing.T) {
	rules := []Rule{validRule("a"), validRule("b"), validRule("c")}
	edges := []RuleEdge{
		{From: "a", To: "b", Kind: EdgeCauses, Scope: ScopeGlobal},
		{From: "b", To: "c", Kind: EdgeCauses, Scope: ScopeGlobal},
		{From: "c", To: "a", Kind: EdgeCauses, Scope: ScopeGlobal},
	}
	err := ValidateRules(rules, edges)
	if err == nil {
		t.Fatal("causes 环必须被拒绝")
	}
	if !strings.Contains(err.Error(), "a → b → c → a") {
		t.Fatalf("必须显示环路径 a → b → c → a，得到: %v", err)
	}
	// explains/masks 不参与环检测：去掉 causes 环、只留 explains 环应通过
	okEdges := []RuleEdge{{From: "a", To: "b", Kind: EdgeExplains, Scope: ScopeGlobal},
		{From: "b", To: "a", Kind: EdgeMasks, Scope: ScopeGlobal}}
	if err := ValidateRules(rules, okEdges); err != nil {
		t.Fatalf("explains/masks 不应参与 causes 环检测: %v", err)
	}
}

func TestLokiRuleRequiresComparison(t *testing.T) {
	r := validRule("l")
	r.Datasource = "loki"
	r.Expr = `{app="api"} |= "error"`
	if err := ValidateRules([]Rule{r}, nil); err == nil || !strings.Contains(err.Error(), "比较条件") {
		t.Fatalf("loki 规则无比较条件应被拒，得到 %v", err)
	}
	r.Expr = `{app="api"} | json | count_over_time [5m] > 10`
	if err := ValidateRules([]Rule{r}, nil); err != nil {
		t.Fatalf("带比较条件的 loki 规则应通过: %v", err)
	}
}
