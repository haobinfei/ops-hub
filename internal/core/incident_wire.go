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
// "这次是父还是子"，通知层才能执行「只发父、抑制子」。

import (
	"context"

	"github.com/haobinfei/ops-hub/internal/core/incident"
	"github.com/haobinfei/ops-hub/internal/core/ticket"
)

type incidentAdapter struct{ s *incident.Store }

// Resolve 把 ticket 的入参转成 incident 的入参，结果再转回去。
func (a incidentAdapter) Resolve(ctx context.Context, in ticket.IncidentAlert) (ticket.IncidentResolved, error) {
	res, err := a.s.Resolve(ctx, incident.ResolveAlert{
		Class:       in.Class,
		Dims:        in.Dims,
		Scope:       in.Scope,
		Dep:         in.Dep,
		Rule:        in.Rule,
		At:          in.At,
		Fingerprint: in.Fingerprint,
	})
	if err != nil {
		return ticket.IncidentResolved{}, err
	}
	return ticket.IncidentResolved{
		ID: res.ID, Created: res.Created, IsResource: res.IsResource,
		ParentIDs: res.ParentIDs, ChildIDs: res.ChildIDs,
		AnchorUp: res.AnchorUp, AnchorFrom: res.AnchorFrom, AnchorTo: res.AnchorTo,
	}, nil
}

var _ ticket.IncidentResolver = incidentAdapter{}
