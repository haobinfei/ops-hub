package db

import (
	"strings"
	"testing"
)

// 0056 是 #7 后半（值班轮换规则）的迁移。三处最容易静默失效的地方：
//
//	① `roster_id` 的部分唯一索引**少了谓词**（WHERE roster_id IS NOT NULL）
//	   → 人工班次（roster_id 为 NULL）之间互相冲突，而"双人值班"是 0044
//	   明确允许的合理需求；或者反过来，谓词写成 IS NULL，铺班的幂等直接失效
//	② `skip_dates` 没有格式约束 → 格式写错的日期永远匹配不上任何一天，
//	   那天照常排班，而排班人以为已经跳过了（静默失效）
//	③ `core_oncall_roster_members` 少了 UNIQUE(roster_id, idx) →
//	   "第 N 轮是谁"有两个答案，而页面只会显示其中一个
//
// 本项目没有真连库测试（#19 待做），所以断言的是"这些约束确实写在了迁移里"。
func TestOncallRosterMigrationHasCoreTables(t *testing.T) {
	src := stripSQLComments(t, "migrations/0056_oncall_roster.sql")

	for _, tbl := range []string{
		"CREATE TABLE IF NOT EXISTS core_oncall_rosters",
		"CREATE TABLE IF NOT EXISTS core_oncall_roster_members",
	} {
		if !strings.Contains(src, tbl) {
			t.Fatalf("0056 缺少 %s（值班轮换规则的落点）", tbl)
		}
	}
	// 成员顺序必须唯一：两条 idx=1 的话"第 1 轮是谁"有两个答案，
	// 而页面只会显示其中一个 —— 从页面上完全看不出少了人。
	if !strings.Contains(src, "UNIQUE (roster_id, idx)") {
		t.Error("core_oncall_roster_members 必须有 UNIQUE(roster_id, idx)：\n" +
			"重复序号会让「第 N 轮是谁」有两个答案，而页面只显示其中一个")
	}
	// 删规则要连带删成员（成员离开规则就没有意义了，留着就是脏数据）。
	if !strings.Contains(src, "ON DELETE CASCADE") {
		t.Error("core_oncall_roster_members.roster_id 必须是 ON DELETE CASCADE：\n" +
			"规则删了成员还留着的话，下一条同 id 的规则（uuid 不会重复，但清理过 " +
			"数据后可能）会继承一批不认识的成员")
	}
}

// 轮换间隔与铺班天数都必须 > 0。
//
// 间隔为 0 时每班的起止时间相同、永远查不到在班的人；铺班天数为 0 时
// 一条班次都铺不出来。两者都**不报错** —— 规则看起来配好了。
func TestOncallRosterMigrationGuardsPositiveNumbers(t *testing.T) {
	src := stripSQLComments(t, "migrations/0056_oncall_roster.sql")
	if !strings.Contains(src, "unit_seconds  integer NOT NULL CHECK (unit_seconds > 0)") {
		t.Error("unit_seconds 必须 NOT NULL 且 CHECK > 0：\n" +
			"间隔为 0 时每班的起止时间相同，永远查不到在班的人 —— 而规则看起来是配好的")
	}
	if !strings.Contains(src, "horizon_days  integer NOT NULL DEFAULT 30 CHECK (horizon_days > 0)") {
		t.Error("horizon_days 必须 CHECK > 0 且有默认值：\n" +
			"为 0 时一条班次都铺不出来（保存成功、值班表空的）")
	}
}

// skip_dates 必须是 text[] + 格式约束。
//
// 两条取舍都要留住：
//   - 用 text[] 而不是 date[]：这是一组**日历日字面量**（"12 月 25 日不
//     排班"），不带时刻也不带时区。转成 date 再由 driver 转回 Go 的
//     time.Time，反而多一层"哪个时区算这一天"的歧义。
//   - 必须有 CHECK：格式写错的日期匹配不上任何一天，那天照常排班，
//     而排班人以为跳过了（静默失效）。
func TestOncallRosterMigrationValidatesSkipDates(t *testing.T) {
	src := stripSQLComments(t, "migrations/0056_oncall_roster.sql")
	if !strings.Contains(src, "skip_dates    text[] NOT NULL DEFAULT '{}'") {
		t.Error("skip_dates 必须是 text[] 且默认空数组（空数组 = 不跳，不是 NULL）：\n" +
			"NULL 会让「没配跳过日期」与「查不出来」混成一件事")
	}
	if !strings.Contains(src, "array_to_string(skip_dates, ',')") {
		t.Error("skip_dates 必须有格式 CHECK —— 格式错的日期永远匹配不上任何一天，" +
			"那天照常排班而排班人以为跳过了（静默失效）。\n" +
			"⚠️ 注意不能用子查询（`<@ ARRAY(SELECT …)` 在 CHECK 里非法）")
	}
	if strings.Contains(src, "<@ ARRAY") {
		t.Error("CHECK 里不能出现子查询形式的数组包含（PostgreSQL 不允许）—— 那是写不进去的迁移")
	}
}

// 班次表要补齐两列：归属规则 id + 规则名快照。
func TestOncallShiftsMigrationAddsRosterColumns(t *testing.T) {
	src := stripSQLComments(t, "migrations/0056_oncall_roster.sql")
	if !strings.Contains(src, "ADD COLUMN IF NOT EXISTS roster_id uuid REFERENCES core_oncall_rosters(id) ON DELETE SET NULL") {
		t.Error("core_oncall_shifts.roster_id 必须存在且 ON DELETE SET NULL：\n" +
			"NULL = 人工排班（铺班绝不碰它）；删规则**不该连带删历史交接记录**" +
			"（「上个月 3 号谁值班」是审计事实）")
	}
	if !strings.Contains(src, "ADD COLUMN IF NOT EXISTS roster_name text") {
		t.Error("core_oncall_shifts.roster_name 必须存在（规则名快照）：\n" +
			"规则会改名甚至被删，roster_id 在删规则后变 NULL —— 此时「这班是哪个" +
			"规则铺的」就彻底没了，而它正是复盘唯一线索")
	}
}

// 铺班幂等靠"部分唯一索引 + ON CONFLICT DO NOTHING"。
//
// 谓词是 `WHERE roster_id IS NOT NULL`：
//   - 少了谓词 → NULL 之间不冲突（PostgreSQL 的 NULL 互不相等），人工班次
//     可以随便重叠，而**生成班次**的幂等还在 —— 看起来能跑，但谓词写反
//     （IS NULL）就会把全部生效范围换成人工班次那一侧，铺班立刻产生重复行。
//   - 必须是部分索引，不能是全表唯一：全表唯一的话同一时刻只能有一条班次，
//     "双人值班"（0044 明确允许）直接存不进去。
func TestOncallShiftsRosterSlotIndexIsPartial(t *testing.T) {
	src := stripSQLComments(t, "migrations/0056_oncall_roster.sql")
	if !strings.Contains(src, "CREATE UNIQUE INDEX IF NOT EXISTS core_oncall_shifts_roster_slot_uniq") {
		t.Error("必须有 core_oncall_shifts_roster_slot_uniq 这个唯一索引：\n" +
			"铺班的幂等（ON CONFLICT DO NOTHING）完全靠它 —— 没有它重复铺班会产生重复行")
	}
	if !strings.Contains(src, "WHERE roster_id IS NOT NULL") {
		t.Error("部分唯一索引的谓词必须是 WHERE roster_id IS NOT NULL（不能是 IS NULL，也不能全省）：\n" +
			"IS NULL 会把生效范围换到人工班次那一侧 —— 铺班的幂等立刻失效；" +
			"全省则「双人值班」存不进去（同一时刻只能有一条班次）")
	}
	// ON CONFLICT 侧与索引谓词必须一致，那条断言在 core 包的
	// oncall_roster_contract_test.go 里（它离那句 SQL 更近）。
}
