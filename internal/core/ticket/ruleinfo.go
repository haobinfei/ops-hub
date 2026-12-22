package ticket

import (
	"context"
	"strings"

	"github.com/haobinfei/ops-hub/internal/core/alertkind"
)

// RuleMeta 是建单分诊需要的规则收敛语义（来自规则中心生效版本）。
type RuleMeta struct {
	ID      string
	Name    string
	Team    string
	Notify  string
	Signal  string
	Runbook string
}

func (m RuleMeta) NotifyValue() alertkind.Notify {
	n := alertkind.Notify(strings.TrimSpace(m.Notify))
	if !n.Valid() {
		return alertkind.NotifyTicket
	}
	return n
}

// IsEvent 事件型判据：规则声明 signal=point，或旧规则名形态兜底（低置信）。
func (m RuleMeta) IsEvent() bool {
	return strings.TrimSpace(m.Signal) == "point" || alertkind.IsEventRule(m.Name)
}

// SuppressEdge 一条规则级抑制边（from → to，必须带等值维度才生效）。
type SuppressEdge struct {
	From  string
	Equal string
}

// RuleResolver 是 ticket 包对规则中心的只读依赖（接口隔离，避免包间循环）。
type RuleResolver interface {
	LookupRule(ctx context.Context, ruleID string) (RuleMeta, bool)
	LookupRuleByName(ctx context.Context, name string) (RuleMeta, bool)
	UpstreamRules(ctx context.Context, ruleID string) []string
	SuppressEdges(ctx context.Context, ruleID string) []SuppressEdge
}

// ruleMetaOf 取规则元数据：优先规则 ID；旧数据只有规则名时按名兜底。
func (s *Store) ruleMetaOf(ctx context.Context, ruleID, ruleName string) (RuleMeta, bool) {
	if s.rules == nil {
		return RuleMeta{}, false
	}
	if strings.TrimSpace(ruleID) != "" {
		if m, ok := s.rules.LookupRule(ctx, ruleID); ok {
			return m, true
		}
	}
	if strings.TrimSpace(ruleName) != "" {
		if m, ok := s.rules.LookupRuleByName(ctx, ruleName); ok {
			return m, true
		}
	}
	return RuleMeta{}, false
}
