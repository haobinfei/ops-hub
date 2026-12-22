package rules

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/haobinfei/ops-hub/internal/alertengine"
)

func baseRule(id, name string) RuleJSON {
	return RuleJSON{
		ID: id, Name: name, Expr: "up == 0", ForSeconds: 0, RecoverSeconds: 300,
		Severity: "S2", Team: "sre", Datasource: "vm", Enabled: true, Notify: "ticket",
	}
}

func TestMergeForPublishAppliesDrafts(t *testing.T) {
	active := Snapshot{
		Rules: []RuleJSON{baseRule("a", "A"), baseRule("b", "B")},
		Edges: []alertengine.RuleEdge{},
	}
	ra := baseRule("a", "A2")
	drafts := []Draft{
		{RuleID: "a", BaseVersion: 2, Rule: ra},
		{RuleID: "b", BaseVersion: 2, Rule: baseRule("b", "B2")},
	}
	next, ids, err := MergeForPublish(active, 2, func(int) (Snapshot, error) {
		return Snapshot{}, errors.New("不应读取旧版本")
	}, drafts)
	if err != nil {
		t.Fatalf("合并应成功: %v", err)
	}
	if len(ids) != 2 || len(next.Rules) != 2 {
		t.Fatalf("应发布 2 条规则，得到 ids=%v rules=%d", ids, len(next.Rules))
	}
	m := map[string]RuleJSON{}
	for _, r := range next.Rules {
		m[r.ID] = r
	}
	if m["a"].Name != "A2" || m["b"].Name != "B2" {
		t.Fatalf("两条草稿应都生效: %+v", m)
	}
}

func TestMergeForPublishGranularityAndConflict(t *testing.T) {
	// v1 原始；v2 只改了 b；a 的草稿仍基于 v1 → 按规则粒度合并应成功
	v1 := Snapshot{Rules: []RuleJSON{baseRule("a", "A"), baseRule("b", "B1")}}
	v2 := Snapshot{Rules: []RuleJSON{baseRule("a", "A"), baseRule("b", "B2")}}
	loadBase := func(v int) (Snapshot, error) {
		if v == 1 {
			return v1, nil
		}
		return Snapshot{}, ErrVersionMissing
	}
	draftA := Draft{RuleID: "a", BaseVersion: 1, Rule: baseRule("a", "A-draft")}
	next, _, err := MergeForPublish(v2, 2, loadBase, []Draft{draftA})
	if err != nil {
		t.Fatalf("不同规则并发发布不应冲突: %v", err)
	}
	m := map[string]string{}
	for _, r := range next.Rules {
		m[r.ID] = r.Name
	}
	if m["a"] != "A-draft" || m["b"] != "B2" {
		t.Fatalf("应保留 b 的并发改动并应用 a 的草稿: %v", m)
	}

	// 同一规则 a 在 v2 也被别的发布改过 → 拒绝合并并提示重新检出
	v2conflict := Snapshot{Rules: []RuleJSON{baseRule("a", "A-other"), baseRule("b", "B2")}}
	_, _, err = MergeForPublish(v2conflict, 2, loadBase, []Draft{draftA})
	var cf *ConflictError
	if !errors.As(err, &cf) && (err == nil || !strings.Contains(err.Error(), "冲突") && !strings.Contains(err.Error(), "已被其他发布修改")) {
		t.Fatalf("同一规则被并发改过必须拒绝合并，得到 %v", err)
	}
}

func TestMergeForPublishRejectsInvalidVersion(t *testing.T) {
	active := Snapshot{Rules: []RuleJSON{baseRule("a", "A"), baseRule("b", "B")}}
	// 草稿引入 causes 环 → 整版校验失败
	d := Draft{RuleID: "a", BaseVersion: 1, Rule: baseRule("a", "A"), Edges: []alertengine.RuleEdge{
		{From: "a", To: "b", Kind: alertengine.EdgeCauses, Scope: alertengine.ScopeGlobal},
		{From: "b", To: "a", Kind: alertengine.EdgeCauses, Scope: alertengine.ScopeGlobal},
	}}
	_, _, err := MergeForPublish(active, 1, func(int) (Snapshot, error) { return active, nil }, []Draft{d})
	var ve *ValidationError
	if !errors.As(err, &ve) || !strings.Contains(err.Error(), "环") {
		t.Fatalf("含环版本必须被拒并带原因，得到 %v", err)
	}
	// 删除被边引用的规则 → 端点不存在
	del := Draft{RuleID: "a", BaseVersion: 1, Deleted: true, Edges: []alertengine.RuleEdge{}}
	active2 := Snapshot{Rules: active.Rules, Edges: []alertengine.RuleEdge{
		// b → a 是进入被删规则的入边：删 a 后边仍存在，端点缺失应被拒
		{From: "b", To: "a", Kind: alertengine.EdgeImplies, Scope: alertengine.ScopeGlobal},
	}}
	_, _, err = MergeForPublish(active2, 1, func(int) (Snapshot, error) { return active2, nil }, []Draft{del})
	if err == nil || !strings.Contains(err.Error(), "不存在") {
		t.Fatalf("删除被引用规则应被拒，得到 %v", err)
	}
}

func TestCheckDraftRev(t *testing.T) {
	at := time.Date(2026, 12, 22, 13, 4, 0, 0, time.Local)
	if err := CheckDraftRev(3, 3, "张伟", at); err != nil {
		t.Fatalf("rev 相等应通过: %v", err)
	}
	err := CheckDraftRev(4, 3, "张伟", at)
	if err == nil || !strings.Contains(err.Error(), "张伟") || !strings.Contains(err.Error(), "13:04") {
		t.Fatalf("rev 不匹配应拒绝并带更新人与时间，得到 %v", err)
	}
}
