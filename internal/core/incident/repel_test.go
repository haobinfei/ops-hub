package incident

import (
	"context"
	"testing"
	"time"
)

// repelStub 是一个假的排斥表：只有列出来的 (fingerprint, incident) 对被挡。
type repelStub struct{ blocked map[string]bool }

func (r repelStub) Repelled(_ context.Context, fingerprint, incidentID string) bool {
	return r.blocked[fingerprint+"|"+incidentID]
}

// baseIncident 是一个与新告警维度相容的活实例（cluster 相同、类别有因果边）。
func baseIncident() Incident {
	return Incident{
		ID:          "inc-1",
		Class:       "db_conn",
		AnchorLevel: "cluster",
		Dims:        map[string]string{"cluster": "c1"},
		MergeKey:    "cluster:c1|db_conn",
		Scope:       "cluster:c1",
		Status:      "open",
		OpenedAt:    time.Now().Add(-10 * time.Minute),
		UpdatedAt:   time.Now().Add(-1 * time.Minute),
	}
}

func firingAlert() Alert {
	return Alert{
		Class:       "timeout",
		Dims:        map[string]string{"cluster": "c1"},
		Scope:       "cluster:c1",
		At:          time.Now(),
		Rule:        "svc_latency_high",
		Fingerprint: "fp-abc",
	}
}

// 没有排斥门时照常合并 —— 钉住"改造前行为不变"。
func TestRepelNilKeepsMergeBehaviour(t *testing.T) {
	e := NewEngine(newTree())
	d := e.Decide(context.Background(), firingAlert(), []Incident{baseIncident()})
	if d.Action != ActionMerge {
		t.Fatalf("没有排斥门时应当合并，得到 %s（%s）", d.Action, d.Reason)
	}
	if d.IncidentID != "inc-1" {
		t.Fatalf("应并到 inc-1，得到 %q", d.IncidentID)
	}
}

// 核心用例：这个指纹被拆过、明令不许并回 inc-1 → 必须改为新建。
//
// 这是"拆分按钮点了没用"的守门测试：如果排斥门没接线（或按实例 id 匹配错了），
// 引擎会再次挑中 inc-1，人拆完的单下一秒又被并回去。
func TestRepelBlocksMergeBackToSameIncident(t *testing.T) {
	stub := repelStub{blocked: map[string]bool{"fp-abc|inc-1": true}}
	e := NewEngine(newTree()).WithRepel(NewRepel(stub))
	d := e.Decide(context.Background(), firingAlert(), []Incident{baseIncident()})
	if d.Action != ActionCreate {
		t.Fatalf("被排斥时应当新建实例，得到 %s（%s）", d.Action, d.Reason)
	}
	if d.Candidates != 0 {
		t.Fatalf("被排斥的候选不该计入候选数，得到 %d", d.Candidates)
	}
}

// 只挡被排斥的那一对：别的实例照常参与。
//
// 过度排斥是另一头的问题 —— 如果"split 过一次"就禁止该指纹进入任何实例，
// 同一个故障会反复建单，那是另一种降噪失效。
func TestRepelOnlyBlocksTheFlaggedPair(t *testing.T) {
	other := baseIncident()
	other.ID = "inc-2"
	other.Dims = map[string]string{"cluster": "c1"}

	stub := repelStub{blocked: map[string]bool{"fp-abc|inc-1": true}}
	e := NewEngine(newTree()).WithRepel(NewRepel(stub))
	d := e.Decide(context.Background(), firingAlert(), []Incident{baseIncident(), other})
	// inc-1 被挡、inc-2 保留 → 唯一候选是 inc-2，应并进去而不是新建
	if d.Action != ActionMerge {
		t.Fatalf("另一个实例没被排斥时应当并入它，得到 %s（%s）", d.Action, d.Reason)
	}
	if d.IncidentID != "inc-2" {
		t.Fatalf("应并到未被排斥的 inc-2，得到 %q", d.IncidentID)
	}
}

// 指纹为空时不查排斥表（老数据/人工建单没有指纹）——
// 不能因为"指纹空"就命中某个空键的排斥记录。
func TestRepelSkipsWhenFingerprintEmpty(t *testing.T) {
	stub := repelStub{blocked: map[string]bool{"|inc-1": true}}
	e := NewEngine(newTree()).WithRepel(NewRepel(stub))
	alert := firingAlert()
	alert.Fingerprint = ""
	d := e.Decide(context.Background(), alert, []Incident{baseIncident()})
	if d.Action != ActionMerge {
		t.Fatalf("指纹为空时不该被排斥，得到 %s（%s）", d.Action, d.Reason)
	}
}

func TestRepelBlockedGuards(t *testing.T) {
	stub := repelStub{blocked: map[string]bool{"fp-abc|inc-1": true}}
	r := NewRepel(stub)
	ctx := context.Background()
	if !r.Blocked(ctx, "fp-abc", "inc-1") {
		t.Fatal("被排斥的对应当返回 true")
	}
	if r.Blocked(ctx, "fp-abc", "inc-9") {
		t.Fatal("不同实例不该被挡")
	}
	if r.Blocked(ctx, "", "inc-1") {
		t.Fatal("空指纹不该被挡")
	}
	if r.Blocked(ctx, "fp-abc", "") {
		t.Fatal("空实例 id 不该被挡")
	}
	// nil 安全：没注入时不做任何判定
	var nilRepel *Repel
	if nilRepel.Blocked(ctx, "fp-abc", "inc-1") {
		t.Fatal("nil 排斥门不该挡任何东西")
	}
	if NewRepel(nil).Blocked(ctx, "fp-abc", "inc-1") {
		t.Fatal("lookup 为 nil 时不该挡任何东西")
	}
}
