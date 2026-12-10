package ticket

import (
	"os"
	"strings"
	"testing"
)

// 源码级断言：**ClaimRequest 绝不许碰 acknowledged_at / status**。
//
// 为什么用这种（有点土）的测法：这条约束的破坏方式不是"少写一行"，
// 而是"顺手把 ClaimRequest 改成调 transition" —— 代码照样编译、单元照样过、
// status 也照样变成 in_progress，唯一变化是**升级倒计时被停掉了**，
// 而这件事在页面上、在日志里都看不出来（运维只是再也不收到升级通知）。
//
// 本项目还没有真连库的测试（#19 待做），所以现有测法只能到这一层。
// 落点就是 write.go 里 ClaimRequest 函数体这一小段：
//   - 不许出现 acknowledged_at（那是 Claim 的语义）
//   - 不许出现 UPDATE core_tickets（申请不改任何列，只写事件行）
//   - 必须写 claim_request 这个 kind
func TestClaimRequestNeverTouchesAckOrStatus(t *testing.T) {
	raw, err := os.ReadFile("write.go")
	if err != nil {
		t.Fatalf("读 write.go 失败: %v", err)
	}
	body := string(raw)

	// 切出 ClaimRequest 的函数体：**从 `func` 那一行开始**（不含上面的注释块），
	// 到下一个顶层 func 之前。
	//
	// 刻意不含注释块：ClaimRequest 的解释注释里本来就写着"为什么不复用 Claim……
	// 写 acknowledged_at" —— 把注释算进来的话，这段就在讲"别用 ack"的同时
	// 因为出现了 ack 三个字而变红。判据只能盯代码。
	start := strings.Index(body, "func (s *Store) ClaimRequest(")
	if start < 0 {
		t.Fatal("找不到 ClaimRequest —— 名字改了的话这个测试必须跟着改，别让它静默失效")
	}
	rest := body[start:]
	end := strings.Index(rest[1:], "\nfunc ")
	if end < 0 {
		t.Fatal("找不到 ClaimRequest 之后的下一个函数")
	}
	// 再把行内注释剥掉：函数体内的注释同样会提到 ack / transition，
	// 拿注释判红是假阳性（会把"写清楚为什么不能这么做"的人罚一遍）。
	claimReq := stripLineComments(rest[:end+1])

	for _, forbidden := range []string{
		"acknowledged_at",     // 升级判据的输入，申请绝不能写它
		"UPDATE core_tickets", // 申请不改任何列
		"s.transition(",       // 那是改状态的路径
	} {
		if strings.Contains(claimReq, forbidden) {
			t.Errorf("ClaimRequest 里出现了 %q —— 申请接手不得改状态或写 ack，\n"+
				"否则研发点一下就把升级倒计时停掉了（运维还没看，升级已经不可能发生）", forbidden)
		}
	}
	if !strings.Contains(claimReq, `"claim_request"`) {
		t.Error("ClaimRequest 必须写 kind=claim_request（迁移 0048 的 CHECK 约束靠它）")
	}
}

// 反向钉住：Claim（认领）**必须**写 acknowledged_at。
// 与上一条配对，说明两者是有意分开的，不是"ClaimRequest 忘了写"。
func TestClaimDoesAck(t *testing.T) {
	raw, err := os.ReadFile("write.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	start := strings.Index(body, "func (s *Store) Claim(")
	if start < 0 {
		t.Fatal("找不到 Claim")
	}
	rest := body[start:]
	end := strings.Index(rest[1:], "\nfunc ")
	if end < 0 {
		t.Fatal("找不到 Claim 之后的下一个函数")
	}
	if !strings.Contains(rest[:end+1], "acknowledged_at") {
		t.Error("Claim（认领）应当写 acknowledged_at —— 认领就是「我在处理了」，升级该停")
	}
}

// stripLineComments 去掉 go 的 `//` 行注释（足够这套源码级断言用）。
//
// 只在行首是 `//`（允许前导空白）时剥 —— 不去处理字符串字面量里的
// `//`（如 URL），因为被断言的代码段里没有那种东西，为它写一个
// 半吊子的词法分析器反而会引入新的假阴性。
func stripLineComments(src string) string {
	lines := strings.Split(src, "\n")
	out := lines[:0]
	for _, ln := range lines {
		if strings.HasPrefix(strings.TrimSpace(ln), "//") {
			continue
		}
		out = append(out, ln)
	}
	return strings.Join(out, "\n")
}
