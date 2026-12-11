package db

import (
	"strings"
	"testing"
)

// checkMissing 是 cored 启动自检的判据核心，三条形态各钉一遍。
//
// 为什么不直接测 CheckSchema：它要真连库，而本项目还没有真库测试（#19 待做）。
// 把"比对"抽成纯函数之后，缺表 / 缺列 / 都对三种情况喂两个 map 就能验 ——
// 真库那一段只剩"SELECT 出来喂进来"，出错面小得多。
func TestCheckMissingReportsMissingTableAndColumn(t *testing.T) {
	have := map[string]map[string]bool{
		"core_tickets": {"id": true},
	}

	// 都对：既不缺表也不缺列
	if err := checkMissing(have, map[string][]string{"core_tickets": {"id"}}); err != nil {
		t.Fatalf("表列都在却报错: %v", err)
	}

	// 只要求表存在（值给了 nil）也应当过
	if err := checkMissing(have, map[string][]string{"core_tickets": nil}); err != nil {
		t.Fatalf("只查表存在却报错: %v", err)
	}

	err := checkMissing(have, map[string][]string{
		"core_tickets": {"id", "app_owner"},
		"rca_playbook": nil,
	})
	if err == nil {
		t.Fatal("缺表且缺列必须报错")
	}
	msg := err.Error()
	// 报错要能直接定位：缺了哪张表、哪张表的哪一列
	for _, want := range []string{"rca_playbook", "core_tickets.app_owner"} {
		if !strings.Contains(msg, want) {
			t.Errorf("报错应包含 %s，实际:\n%s", want, msg)
		}
	}
	// 反向：already-have 的那一列不该被报成缺失
	if strings.Contains(msg, "core_tickets.id") {
		t.Errorf("core_tickets.id 明明在，不该报成缺失:\n%s", msg)
	}
}

// 输出必须稳定排序。
//
// map 迭代顺序在 Go 里是随机的 —— 不排序的话同一份缺失两次运行报出来的顺序不同，
// 看日志的人会以为是两次不同的故障；而"顺序不同"本身也会让下游做 diff 的人白忙。
func TestCheckMissingSortsOutput(t *testing.T) {
	// 两张表里 zeta 存在（缺 b、c 两列），alpha 整张不存在 ——
	// 这样"缺表"与"缺列"同时出现，才能验证两段各自排序。
	err := checkMissing(
		map[string]map[string]bool{"zeta": {"a": true}},
		map[string][]string{
			"zeta":  {"a", "c", "b"},
			"alpha": nil,
			"beta":  nil,
		})
	if err == nil {
		t.Fatal("缺表且缺列必须报错")
	}
	msg := err.Error()

	// 表名按字典序：alpha → beta
	if strings.Index(msg, "alpha") > strings.Index(msg, "beta") {
		t.Errorf("表名未排序（alpha 应在 beta 前）:\n%s", msg)
	}
	// 列名按字典序：zeta.b → zeta.c
	if strings.Index(msg, "zeta.b") > strings.Index(msg, "zeta.c") {
		t.Errorf("列名未排序（zeta.b 应在 zeta.c 前）:\n%s", msg)
	}
	// 表清单与列清单要分开报：混在一起分不清"整张表没了"和"少了几个字段"
	if !strings.Contains(msg, "缺表") || !strings.Contains(msg, "缺列") {
		t.Errorf("缺表与缺列应分开列出:\n%s", msg)
	}
	// 反向：已存在的 zeta.a 不该出现在缺列里（它被当成 want 传进去了）
	if strings.Contains(msg, "zeta.a") {
		t.Errorf("zeta.a 明明在（它在 have 里），不该报成缺失:\n%s", msg)
	}
}

// 只缺列、不缺表时，不该冒出"缺表"那一段（否则会误导人去建一张已存在的表）。
func TestCheckMissingColumnOnly(t *testing.T) {
	err := checkMissing(map[string]map[string]bool{"t": {"a": true}}, map[string][]string{"t": {"a", "b"}})
	if err == nil {
		t.Fatal("缺列必须报错")
	}
	if strings.Contains(err.Error(), "缺表") {
		t.Errorf("只缺列却报了缺表:\n%s", err.Error())
	}
	if !strings.Contains(err.Error(), "t.b") {
		t.Errorf("没点名缺哪一列:\n%s", err.Error())
	}
}
