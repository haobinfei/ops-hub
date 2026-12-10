package ticket

import (
	"strings"
	"testing"
)

// 「申请接手」的状态闸门（US-302）。
//
// 判据是"已关闭的单不能再申请"。resolved 必须**仍可申请** ——
// 研发对整个故障实例可能还有话说，而实例本身还在（其他单还没好）；
// 把它一并挡掉是过度收窄，会让"能评论"在实际场景里无声地少一块。
func TestClaimRequestBlocked(t *testing.T) {
	cases := []struct {
		status string
		block  bool
	}{
		{"open", false},
		{"in_progress", false},
		{"resolved", false}, // 刻意允许：实例可能还在跑
		{"closed", true},    // 已收口，申请了没人处理
	}
	for _, c := range cases {
		reason := claimRequestBlocked(c.status)
		if (reason != "") != c.block {
			t.Errorf("status=%s：期望 block=%v，得到 %q", c.status, c.block, reason)
		}
	}
}

// 被拒绝时**必须给出理由**，不能返回空串当"没问题"。
// 空理由会让 handler 拼出「当前状态不允许这个操作（）」这种话，
// 用户看不出到底是哪条规则挡的。
func TestClaimRequestBlockedAlwaysHasReason(t *testing.T) {
	if r := claimRequestBlocked("closed"); r == "" {
		t.Error("被挡住时必须给出可读理由")
	} else if !strings.Contains(r, "已关闭") {
		t.Errorf("理由要说清是已关闭，得到 %q", r)
	}
}

// 未知状态要**放行**而不是拦下：状态是 text 列，将来加状态时
// 一条"未登记的默认拒绝"会让新流程安静地少一个入口。
// 真正的写保护在 SQL 层（claimRequestBlocked 只管已关闭这一条）。
func TestClaimRequestBlockedUnknownStatusPasses(t *testing.T) {
	if r := claimRequestBlocked("some_future_status"); r != "" {
		t.Errorf("未知状态不该被这个闸门拦下（会安静地少入口），得到 %q", r)
	}
}
