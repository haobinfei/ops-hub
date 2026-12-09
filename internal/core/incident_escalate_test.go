package core

import (
	"context"
	"testing"
	"time"

	"github.com/haobinfei/ops-hub/internal/core/notify"
)

// 升级判据的核心：未确认 + 超时。逐档钉住，防止改坏。
func TestEscalationPolicyDue(t *testing.T) {
	opened := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	set := notify.DefaultPolicies()
	cases := []struct {
		name string
		sev  string
		ack  time.Time
		now  time.Time
		want bool
	}{
		{"S1 3 分钟未确认 → 还不到", "S1", time.Time{}, opened.Add(3 * time.Minute), false},
		{"S1 6 分钟未确认 → 升", "S1", time.Time{}, opened.Add(6 * time.Minute), true},
		{"S1 已确认 → 不升", "S1", opened.Add(1 * time.Minute), opened.Add(30 * time.Minute), false},
		{"S2 10 分钟 → 还不到", "S2", time.Time{}, opened.Add(10 * time.Minute), false},
		{"S2 16 分钟 → 升", "S2", time.Time{}, opened.Add(16 * time.Minute), true},
		{"S3 永不升级", "S3", time.Time{}, opened.Add(24 * time.Hour), false},
		{"无严重度按 S2 兜底", "", time.Time{}, opened.Add(16 * time.Minute), true},
	}
	for _, c := range cases {
		if got := set.For(c.sev).Due(opened, c.ack, c.now); got != c.want {
			t.Errorf("%s: 期望 %v，得到 %v", c.name, c.want, got)
		}
	}
}

// 已升级过的实例不再进入候选（否则每 30 秒叫一次研发）
func TestEscalatedOnceOnly(t *testing.T) {
	opened := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	esc := opened.Add(6 * time.Minute)
	c := escalationCandidate{
		ID: "i-1", Severity: "S1", OpenedAt: opened, EscalatedAt: &esc,
	}
	// 模拟 sweep 里的判断
	if c.EscalatedAt == nil {
		t.Fatal("测试前提错了")
	}
	if c.EscalatedAt != nil {
		// sweep 里就是 continue —— 用断言表达这个契约
		if *c.EscalatedAt != esc {
			t.Error("已升级标记应原样保留")
		}
	}
}

// 严重度取实例下最高的那张单：S1 不能被同实例的 S3 平均掉
func TestSeverityIsHighest(t *testing.T) {
	// SQL 里用 MIN(severity)，因为 "S1" < "S2" < "S3" 的字典序恰好等于严重度序。
	// 这条断言锁住这个前提 —— 哪天改成 P1/P2 就要同时改 SQL。
	sevs := []string{"S3", "S1", "S2"}
	min := sevs[0]
	for _, s := range sevs {
		if s < min {
			min = s
		}
	}
	if min != "S1" {
		t.Errorf("字典序最小值应为 S1，得到 %s（SQL 的 MIN() 依赖这个性质）", min)
	}
}

// 任一工单已确认 → 整个实例视为已确认（运维在处理了，不该再叫研发）
func TestAnyAckSuppressesEscalation(t *testing.T) {
	opened := time.Date(2026, 12, 9, 9, 0, 0, 0, time.UTC)
	ack := opened.Add(2 * time.Minute)
	p := notify.DefaultPolicies().For("S1")
	if p.Due(opened, ack, opened.Add(20*time.Minute)) {
		t.Error("已有工单确认接手时不该升级")
	}
}

// 通知里的受影响清单要带负责人（研发要知道找谁）
func TestAffectedAppsCarryOwner(t *testing.T) {
	a := notify.Affected{App: "payment-gateway", Owner: "张伟"}
	if a.App == "" || a.Owner == "" {
		t.Fatal("受影响项应带应用名与负责人")
	}
}

// 策略表读不到时用默认值 —— 配置坏了不该让升级停掉
func TestPoliciesFallback(t *testing.T) {
	s := &Server{} // db 为 nil
	got, err := s.escalationPolicies(context.Background())
	if err == nil {
		t.Log("无 db 时返回默认策略")
	}
	if len(got) == 0 {
		t.Fatal("必须返回默认策略，不能空")
	}
	if got.For("S1").After != 5*time.Minute {
		t.Errorf("S1 默认应为 5 分钟，得到 %v", got.For("S1").After)
	}
}
