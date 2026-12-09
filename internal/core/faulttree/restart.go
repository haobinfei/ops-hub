package faulttree

// 重启类告警的分档（PRD 02 · E5 / US-501）。
//
// 为什么不在规则里配：漏配就只能靠默认值，又回到"每个 Pod 重启都建单"。
// 所以平台按「同一实例 5 分钟内的重启次数」自动分档。
//
// 阈值（2026-12-09 拍板）：
//
//	1~3 次        evidence  并入宿主，不建单
//	4~10 次       ticket    建单
//	>10 次 或     ticket    建单，且**严重度 S1**
//	连续 3 次 OOMKilled
//
// 注意最后一档：它不再叫 page，而是"建 S1 单"。因为 page 已从字典里删掉
// （谁能被叫由升级策略决定）—— 需要"立刻叫人"的表达方式是 severity=S1，
// S1 的升级时长默认 5 分钟，等价于立刻叫人，但只有一套机制。

// RestartDecision 是重启类的分诊结论。
type RestartDecision struct {
	Notify   Notify
	Severity string // "" = 用规则的严重度；有值 = 平台建议覆盖
	Reason   string
}

// RestartNotify 按重启次数与 OOM 连续次数给出分诊级别。
func RestartNotify(restarts5m int, oomStreak int) RestartDecision {
	switch {
	case oomStreak >= 3:
		return RestartDecision{
			Notify:   NotifyTicket,
			Severity: "S1",
			Reason:   "连续 3 次 OOMKilled：多半是内存上限配错或泄漏，立刻叫人",
		}
	case restarts5m > 10:
		return RestartDecision{
			Notify:   NotifyTicket,
			Severity: "S1",
			Reason:   "5 分钟内重启超过 10 次：不是抖动，立刻叫人",
		}
	case restarts5m >= 4:
		return RestartDecision{
			Notify: NotifyTicket,
			Reason: "反复重启：建单，按规则严重度叫不叫人",
		}
	case restarts5m >= 1:
		return RestartDecision{
			Notify: NotifyEvidence,
			Reason: "偶发重启：并入宿主做证据，不建单",
		}
	default:
		// 0 次本不该告警；真到了这里说明规则写错了，走中间档，别直接叫人
		return RestartDecision{
			Notify: NotifyTicket,
			Reason: "重启次数为 0 但仍触发告警：规则条件可能写错",
		}
	}
}

// IsRestartRule 判断一条规则名是不是重启类。仅按名字粗判：
// 规则作者的命名习惯是唯一可用信号，误判的代价只是分档不生效。
func IsRestartRule(rule string) bool {
	switch {
	case containsAny(rule, "重启", "Restart", "restart", "OOM", "oom"):
		return true
	}
	return false
}

func containsAny(s string, subs ...string) bool {
	for _, sub := range subs {
		if len(sub) == 0 {
			continue
		}
		if len(sub) <= len(s) && indexOf(s, sub) >= 0 {
			return true
		}
	}
	return false
}

func indexOf(s, sub string) int {
	for i := 0; i+len(sub) <= len(s); i++ {
		if s[i:i+len(sub)] == sub {
			return i
		}
	}
	return -1
}
