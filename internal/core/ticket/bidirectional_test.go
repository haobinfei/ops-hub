package ticket

import (
	"os"
	"strings"
	"testing"
)

// roleFor 是 US-504 的判定内核：这条告警在单上是 root 还是 evidence。
//
// 它错起来完全无声 —— 前端只是把「根因」徽标显示成「症状」
// （Tickets.vue 里 `a.role === 'evidence' ? '症状' : '根因'`），
// 页面看起来一切正常，而真正的根因单没人看。所以这里逐条钉死。
func TestRoleFor(t *testing.T) {
	cases := []struct {
		name           string
		isRoot         bool
		bidirectional  bool
		upstreamFiring bool
		wantEvidence   bool
		why            string
	}{
		{
			name:   "根因层且非双向，上游在响也不降级",
			isRoot: true, upstreamFiring: true, wantEvidence: false,
			why: "它是根因层。上游「配了边」不等于这次因果成立 —— " +
				"把根因降成别人的症状，会让真正该看的那条告警消失",
		},
		{
			name:   "症状层，上游寂静 → 当根因",
			isRoot: false, upstreamFiring: false, wantEvidence: false,
			why: "没有上游在响时它就是本次的根因（孤立症状）。" +
				"降级必须有依据，无依据默认 root",
		},
		{
			name:   "症状层，上游在响 → 降为证据",
			isRoot: false, upstreamFiring: true, wantEvidence: true,
			why: "改造前就是这条路（app 层 + 同集群有 infra 在响）",
		},
		{
			name:   "双向节点（根因层），上游寂静 → 当根因",
			isRoot: true, bidirectional: true, upstreamFiring: false, wantEvidence: false,
			why: "US-504 的核心：dependency 自己就是根因时（连接数打满），" +
				"不能因为它在 infra 层就永远不被别人认作症状、也不能反过来永远不降级",
		},
		{
			name:   "双向节点（根因层），上游在响 → 降为证据",
			isRoot: true, bidirectional: true, upstreamFiring: true, wantEvidence: true,
			why: "这就是 layer 二值化表达不出来的那件事：磁盘满 → PG 慢。" +
				"改造前它标在 infra 层 ⇒ 永不降级 ⇒ 被当成根因，两个故障分成两张单",
		},
		{
			name:   "双向节点（症状层），上游在响 → 降为证据",
			isRoot: false, bidirectional: true, upstreamFiring: true, wantEvidence: true,
			why: "双向标记与 layer 正交：标在哪一层都走同一条判定，" +
				"否则又变成「位置决定行为」",
		},
		{
			name:   "双向节点（症状层），上游寂静 → 当根因",
			isRoot: false, bidirectional: true, upstreamFiring: false, wantEvidence: false,
			why: "同上，正交的另一半：双向节点不因为标在 app 层就无条件降级",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := roleFor(c.isRoot, c.bidirectional, c.upstreamFiring)
			if got != c.wantEvidence {
				t.Errorf("roleFor(isRoot=%v, bidirectional=%v, upstreamFiring=%v) = %v，期望 %v\n%s",
					c.isRoot, c.bidirectional, c.upstreamFiring, got, c.wantEvidence, c.why)
			}
		})
	}
}

// TestRoleForIsNotTheOldProxy 断言"双向"这个入参**真的参与了判定**。
//
// 没有这条：roleFor 里把 bidirectional 整个忽略（写成 `if isRoot { return false }`），
// 上面那张表的 7 条会**全部照旧通过** —— 因为每条都只改了 isRoot 或 upstreamFiring，
// 没有任何一条能把"忽略 bidirectional"这种改法照出来。
// 这正是本项目最容易漏的一类：参数在签名里、函数体里没人看。
func TestRoleForIsNotTheOldProxy(t *testing.T) {
	// 同一个 isRoot=true 下，双向与不双向**必须**给出不同结论
	plain := roleFor(true, false, true)
	both := roleFor(true, true, true)
	if plain == both {
		t.Fatalf("根因层下 bidirectional 必须改变结论：非双向得到 %v、双向也得到 %v\n"+
			"两者相同说明 bidirectional 没被用到 —— 那样 US-504 等于没做，"+
			"而所有既有测试仍是绿的", plain, both)
	}
	// 且方向是"双向才可能降级"
	if plain {
		t.Error("非双向的根因层类别不该被降级（它是根因）")
	}
	if !both {
		t.Error("双向节点在上游在响时该被降级（它是别人的后果）")
	}
}

// TestLinkAlertUsesRoleFor 断言建单侧**真的调用了**这个纯函数。
//
// 纯函数写对了但没人调，是本项目反复出现的失效方式（"写了但没通电"）。
// 而这段逻辑原本埋在带 DB 的事务里，没有真连库测试能覆盖到它。
func TestLinkAlertUsesRoleFor(t *testing.T) {
	raw, err := os.ReadFile("ingest.go")
	if err != nil {
		t.Fatalf("读 ingest.go 失败（文件移动了？这个测试要跟着改）: %v", err)
	}
	body := ticketFuncBody(t, string(raw), "func (s *Store) linkAlert(")
	if !strings.Contains(body, "roleFor(") {
		t.Error("linkAlert 必须调用 roleFor 决定 role：\n" +
			"判定散在事务里就没法断言，而它错起来只是把「根因」徽标显示成「症状」")
	}
	if !strings.Contains(body, "upstreamFiring(") {
		t.Error("linkAlert 必须用 upstreamFiring（按因果边问声明的上游），" +
			"而不是数同集群的任意 infra 告警：\n" +
			"后者会把双向节点数到自己，把自己降成自己的症状")
	}
	// ⚠️ 只断言"调用了 upstreamFiring"挡不住把参数换掉 —— 2026-12-10 注入验证
	// 撞到过：把最后那个参数（上游类别列表）写成 `nil`，函数名仍在、编译通过、
	// 这条断言照样绿，而判据已经退化成"什么都没问"（len(causes)==0 直接 false
	// ⇒ 症状永不降级）。所以必须锁住"上游类别确实取自因果边"。
	if !strings.Contains(body, "CauseOf(") {
		t.Error("linkAlert 必须用故障树的 CauseOf 取「本类别的上游有哪些」并传给 upstreamFiring：\n" +
			"换成 nil / 空集时函数名还在、编译也通过，但 upstreamFiring 里\n" +
			"`len(causes)==0 → return false` 会让它恒为 false —— 症状层再也不降级，\n" +
			"页面上只是少了几个「症状」徽标，看不出来功能已经没了")
	}
	if strings.Contains(body, "upstreamFiring(ctx, tx, ev.TeamName, ev.Labels[\"cluster\"], nil)") {
		t.Error("upstreamFiring 的上游类别被写成了 nil（详见上一条）")
	}
	// 判据必须来自纯函数 + 上游查询，不能退回"层级取反"
	if strings.Contains(body, "!s.faultTree.IsRoot(") {
		t.Error("linkAlert 里不该再出现 `!IsRoot(...)` 这种「取反当症状」的代理判据：\n" +
			"`不在根因层` ≠ `是症状`，双向节点正是这条等号的反例")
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
