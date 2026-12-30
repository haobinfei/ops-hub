package core

// 僵死运行态发布单兜底扫描测试（sweepStaleReleaseOrders）。

import (
	"context"
	"testing"

	"github.com/haobinfei/ops-hub/internal/core/release"
)

func TestSweepStaleReleaseOrders(t *testing.T) {
	s, f, _, _ := newExecTestServer(t)
	// newExecTestServer 的 s.now 固定为 2026-12-29 21:00 UTC；
	// staleAfter = 2*80ms + 30s + 2min[≈2.5min] → cutoff ≈ 20:57（分钟精度字符串比较）。

	// 僵死：promoting_next 且 20:00 后没动过，挂着一条 running 执行记录
	f.orders["R-50"] = &release.Order{
		ID: "R-50", AppID: "serving", State: release.StatePromotingNext, UpdatedAt: "2026-12-29 20:00",
	}
	f.execs["R-50"] = []release.Execution{{ID: 7, OrderID: "R-50", Action: "next", Status: "running"}}

	// 仍在执行窗口内（20:59）→ 不能被扫
	f.orders["R-51"] = &release.Order{
		ID: "R-51", AppID: "serving", State: release.StatePromotingNext, UpdatedAt: "2026-12-29 20:59",
	}
	// observing 是正常等待观察窗（30min），不算僵死
	f.orders["R-52"] = &release.Order{
		ID: "R-52", AppID: "serving", State: release.StateObserving, UpdatedAt: "2026-12-29 19:00",
	}

	s.sweepStaleReleaseOrders(context.Background())

	if got := f.orders["R-50"].State; got != release.StateFailed {
		t.Fatalf("僵死单应转 failed，实际 %s", got)
	}
	if ex := f.execs["R-50"]; len(ex) != 1 || ex[0].Status != "failed" || ex[0].Message == "" {
		t.Fatalf("僵死的 running 执行记录应收尾成 failed：%+v", ex)
	}
	var sawFail bool
	for _, ev := range f.events["R-50"] {
		if ev.Action == release.ActionFail && ev.Actor == "system" {
			sawFail = true
		}
	}
	if !sawFail {
		t.Fatalf("应写 fail 事件（actor=system）：%+v", f.events["R-50"])
	}
	if got := f.orders["R-51"].State; got != release.StatePromotingNext {
		t.Fatalf("未超时的单不应被扫：%s", got)
	}
	if got := f.orders["R-52"].State; got != release.StateObserving {
		t.Fatalf("observing 不应被扫：%s", got)
	}
}
