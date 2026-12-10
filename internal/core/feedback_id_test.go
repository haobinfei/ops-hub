package core

import "testing"

// looksLikeUUID 是「非法 id 变 500」的守门：这些 id 直接进 ::uuid 转换，
// 格式不对时 PG 抛 22P02，会被翻成 500 —— 而那是用户传错参数，应当是 400。
// 前端拿 500 会显示"服务异常"，运维就会来查平台而不是查自己传了什么。

func TestLooksLikeUUID(t *testing.T) {
	ok := []string{
		"123e4567-e89b-12d3-a456-426614174000",
		"123E4567-E89B-12D3-A456-426614174000", // 大写也认
		"00000000-0000-0000-0000-000000000000", // 全零不是合法 uuid（版本位无效），但形态合法
	}
	for _, s := range ok {
		if !looksLikeUUID(s) {
			t.Fatalf("%q 应当被判为合法形态", s)
		}
	}

	bad := []string{
		"",
		"abc",
		"123e4567e89b12d3a456426614174000",    // 少了连字符（32 位压缩形态不认）
		"123e4567-e89b-12d3-a456-42661417400", // 少一位
		"123e4567-e89b-12d3-a456-4266141740000",
		"123e4567-e89b-12d3-a456-42661417400g",  // 非法十六进制字符
		"123e4567xe89b-12d3-a456-426614174000",  // 连字符位置不对
		"'; DROP TABLE core_tickets; --",        // 注入形态
		"123e4567-e89b-12d3-a456-426614174000 ", // 尾部空格（未 trim 时不该放过）
	}
	for _, s := range bad {
		if looksLikeUUID(s) {
			t.Fatalf("%q 不该被判为合法形态，否则会 500 而不是 400", s)
		}
	}
}

func TestBadIDField(t *testing.T) {
	valid := "123e4567-e89b-12d3-a456-426614174000"
	// 全部合法 → 空串
	if f := badIDField("ticket_id", valid, "incident_id", valid); f != "" {
		t.Fatalf("都合法时不该报错，得到 %q", f)
	}
	// 空值跳过（不该因为"没传"就报错，那是另一个校验的职责）
	if f := badIDField("ticket_id", "", "silence_id", valid); f != "" {
		t.Fatalf("空字段应当跳过，得到 %q", f)
	}
	// 首个非法字段被指出
	if f := badIDField("ticket_id", "not-a-uuid", "incident_id", valid); f != "ticket_id" {
		t.Fatalf("应指出 ticket_id，得到 %q", f)
	}
	if f := badIDField("ticket_id", valid, "incident_id", "xxx"); f != "incident_id" {
		t.Fatalf("应指出 incident_id，得到 %q", f)
	}
}
