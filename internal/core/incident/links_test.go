package incident

// 父子关联的验收测试（PRD 05 §#2 / US-304）。
//
// 这一组测试钉的是**模型本身**：一对多（10 app 依赖 1 DB）时故障被表达成
// 「1 个资源实例（父）+ N 个症状实例（子）」，而不是改造前的两种坏结果：
//
//	单候选 → DB 告警并进业务实例、把业务实例的锚点改成 db_conn
//	         （页面上表现为"某个业务的故障"，而它其实是共享资源故障）
//	多候选 → 判 ambiguous 留人工 → Resolve 返回空串 → **那次故障没有实例承载**，
//	         工单也没有 incident_id。而"10 app 依赖 1 DB"恰恰就是多候选。
//
// 另有两条不可回退的性质：
//   - 资源实例之间不互为父子（两个不相干的 DB 不该被说成一次故障）
//   - 资源实例永远是父、不会变成子（只一层，禁止成图）

import (
	"context"
	"testing"
	"time"
)

// TestTenAppsOneDBMakesParentAndChildren 是 PRD 05 #2 点名的场景。
//
// 10 个业务实例 + 1 个 DB 告警 → 必须有 1 个资源实例（父）承载这次故障，
// 且 10 个业务实例都记成它的子。改造前这里会判 ambiguous，什么都没有。
func TestTenAppsOneDBMakesParentAndChildren(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	var open []Incident
	for i := 0; i < 10; i++ {
		open = append(open, Incident{
			ID:     "app-" + itoa(i),
			RuleID: "gateway",
			Dims:   map[string]string{"cluster": "c1", "service": "svc-" + itoa(i)},
			Status: "open", OpenedAt: t0, UpdatedAt: t0,
		})
	}
	db := Alert{RuleID: "db_conn", Scope: "global", Dep: "rds:pg-prod-01", At: t0.Add(time.Minute)}

	d := NewEngine(newTree()).Decide(context.Background(), db, open)
	if d.Action != ActionCreate {
		t.Fatalf("共享资源告警应建资源实例（父），得到 %s（%s）", d.Action, d.Reason)
	}
	if d.MergeKey != "dep:rds:pg-prod-01" {
		t.Errorf("父实例的合并键应是 dep:rds:pg-prod-01，得到 %q", d.MergeKey)
	}
	if len(d.LinkChildren) != 10 {
		t.Fatalf("10 个业务实例都受这个 DB 影响，都应记为子，得到 %d 个: %v",
			len(d.LinkChildren), d.LinkChildren)
	}
}

// 业务实例遇到已存在的资源实例 → 记父，且**不并进它**。
// 这是"资源实例不能当宿主"的直接验收。
func TestBusinessInstanceLinksToExistingResourceIncident(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	open := []Incident{{
		ID: "db-inc", RuleID: "db_conn", Dims: map[string]string{}, Scope: "global",
		MergeKey: "dep:rds:pg-prod-01", Status: "open", OpenedAt: t0, UpdatedAt: t0,
	}}
	in := Alert{RuleID: "timeout", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0.Add(time.Minute)}
	d := NewEngine(newTree()).Decide(context.Background(), in, open)

	if d.Action != ActionCreate {
		t.Fatalf("共享资源实例不该被当宿主，业务告警应新建，得到 %s（%s）", d.Action, d.Reason)
	}
	if len(d.LinkParents) != 1 || d.LinkParents[0] != "db-inc" {
		t.Errorf("新业务实例应记 db-inc 为父，得到 %v", d.LinkParents)
	}
	// 键必须是业务自己的键，不能变成 dep:（否则下一条同类业务告警会撞到资源实例的键上）
	if d.MergeKey != "cluster:c1|timeout" {
		t.Errorf("业务实例的合并键不该被父影响，得到 %q", d.MergeKey)
	}
}

// 两个**不同**的共享资源不互为父子。
//
// 陷阱：它们类别相同（都是 dependency 家族）、都没有 cluster 维度，
// related 会把"同类"判成真 —— 没有 isResourceIncident 这道过滤时，
// db2 会被记成 db1 的子，页面上变成"Redis 故障的共同根因是 PG 打满"。
func TestResourceIncidentsDoNotLinkToEachOther(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	open := []Incident{{
		ID: "pg", RuleID: "db_conn", Dims: map[string]string{}, Scope: "global",
		MergeKey: "dep:rds:pg-prod-01", Status: "open", OpenedAt: t0, UpdatedAt: t0,
	}}
	redis := Alert{RuleID: "db_conn", Scope: "global", Dep: "redis:cache-01", At: t0.Add(time.Minute)}
	d := NewEngine(newTree()).Decide(context.Background(), redis, open)

	if d.Action != ActionCreate {
		t.Fatalf("不同 dep 应各自建实例，得到 %s", d.Action)
	}
	if len(d.LinkChildren) != 0 {
		t.Errorf("不同的共享资源之间不该有父子关系，得到 %v", d.LinkChildren)
	}
}

// 同一个 dep 的续报 → 并入已有的资源实例（父），不建第二个。
//
// 这条同时挡住一个真问题：资源实例的键是 dep:<kind>:<id>，
// 表上有「未关闭唯一」部分索引 —— 同一个 dep 建两个活实例是做不到的，
// 所以引擎必须在这里判成 merge，而不是"新建失败再回退"。
func TestSameResourceContinuesIntoSameParent(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	open := []Incident{{
		ID: "pg", RuleID: "db_conn", Dims: map[string]string{}, Scope: "global",
		MergeKey: "dep:rds:pg-prod-01", Status: "open", OpenedAt: t0, UpdatedAt: t0,
	}}
	db := Alert{RuleID: "db_conn", Scope: "global", Dep: "rds:pg-prod-01", At: t0.Add(time.Minute)}
	d := NewEngine(newTree()).Decide(context.Background(), db, open)

	if d.Action != ActionMerge || d.IncidentID != "pg" {
		t.Fatalf("同一 dep 的续报应并入已有资源实例，得到 action=%s id=%s", d.Action, d.IncidentID)
	}
	if len(d.LinkChildren) != 0 {
		t.Errorf("续报不该重复认领子，得到 %v", d.LinkChildren)
	}
	if d.AnchorUp {
		t.Error("资源实例自己续报不该有锚点升级")
	}
}

// 已经 resolved 的资源实例不该继续吸收 —— 否则它会把很久以后的告警认成子。
func TestResolvedParentDoesNotAbsorb(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	open := []Incident{{
		ID: "old", RuleID: "db_conn", Dims: map[string]string{}, Scope: "global",
		MergeKey: "dep:rds:pg-prod-01", Status: "resolved", OpenedAt: t0, UpdatedAt: t0,
	}}
	// 时间上也在窗口外
	biz := Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"},
		At: t0.Add(3 * time.Hour)}
	d := NewEngine(newTree()).Decide(context.Background(), biz, open)

	if len(d.LinkParents) != 0 {
		t.Errorf("已收尾的资源实例不该再当父，得到 %v", d.LinkParents)
	}
	if d.Action != ActionCreate {
		t.Errorf("应新建，得到 %s", d.Action)
	}
}

// 时间窗外的资源实例不认领（不然三天前的 DB 故障会把今天的业务报警认成子）。
func TestStaleParentIsOutOfWindow(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	open := []Incident{{
		ID: "stale", RuleID: "db_conn", Dims: map[string]string{}, Scope: "global",
		MergeKey: "dep:rds:pg-prod-01", Status: "open",
		OpenedAt: t0.Add(-48 * time.Hour), UpdatedAt: t0.Add(-48 * time.Hour),
	}}
	in := Alert{RuleID: "timeout", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0}
	d := NewEngine(newTree()).Decide(context.Background(), in, open)

	if len(d.LinkParents) != 0 {
		t.Errorf("超出时间窗的资源实例不该被认成父，得到 %v", d.LinkParents)
	}
}

// 父子两个方向必须**判据一致**：同一对（资源实例, 业务实例）在
// "资源先到"与"业务先到"两种顺序下都要成立关系。
//
// 这是本项最容易出的缺陷形态：父方向（pickChildren）与子方向（decideInner）
// 各写一遍判据，一处用 related、另一处用别的，结果关系只能单向成立 ——
// 页面上 A 显示"影响了 B"而 B 显示"没有共同根因"，两段代码单看都对。
func TestBothDirectionsAgree(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	tree := newTree()
	e := NewEngine(tree)
	biz := Incident{
		ID: "biz", RuleID: "gateway",
		Dims:   map[string]string{"cluster": "c1", "service": "api"},
		Status: "open", OpenedAt: t0, UpdatedAt: t0,
	}
	res := Incident{
		ID: "res", RuleID: "db_conn", Dims: map[string]string{}, Scope: "global",
		MergeKey: "dep:rds:pg-prod-01", Status: "open", OpenedAt: t0, UpdatedAt: t0,
	}
	dbAlert := Alert{RuleID: "db_conn", Scope: "global", Dep: "rds:pg-prod-01", At: t0.Add(time.Minute)}
	bizAlert := Alert{RuleID: "timeout", Dims: biz.Dims, At: t0.Add(time.Minute)}

	// 父方向：DB 告警认领业务实例为子
	parentView := e.decideSharedDep(context.Background(), dbAlert, []Incident{biz})
	found := false
	for _, c := range parentView.LinkChildren {
		if c == "biz" {
			found = true
		}
	}
	if !found {
		t.Fatalf("父方向：DB 应认领 biz 为子，得到 %v", parentView.LinkChildren)
	}

	// 子方向：业务告警认资源实例为父
	childView := e.decideInner(context.Background(), bizAlert, []Incident{res})
	if len(childView.LinkParents) != 1 || childView.LinkParents[0] != "res" {
		t.Fatalf("子方向：biz 应认 res 为父，得到 %v", childView.LinkParents)
	}
}

// 平局时**新建一组**，且父关系要跟着落库（ADR 0002 Q2）。
//
// 改造前判 ActionAmbiguous：调用方只记 Warn 就返回空 id —— 实例不落库、
// 工单 incident_id 为空，事后谁也查不到。平局只是"不猜并进哪一个"，
// 不是"这次故障不存在"：新建组后它照样是一条有父的症状实例。
func TestTieCreatesGroupAndKeepsParents(t *testing.T) {
	t0 := time.Date(2026, 12, 10, 9, 0, 0, 0, time.UTC)
	open := []Incident{
		// 两个平局的业务实例（同维度、同类别、同开头时间）
		{ID: "a", RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"},
			Status: "open", OpenedAt: t0, UpdatedAt: t0},
		{ID: "b", RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"},
			Status: "open", OpenedAt: t0, UpdatedAt: t0},
		// 一个资源实例（会命中 parents）
		{ID: "res", RuleID: "db_conn", Dims: map[string]string{}, Scope: "global",
			MergeKey: "dep:rds:pg-prod-01", Status: "open", OpenedAt: t0, UpdatedAt: t0},
	}
	in := Alert{RuleID: "gateway", Dims: map[string]string{"cluster": "c1", "service": "api"}, At: t0.Add(time.Minute)}
	d := NewEngine(newTree()).Decide(context.Background(), in, open)

	if d.Action != ActionCreate {
		t.Fatalf("两个并列最优应新建一组，得到 %s（%s）", d.Action, d.Reason)
	}
	if len(d.LinkParents) != 1 || d.LinkParents[0] != "res" {
		t.Errorf("新建组仍应记资源实例为父（平局只影响宿主选择，不影响父子关系），得到 %v",
			d.LinkParents)
	}
}

// isResourceIncident 只看建实例时就定下来的字段（scope / merge_key），
// **不看类别**：类别会随锚点升级变化（US-103），拿它判会得出
// "同一个实例一会儿是父、一会儿不是"。
func TestIsResourceIncidentIgnoresClass(t *testing.T) {
	cases := []struct {
		name string
		inc  Incident
		want bool
	}{
		{"global scope", Incident{Scope: "global", RuleID: "gateway"}, true},
		{"dep merge key", Incident{MergeKey: "dep:rds:pg-prod-01", RuleID: "gateway"}, true},
		{"cluster scope", Incident{Scope: "cluster:c1", MergeKey: "cluster:c1|gateway"}, false},
		// 关键：类别叫 dependency 但键与 scope 都是集群内的 —— 不是资源实例。
		// 用类别判会在这里判错（集群内的 dependency 类告警照旧走普通合并）。
		{"class looks like dep but isn't", Incident{RuleID: "dependency", MergeKey: "cluster:c1|dependency"}, false},
	}
	for _, c := range cases {
		if got := isResourceIncident(c.inc); got != c.want {
			t.Errorf("%s：isResourceIncident=%v，期望 %v", c.name, got, c.want)
		}
	}
}
