package ticket

import (
	"strings"
	"testing"
)

// cols 与 scan() 的参数个数必须一致。
//
// 为什么值得单独测：这两处分别在文件的两端（列清单在 line ~180，scan 在 ~190），
// 加一列很容易只改一处 —— 症状是整条查询 500，而错误信息在 handler 里被
// 收窄成"查询失败"（真实原因只在日志里），排查要从数据库往上翻。
// 2026-12-09 就因为这个让工单页整个查不了。
func TestColsMatchesScan(t *testing.T) {
	cols := strings.Split(columnList, ",")
	if got, want := len(cols), scanArity; got != want {
		t.Fatalf("cols 有 %d 列，scan() 扫 %d 个字段 —— 加/删列时必须同步改 scan()", got, want)
	}
}

// incident_id 是可空列，必须 COALESCE：pgx 扫 NULL 进 string 会直接报错。
// 这类错误在"列表里恰好没有 NULL 行"的环境下测不出来，所以从 SQL 字面量上锁。
func TestNullableColumnsAreWrapped(t *testing.T) {
	// core_tickets 上这些列都可空（或曾经可空）：assigned_at/resolved_at/closed_at
	// 走 *time.Time 没问题；incident_id 走 string，必须 COALESCE。
	for _, col := range []string{"incident_id"} {
		if strings.Contains(columnList, col+"::text") &&
			!strings.Contains(columnList, "COALESCE("+col+"::text") {
			t.Errorf("%s 是可空列，扫进 string 前必须 COALESCE(..., '')\n列清单:%s", col, columnList)
		}
	}
}
