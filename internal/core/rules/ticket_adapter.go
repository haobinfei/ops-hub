package rules

import (
	"context"

	"github.com/haobinfei/ops-hub/internal/alertengine"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

// Catalog 实现 ticket.RuleResolver（ticket 包对规则中心只读依赖）。

func metaOf(r alertengine.Rule) ticket.RuleMeta {
	return ticket.RuleMeta{
		ID: r.ID, Name: r.Name, Team: r.TeamName,
		Notify: r.Notify, Signal: r.Signal, Runbook: r.Runbook,
	}
}

func (c *Catalog) LookupRule(ctx context.Context, ruleID string) (ticket.RuleMeta, bool) {
	r, ok := c.Rule(ctx, ruleID)
	if !ok {
		return ticket.RuleMeta{}, false
	}
	return metaOf(r), true
}

func (c *Catalog) LookupRuleByName(ctx context.Context, name string) (ticket.RuleMeta, bool) {
	r, ok := c.RuleByName(ctx, name)
	if !ok {
		return ticket.RuleMeta{}, false
	}
	return metaOf(r), true
}

func (c *Catalog) UpstreamRules(ctx context.Context, ruleID string) []string {
	return c.Causes(ctx, ruleID)
}

func (c *Catalog) SuppressEdges(ctx context.Context, ruleID string) []ticket.SuppressEdge {
	edges := c.Suppressors(ctx, ruleID)
	out := make([]ticket.SuppressEdge, 0, len(edges))
	for _, e := range edges {
		out = append(out, ticket.SuppressEdge{From: e.From, Equal: e.Equal})
	}
	return out
}
