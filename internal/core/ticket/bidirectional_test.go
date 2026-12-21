package ticket

import (
	"os"
	"strings"
	"testing"
)

// roleFor / upstreamFiring 的角色降级已于 2026-12-19 删除（ADR 0002 Q7）。
//
// 原来这里钉的是 US-504 的「上游在响就降成 evidence」判定（7 条用例 +
// 反例 + linkAlert 接线断言）。改判后 role 只来自调用方传入的档位
// （规则 notify='evidence' 走 attachEvidence，其余 root），不再看上游时序。
//
// 这组断言改为反向：挡住旧路径被加回来。
func TestLinkAlertNoLongerDowngradesByUpstream(t *testing.T) {
	raw, err := os.ReadFile("ingest.go")
	if err != nil {
		t.Fatalf("读 ingest.go 失败（文件移动了？这个测试要跟着改）: %v", err)
	}
	body := ticketFuncBody(t, string(raw), "func (s *Store) linkAlert(")
	for _, banned := range []string{"roleFor(", "upstreamFiring(", "CauseOf("} {
		if strings.Contains(body, banned) {
			t.Errorf("linkAlert 里出现了 %s —— ADR 0002 Q7 已删除「上游在响就降级为 evidence」：\n"+
				"role 只由调用方传入的档位决定（规则 notify='evidence' / 抑制挂靠 / 共享依赖），\n"+
				"看上游时序会让同一条告警的 role 随时间漂移，且与规则级档位一词两义", banned)
		}
	}
	if strings.Contains(body, "!s.faultTree.IsRoot(") {
		t.Error("linkAlert 里不该再出现 `!IsRoot(...)` 这种「取反当症状」的代理判据（更早的旧实现）")
	}
	// 正方向：role 必须来自 roleOverride，不能有别的分支改它。
	if !strings.Contains(body, "roleOverride") {
		t.Error("linkAlert 的 role 必须来自调用方传入的 roleOverride：" +
			"它是规则档位/挂靠语义的唯一落点，写死 root 会让 evidence 告警变成根因")
	}
}

// ticketFuncBody 切出某个顶层函数的函数体（到下一个顶层 func/type/var 之前）。
//
// 与 core 包的 funcBody 是同一套做法，但这里只能在同一包内用
// （ticket 与 core 是两个包，跨包引用会让 core 的测试辅助暴露出去）。
// 剥掉整行注释后再返回 —— 上面几条断言都是"不许出现某符号"，
// 而注释里**必然**会提到被禁的旧写法（配套交代"为什么改掉它"）。
func ticketFuncBody(t *testing.T, src, signature string) string {
	t.Helper()
	start := strings.Index(src, signature)
	if start < 0 {
		t.Fatalf("找不到 %s —— 名字改了的话这个测试必须跟着改，别让它静默失效", signature)
	}
	rest := src[start:]
	end := len(rest)
	for _, marker := range []string{"\nfunc ", "\ntype ", "\nvar "} {
		if i := strings.Index(rest[1:], marker); i >= 0 && i+1 < end {
			end = i + 1
		}
	}
	return stripLineComments(rest[:end])
}
