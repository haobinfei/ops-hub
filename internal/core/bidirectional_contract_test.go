package core

// US-504「双向节点」的接线断言。
//
// 加一列 bidirectional 涉及四段，任何一段漏掉都**不报错**：
//
//	迁移 0053 建列 → faulttree.reload 的 SELECT/Scan 没跟上 → 字段恒为 false
//	FaultClass 有字段 → UpsertClass 的 INSERT 没跟上          → 页面勾了存不下去
//	读到了 → 建单侧不消费（roleFor 的入参）                    → 页面勾了没用
//	fault_classes 有边 → node→dependency 因果边不存在          → 问不出上游，勾了也没用
//
// 本项目没有真连库测试（#19 待做），所以只能断言"这一行确实在"。
// 这些断言看着笨，挡住的正是最常见的失效方式：写完了但没通电。

import (
	"strings"
	"testing"
)

// TestClassUpsertCarriesBidirectional 断言**写入**侧的列清单包含 bidirectional。
//
// 没有这条：INSERT 少一列时 SQL 依然合法（$4 可以映射到 action），
// 于是"页面上勾了双向、保存成功、刷新后勾没了" —— 用户会以为是页面 bug，
// 而实际是写入侧根本没接。注入验证时这条确实假绿过（见 memory）。
func TestClassUpsertCarriesBidirectional(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "faulttree/faulttree.go"), "func (r *Resolver) UpsertClass(")
	if !strings.Contains(body, "bidirectional") {
		t.Error("UpsertClass 的 INSERT / UPDATE 必须带 bidirectional 列：\n" +
			"漏了它，页面勾上双向、保存返回成功、刷新后勾选消失 —— " +
			"而 SQL 照样合法（参数会错位映射到别的列），没有任何报错")
	}
}

// TestClassReloadReadsBidirectional 断言**读取**侧的 SELECT/Scan 包含 bidirectional。
//
// 没有这条：SELECT 少一列、Scan 少一个目标时，编译通过、查询成功，
// 而 c.Bidirectional 恒为 false —— 也就是说"库里标了双向，运行期一律当非双向"。
// 这是最隐蔽的一种：**数据是对的，代码丢了它**。
// 2026-12-10 注入验证时，把这个字段从 SELECT 里删掉，全套测试（含 core 包
// 里所有既有断言）**全绿**，才补的这条。
func TestClassReloadReadsBidirectional(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "faulttree/faulttree.go"), "func (r *Resolver) reload(")
	if !strings.Contains(body, "SELECT id, name, layer, bidirectional, action") {
		t.Error("reload 的 SELECT 必须显式列出 bidirectional：\n" +
			"漏了它，Scan 的目标个数会对不上（编译能过是因为 Scan 是变参）—— " +
			"或者更糟：列序错位，把 action 当成 bidirectional 读进 bool")
	}
	if !strings.Contains(body, "&c.Bidirectional") {
		t.Error("reload 的 Scan 必须接住 &c.Bidirectional：\n" +
			"只加列不接，字段恒为 false ⇒ 库里标了双向而运行期一律当非双向。" +
			"症状与「这次故障确实没有双向节点」完全同形")
	}
}

// TestFaultTreePageExposesBidirectional 断言配置页**能标双向**。
//
// 没有这条：后端全链通了（列、读写、判定），而页面上没有入口 ——
// 运维只能写 SQL 去改，而 US-504 的原文是「作为运维，**我能在树上标记**」。
// 更要紧的是后者：勾选框若没绑到 bidirectional 字段（比如绑成了别的名字），
// 点一下看起来有反应、保存也成功（字段没变，后端照收），刷新后勾选消失。
func TestFaultTreePageExposesBidirectional(t *testing.T) {
	vue := readWebFile(t, "../../web/src/views/FaultTree.vue")
	code := stripLineComments(vue)
	if !strings.Contains(code, "v-model=\"selectedClass.bidirectional\"") {
		t.Error("属性面板必须有一个绑定到 selectedClass.bidirectional 的控件：\n" +
			"绑错字段名时，勾选看起来正常、保存也成功（后端照收未变的字段），" +
			"刷新后勾选消失 —— 用户会以为是页面 bug")
	}
	if !strings.Contains(code, "v-model=\"newClass.bidirectional\"") {
		t.Error("新建类别弹窗也要能标双向：\n" +
			"只能建完再点开改一次，等于把一个必填语义拆成两步操作")
	}
	// 像素级的排布不能靠注释自证：双向节点必须在画布上**单占一列**，
	// 否则它按 layer 被塞进左边或右边，看起来就是个普通根因/症状节点，
	// 勾选框勾没勾在画布上完全看不出来。
	if !strings.Contains(code, "xBoth") {
		t.Error("buildGraph 必须给双向节点单独一列（xBoth）：\n" +
			"按 layer 塞进左右任一侧，画布上就看不出「这个节点可两头站」——" +
			"而画布正是运维看这张图的唯一理由")
	}
	if !strings.Contains(code, "c.bidirectional") {
		t.Error("画布节点/颜色必须读 bidirectional：\n" +
			"只按 layer 分色的话，双向节点与纯根因节点长得一模一样")
	}
}

// TestRoleForIsTheOnlyJudgement 断言"双向 + 上游在响 ⇒ 降级"只有一处实现。
//
// 判据若在 ticket 包内被抄第二份（比如有人为了"顺手"在 route 里再判一次），
// 两处一定漂移：一处认双向、另一处不认，于是同一条告警在不同路径上
// 一会儿是根因一会儿是症状，而两处代码单看都对。
func TestRoleForIsTheOnlyJudgement(t *testing.T) {
	src := readCoreFile(t, "ticket/ingest.go")
	// 剥注释：注释里必然提到双向（交代为什么这么改）
	code := stripLineComments(src)
	if n := strings.Count(code, "func roleFor("); n != 1 {
		t.Errorf("roleFor 必须恰好定义一次，发现 %d 次", n)
	}
	// 建单路径只允许一处调用点（linkAlert）
	if n := strings.Count(code, "roleFor("); n != 2 { // 1 处定义 + 1 处调用
		t.Errorf("roleFor 在全文件里应出现 2 次（定义 1 + 调用 1），发现 %d 次：\n"+
			"多于 2 次说明有第二处判据在长出来，它会与 linkAlert 里的那份漂移", n)
	}
}
