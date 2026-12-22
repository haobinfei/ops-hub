package alertkind

// Notify 响应档位：只决定**建不建单**，不决定"叫不叫人"。
//
//	ticket    建单；叫不叫人由实例严重度 + 升级策略决定
//	evidence  不建单，做证据（挂宿主单或落孤儿单）；术语层称「线索」
//
// 为什么没有 page（2026-09 拍板删除）：
// "谁能被叫"由 incident 严重度 + 升级策略决定（core_escalation_policy），
// 而不是由单条规则决定。保留一个"page"字段等于有两套叫人逻辑，
// 而它在建单层从来没实现过（只判断了 IsEvidence）。
type Notify string

const (
	NotifyTicket   Notify = "ticket"
	NotifyEvidence Notify = "evidence"
)

func (n Notify) Valid() bool {
	return n == NotifyTicket || n == NotifyEvidence
}

// IsEvidence 只有字面 evidence 为真。
// 空值与非法值都按 ticket 处理 —— 默认"建单"，漏配不会丢告警。
func (n Notify) IsEvidence() bool { return n == NotifyEvidence }
