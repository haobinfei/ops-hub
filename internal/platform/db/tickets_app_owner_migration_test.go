package db

import (
	"strings"
	"testing"
)

// 0057 补 core_tickets.app_owner。三处最容易静默失效的地方：
//
//	① 只加列、不回填 → 历史单的 owner 永远是空串，
//	   订阅视图"按 owner 判归属"的那一级对老数据完全失效
//	   （不报错，只是永远匹配不上）
//	② 回填用了 now() 或空串兜底 → "当时没采到"与"这个 app 没负责人"
//	   变成同一件事，事后无法区分
//	③ 漏掉列本身 → /api/v1/my-incidents 直接 500
//
// 本项目没有真连库测试（#19 待做），所以断言的是"这些都写在了迁移里"。
func TestTicketsAppOwnerMigrationAddsColumn(t *testing.T) {
	src := stripSQLComments(t, "migrations/0057_tickets_app_owner.sql")

	if !strings.Contains(src, "ALTER TABLE core_tickets ADD COLUMN IF NOT EXISTS app_owner") {
		t.Fatal("0057 必须给 core_tickets 加 app_owner 列：\n" +
			"没有它 /api/v1/my-incidents 的 array_agg(tk.app_owner) 直接报错 500")
	}
	// 必须是 NOT NULL DEFAULT ''，与 0008/0009 的其它 catalog 列同口径 ——
	// 可空的话 Scan 进 string 会在 NULL 上炸（本项目在 rca.rerun_of 上踩过）。
	if !strings.Contains(src, "app_owner text NOT NULL DEFAULT ''") {
		t.Error("app_owner 必须 NOT NULL DEFAULT ''：\n" +
			"可空时 Scan 进 string 会报错（可空列扫进非指针类型，见 rca.rerun_of 的先例）")
	}
}

// 回填必须按 fingerprint 取事件表里的真实值，不能拿 now()/空串糊。
func TestTicketsAppOwnerMigrationBackfills(t *testing.T) {
	src := stripSQLComments(t, "migrations/0057_tickets_app_owner.sql")

	if !strings.Contains(src, "UPDATE core_tickets") {
		t.Fatal("0057 必须回填历史单：\n" +
			"只加列不回填的话，`WHERE app_owner <> ''` 这类过滤对老数据全部落空，\n" +
			"而页面上看不出「是没采到」还是「这一列刚加」")
	}
	if !strings.Contains(src, "core_alert_events") {
		t.Error("回填必须从 core_alert_events 取（那里 0008 起就有 app_owner）：\n" +
			"事件表是唯一的事实来源，凭空造值等于污染")
	}
	// 回填只能填空的，不能覆盖已有的（迁移可重入）。
	if !strings.Contains(src, "t.app_owner = ''") {
		t.Error("回填必须加 `AND t.app_owner = ''`：\n" +
			"否则重复执行会覆盖已经写好的值（迁移重跑时把新数据抹回旧值）")
	}
	// 反向：不能出现 now() 兜底。
	if strings.Contains(strings.ToLower(src), "set app_owner = now()") {
		t.Error("app_owner 不能用 now() 兜底 —— 那是把时间戳塞进负责人字段")
	}
}
