package core

// incident.IncidentResolver 的适配器。
//
// 为什么要有这一层：ticket 包与 incident 包都不该互相 import（ticket 是数据库写路径，
// incident 是合并策略），各自定义了自己的入参结构。适配放在 core 里 ——
// core 同时认识两边，是唯一适合做转换的地方。
//
// 这样 incident 包可以脱离 ticket 单独测（回放测试就是这么做的）。
//
// 父子关系（PRD 05 §#2）也在这层过一遍：ticket.IncidentEvent 需要知道
// "这次是父还是子"，供通知层拼受影响清单（父的清单来自子实例的工单）。
// 注意 ADR 0002 Q3 已取消「只发父、抑制子」——父与子各自通知。

import (
	"context"

	"github.com/haobinfei/ops-hub/internal/core/incident"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

type incidentAdapter struct{ s *incident.Store }

// Resolve 把 ticket 的入参转成 incident 的入参，结果再转回去。
func (a incidentAdapter) Resolve(ctx context.Context, in ticket.IncidentAlert) (ticket.IncidentResolved, error) {
	res, err := a.s.Resolve(ctx, incident.ResolveAlert{
		RuleID:      in.RuleID,
		Dims:        in.Dims,
		Scope:       in.Scope,
		Dep:         in.Dep,
		Rule:        in.Rule,
		At:          in.At,
		Fingerprint: in.Fingerprint,
		// 事件型标记（US-503）必须原样透传：漏了这一行，合并侧永远按
		// 状态型的 2 小时窗聚合点事件，而"没有事件窗"与"这次故障确实
		// 只发生了一次重启"在页面上长得一样 —— 静默失效。
		Event: in.Event,
	})
	if err != nil {
		return ticket.IncidentResolved{}, err
	}
	return ticket.IncidentResolved{
		ID: res.ID, Created: res.Created, IsResource: res.IsResource,
		ParentIDs: res.ParentIDs, ChildIDs: res.ChildIDs,
		AnchorUp: res.AnchorUp, AnchorFrom: res.AnchorFrom, AnchorTo: res.AnchorTo,
		Round: res.Round, Recur: res.Recur,
	}, nil
}

var _ ticket.IncidentResolver = incidentAdapter{}
