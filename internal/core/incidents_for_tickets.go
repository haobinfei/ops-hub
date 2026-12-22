package core

// 把「故障实例」徽标挂到工单列表上（PRD 05 #13：工单页显示 incident）。
//
// 为什么用内嵌指针而不是给 ticket.Ticket 加字段：
//   ① ticket 包不能 import core（core 已经 import 它，会成环），
//      而徽标的口径（类别中文名、标题拼法、"还有几张单"的说法）必须留在 core 的纯函数里；
//   ② 内嵌 `*ticket.Ticket` 会把它的字段**平铺**进 JSON，
//      前端拿到的还是原来那个形状（`d.tickets[].code` 照旧），只是多了一个 incident 字段。
//      换成给 Ticket 加字段，就把"数据形状"和"判据"劈到了两个包里，
//      下次改口径要动两个地方 —— 正是 PRD 02 §0 #11 想避免的。

import (
	"context"
	"encoding/json"

	"github.com/haobinfei/ops-hub/internal/core/ticket"
	"github.com/haobinfei/ops-hub/internal/platform/logx"
)

// ticketRow 是工单列表的响应行：原工单字段 + 实例徽标。
type ticketRow struct {
	*ticket.Ticket
	Incident *IncidentBadge `json:"incident,omitempty"`
}

// incidentBadgeInfo 是查库得到的一行实例信息（还没算徽标）。
type incidentBadgeInfo struct {
	RuleID      string
	RuleName    string
	AnchorLevel string
	Dims        map[string]string
	Status      string
	// TicketCount 是实例下**全部**工单数（含本单）；徽标要的兄弟单数在这里减 1。
	TicketCount int
	// Severity 是仍在响的工单里最严重的级别。
	Severity string
}

// fetchIncidentBadges 批量拉实例信息（一次查询，不是每单一次）。
//
// 查不到任何实例（列表里全是历史单 / 人工单）时返回空 map —— 这不是错误，
// 调用方按"没有徽标"处理即可，**不要**报 500。
func (s *Server) fetchIncidentBadges(ctx context.Context, incIDs []string) (map[string]IncidentBadge, error) {
	out := map[string]IncidentBadge{}
	if len(incIDs) == 0 {
		return out, nil
	}
	rows, err := s.db.Query(ctx, `
		SELECT i.id::text, i.anchor_rule_id, i.anchor_level, i.dims, i.status,
		       (SELECT count(*)::int FROM core_tickets t2 WHERE t2.incident_id = i.id),
		       COALESCE((SELECT MIN(t3.severity) FROM core_tickets t3
		                 WHERE t3.incident_id = i.id AND t3.status IN ('open','in_progress')), '')
		FROM core_incidents i
		WHERE i.id = ANY($1::uuid[])`, incIDs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	info := map[string]incidentBadgeInfo{}
	for rows.Next() {
		var id string
		var dims []byte
		var it incidentBadgeInfo
		if err := rows.Scan(&id, &it.RuleID, &it.AnchorLevel, &dims, &it.Status, &it.TicketCount, &it.Severity); err != nil {
			// 单行扫失败不整页失败：徽标是**附加信息**，缺了它工单列表照样能用。
			// 但必须记日志 —— 静默跳过会让人以为"这些单本来就没有实例"。
			logx.Ctx(ctx).Warn("扫故障实例信息失败，该行徽标将缺失", "err", err, "incident", id)
			continue
		}
		it.Dims = map[string]string{}
		if len(dims) > 0 {
			// dims 解析失败同样不致命（无维度时 InstanceTitle 会走"无维度"分支）。
			_ = json.Unmarshal(dims, &it.Dims)
		}
		it.RuleName = s.ruleNameOrID(ctx, it.RuleID)
		info[id] = it
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	for id, it := range info {
		out[id] = badgeFrom(id, it)
	}
	return out, nil
}

// badgeFrom 把查库得到的一行组装成徽标。
//
// **单独抽出来是为了可测**：这里有两处"差一"性质的判断（兄弟单数、异常数据夹取），
// 埋在带 DB 的循环里就只能靠集成测试覆盖 —— 而本项目至今没有真连库的测试（PRD 05 #19），
// 等于没人测。收尾做注入时正是这里漏掉了（把 -1 去掉没有一个测试变红）。
func badgeFrom(id string, it incidentBadgeInfo) IncidentBadge {
	// 兄弟单数 = 实例下**全部**工单数 - 本单。
	//
	// SQL 那边 count 的是实例下所有单（含本单），因为"本单也在其中"是它的自然含义；
	// 徽标要表达的是"还有别的单"，所以必须减 1。含本单的话，
	// 1 张单的实例会显示"另有 1 张单"（明明只有它自己），人会去找那张不存在的单。
	sibling := it.TicketCount - 1
	if sibling < 0 {
		// 负数是异常数据：有单指向该实例，但实例下查不到任何单。
		// 夹到 0 而不是让它显示成负数 —— "-1 张单" 看着像系统坏了，
		// 而它其实只表示"归属数据暂时对不上"。
		sibling = 0
	}
	return NewIncidentBadge(id,
		InstanceTitle(it.RuleName, it.AnchorLevel, it.Dims),
		it.RuleName, it.Status, sibling, it.Severity)
}

// withIncidentBadges 把徽标挂到列表行上（无徽标的行保持 Incident 为 nil）。
func withIncidentBadges(list []*ticket.Ticket, badges map[string]IncidentBadge) []ticketRow {
	out := make([]ticketRow, 0, len(list))
	for _, t := range list {
		row := ticketRow{Ticket: t}
		if t.IncidentID != "" {
			if b, ok := badges[t.IncidentID]; ok {
				// 直接取址即可：b 的生命周期止于这次 if 作用域，每轮循环体
				// 都会新建一个 b，所以同实例的多行各自独立。
				// （不要为了"保险"先拷一份再取址 —— 多余的，而且会让人误以为
				//  这里真有共享风险，将来"修复"出一个新 bug。收尾注入验证过：
				//  把它改成共享同一个指针，测试会红，说明覆盖是有效的。）
				row.Incident = &b
			}
		}
		out = append(out, row)
	}
	return out
}
