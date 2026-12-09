package faulttree

// 重启类告警的分档（PRD 02 · E5 / US-501）。
//
// 为什么不在规则里配：漏配就默认 page，又回到"每个 Pod 重启都叫人"。
// 所以平台按「同一实例 5 分钟内的重启次数」自动分档，规则里的 notify 只作显式覆盖。
//
// 阈值（2026-12-09 拍板）：
//
//	1~3 次        evidence  并入宿主，不建单
//	4~10 次       ticket    建单不叫人
//	>10 次 或     page      叫人
//	连续 3 次 OOMKilled

// RestartNotify 按重启次数与 OOM 连续次数给出分诊级别。
func RestartNotify(restarts5m int, oomStreak int) Notify {
	switch {
	case oomStreak >= 3 || restarts5m > 10:
		return NotifyPage
	case restarts5m >= 4:
		return NotifyTicket
	case restarts5m >= 1:
		return NotifyEvidence
	default:
		// 0 次本不该告警；真到了这里说明规则写错了，走中间档，别直接叫人
		return NotifyTicket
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
