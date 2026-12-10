package core

import (
	"os"
	"strings"
	"testing"
)

// 源码级断言：**订阅视图下发按钮之前，必须真的去查调用者的写权限**。
//
// 为什么需要这一层（它是本次收尾时用 bug 注入发现的真实盲区）：
// 纯函数 ActionsForSubscriber / BuildSubscriptionRow 都被单测钉住了，
// 但"handler 有没有把真实权限传进去"没有任何测试能发现 —— 我把
//
//	canWrite = s.canComment(r, id, tteam)
//
// 换成
//
//	canWrite := tid != ""   // 有单就算有权限
//
// 之后，**全部测试依然是绿的**，编译也干净（只是多一个 _ = tteam）。
//
// 这正是本项目反复出现的"纯函数写了但没接线"：判据本身被测得很牢，
// 接线断了却没人知道 —— 而这次的后果是只读角色（readonly，有 ticket:read
// 但没有 ticket:comment）会拿到一个点下去 403 的「申请接手」按钮。
//
// 本项目还没有真连库/真起 http 的测试（#19 待做），所以只能到这一层：
// 落点就是 handleMyIncidents 里算 canWrite 的那一小段。
func TestMyIncidentsWiresRealPermissionCheck(t *testing.T) {
	raw, err := os.ReadFile("subscription_api.go")
	if err != nil {
		t.Fatalf("读 subscription_api.go 失败: %v", err)
	}
	body := string(raw)

	start := strings.Index(body, "func (s *Server) handleMyIncidents(")
	if start < 0 {
		t.Fatal("找不到 handleMyIncidents —— 名字改了的话这个测试必须跟着改，别让它静默失效")
	}
	rest := body[start:]
	end := strings.Index(rest[1:], "\nfunc ")
	if end < 0 {
		t.Fatal("找不到 handleMyIncidents 之后的下一个函数")
	}
	// 剥掉行注释：这段代码的注释里正写着"必须按这张单的团队判权限"，
	// 拿注释判会假阳性（把"写清楚为什么"的人罚一遍）。
	// 也要注意：下面的 forbidden 里有些词**只出现在注释里**，剥掉后才判得准。
	fn := stripLineComments(rest[:end+1])

	// ① 必须调用真实的权限判定，并把**落点单的团队**传进去。
	if !strings.Contains(fn, "s.canComment(r, id, tteam)") {
		t.Error("handleMyIncidents 必须用 s.canComment(r, id, tteam) 判调用者写权限：\n" +
			"tteam 是落点单的团队名。少传它就会按'我所属的任意团队'判，\n" +
			"在'团队 A 有 comment、单却属于团队 B'时下发一个点了 403 的按钮。")
	}
	// ② 不许用"有单就算有权限"这类占位判断冒充权限检查。
	if strings.Contains(fn, "canWrite := tid !=") || strings.Contains(fn, "canWrite = tid !=") {
		t.Error("canWrite 不能用 tid != \"\" 当替身 —— 那是'有落点'，不是'有权限'。\n" +
			"两者在只读角色上恰好一个真一个假，写成这样就退回了安慰剂按钮。")
	}
	// ③ canWrite 必须真的进了组装函数（算了不用 = 白算）。
	if !strings.Contains(fn, "canWrite)") {
		t.Error("算出来的 canWrite 必须传给 BuildSubscriptionRow，否则等于没判权限")
	}
	// ④ 不许出现"忽略变量"式的敷衍（_ = tteam 就是接线断了的迹象）。
	if strings.Contains(fn, "_ = tteam") {
		t.Error("出现了 _ = tteam —— 落点单的团队被算了却没用，权限判定的接线断了")
	}
}

// 反向：ActionsNote 也要真的被组装进行里。
// 少了它，只读角色看到一排没有按钮的空格子却没有任何解释，
// 分不清是"与我无关"还是"我没权限"。
func TestSubscriptionRowCarriesActionsNote(t *testing.T) {
	raw, err := os.ReadFile("subscription.go")
	if err != nil {
		t.Fatal(err)
	}
	body := string(raw)
	start := strings.Index(body, "func BuildSubscriptionRow(")
	if start < 0 {
		t.Fatal("找不到 BuildSubscriptionRow")
	}
	rest := body[start:]
	end := strings.Index(rest[1:], "\nfunc ")
	if end < 0 {
		t.Fatal("找不到 BuildSubscriptionRow 之后的下一个函数")
	}
	fn := stripLineComments(rest[:end+1])
	if !strings.Contains(fn, "ActionsNote(") {
		t.Error("BuildSubscriptionRow 必须带上 ActionsNote：按钮被关掉时要给出理由，\n" +
			"留白会让人以为页面坏了（三种原因在界面上长得一模一样）")
	}
}

// stripLineComments 去掉 go 的 `//` 行注释（足够这套源码级断言用）。
//
// 与 internal/core/ticket/claimreq_contract_test.go 里那个同名函数是两份 ——
// 两个包各自可见，不共享。逻辑简单到不值得为它建一个公共测试包；
// 但改的时候要意识到有两处（这里刻意写明，避免下一个人以为只有一份）。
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
