package db

import (
	"os"
	"strings"
	"testing"
)

// 0053 是 US-504（双向节点）的迁移。它必须**同时**做三件事，
// 少任何一件「不报错，只是功能静默失效」：
//
//	① 加 bidirectional 列        —— 少了它，整个功能没有落点
//	② 把 dependency 标成双向     —— 少了它，典型受害者的行为不变
//	③ 补 node→dependency 因果边  —— 少了它，标记是**空转**（见下）
//
// ③ 最容易被当成"顺带"而删掉，所以单独钉住。为什么它不是可选的：
// 建单侧判断"这条告警是不是别人的后果"，问的是**因果边声明的上游**
// （`CauseOf(class)` → `upstreamFiring`）。边不存在时问出来是空集，
// 而 `upstreamFiring` 对空集的回答是"没有上游在响" —— 于是双向标记
// 永远不会降级，等于没标。**用户界面上勾选框还在、还能保存、看着一切正常。**
//
// 2026-12-10 注入验证时确实如此：把这段 INSERT 删掉，全套测试全绿。
func TestBidirectionalMigrationPairsFlagWithEdge(t *testing.T) {
	const f = "migrations/0053_fault_bidirectional.sql"
	b, err := os.ReadFile(f)
	if err != nil {
		t.Fatalf("读 %s 失败（迁移改名了？这个测试要跟着改）: %v", f, err)
	}
	// 剥掉 `--` 注释行：注释里当然会写 bidirectional 这个词
	var code []string
	for _, ln := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(strings.TrimSpace(ln), "--") {
			continue
		}
		code = append(code, ln)
	}
	src := strings.Join(code, "\n")

	if !strings.Contains(src, "ADD COLUMN IF NOT EXISTS bidirectional") {
		t.Error("迁移必须新增 bidirectional 列（US-504 的落点）")
	}
	if !strings.Contains(src, "UPDATE fault_classes SET bidirectional = true") {
		t.Error("迁移必须把 dependency 标为双向：\n" +
			"它是这个缺陷最典型的受害者（PG 慢既可能是根因、也可能是宿主磁盘满的后果）")
	}
	if !strings.Contains(src, "'node-dependency'") {
		t.Error("迁移必须补 node → dependency 因果边：\n" +
			"建单侧问的是「因果边声明的上游在不在响」，边不存在 ⇒ 问出来空集 ⇒ " +
			"upstreamFiring 恒 false ⇒ 双向标记永不生效。" +
			"勾选框还在、还能保存、看着一切正常，而行为完全没变 —— 这是空转的标记")
	}
}
