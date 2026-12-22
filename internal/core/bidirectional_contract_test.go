package core

import (
	"strings"
	"testing"
)

// TestRoleForIsGone 断言"上游在响 ⇒ 降级为 evidence"的判定已彻底移除（ADR 0002 Q7）。
// 旧类别级故障树与双向节点概念已随 ADR 0003 删除。
func TestRoleForIsGone(t *testing.T) {
	code := stripLineComments(readCoreFile(t, "ticket/ingest.go"))
	for _, banned := range []string{"func roleFor(", "func upstreamFiring(", "roleFor(", "upstreamFiring("} {
		if strings.Contains(code, banned) {
			t.Errorf("ticket/ingest.go 里仍出现 %s —— ADR 0002 Q7 已删除角色降级，必须连定义一起删", banned)
		}
	}
}
