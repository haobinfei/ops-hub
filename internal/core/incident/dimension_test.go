package incident

// 合并维度回退链的对外接口测试（US-603 的只读展示面）。
//
// 这一组断言三件事，都是"静默失效"的高发处：
//
//	DimensionChain 返回副本        → 否则调用方改了它，合并算法的链条被就地改写
//	DimensionNotes 的 key 集合 == levels → 否则说明会多一条/少一条，两边都不报错
//	WeakestDimension 真的在链里    → 否则页面标注的"弱兜底"指向一个不存在的维度

import (
	"os"
	"strings"
	"testing"
)

// readEngineFile 读 engine.go 源码。
//
// 用途只限于源码级断言（"这个字面量不该出现"/"这个判据恰好两处"）——
// 本项目没有真连库测试，合并判定路径无法用行为断言覆盖到全部分支，
// 这类结构断言是防止"常量与判定脱钩"的唯一手段。
func readEngineFile(t *testing.T) string {
	t.Helper()
	b, err := os.ReadFile("engine.go")
	if err != nil {
		t.Fatalf("读 engine.go 失败：%v", err)
	}
	// 剥掉行注释：注释里必然引用这些字面量（交代历史与原因）。
	var out []string
	for _, line := range strings.Split(string(b), "\n") {
		if i := strings.Index(line, "//"); i >= 0 {
			line = line[:i]
		}
		out = append(out, line)
	}
	return strings.Join(out, "\n")
}

// TestDimensionChainIsACopy 断言返回的是副本。
//
// 不返回副本的后果：调用方（接口层/测试）顺手 sort 或 append 一下，
// 改的是**合并算法正在用的那个 slice**，而后台没有任何日志 ——
// 表现是"某天开始合并结果变了"，而改的人根本没碰过合并代码。
func TestDimensionChainIsACopy(t *testing.T) {
	got := DimensionChain()
	if len(got) == 0 {
		t.Fatal("DimensionChain 不应为空")
	}
	got[0] = "被改了"
	if DimensionChain()[0] == "被改了" {
		t.Error("DimensionChain 必须返回副本：调用方改它不该影响合并算法用的 levels")
	}
}

// TestDimensionChainOrderIsStable 钉住链条顺序。
//
// 顺序是合并语义的一部分（从强到弱），改动它会改变"哪条告警并进哪个实例"。
// 这条测试的作用不是防止合理变更，而是让任何顺序改动**必须显式改动这里** ——
// 顺序被无意调换（比如把 cluster 移到后面）时，表现是跨集群告警开始互相合并，
// 而这种错误在既有回放测试里未必暴露（回放用例可能都带 cluster）。
func TestDimensionChainOrderIsStable(t *testing.T) {
	want := []string{"cluster", "node", "service", "namespace"}
	got := DimensionChain()
	if len(got) != len(want) {
		t.Fatalf("链条长度变了：want %v, got %v —— 改链条必须同时改这条测试与 PRD 02 §2.2", want, got)
	}
	for i := range want {
		if got[i] != want[i] {
			t.Fatalf("链条顺序变了：want %v, got %v —— 顺序是合并语义的一部分，见 PRD 02 §2.2", want, got)
		}
	}
}

// TestDimensionNotesCoversChainExactly 断言说明的 key 集合与链条一致。
//
// 漂移的两种表现都不报错：
//
//	说明多一条  → 页面上永远不会显示（白写）
//	说明少一条  → 页面上那一级的说明是空串，看起来像"这一级没什么好说的"
func TestDimensionNotesCoversChainExactly(t *testing.T) {
	chain := DimensionChain()
	notes := DimensionNotes()
	if len(notes) != len(chain) {
		t.Errorf("说明数量应与链条一致：链条 %d 级，说明 %d 条\n"+
			"（多出来的是永远不会显示的，少了的是页面上会空着的）", len(chain), len(notes))
	}
	for _, lv := range chain {
		if DimensionNote(lv) == "" {
			t.Errorf("维度 %q 在链条里但没有说明 —— 页面上那一级会显示成空白", lv)
		}
		if _, ok := notes[lv]; !ok {
			t.Errorf("DimensionNotes 缺少链条里的 %q", lv)
		}
	}
	// 未知维度返回空串（而不是硬编造一句话）。
	if DimensionNote("不存在") != "" {
		t.Error("未知维度应返回空串，让调用方能判断「这一级没有说明」")
	}
}

// TestWeakestDimensionIsInChain 断言弱兜底级别确实在链条里。
//
// 不在链条里的话，页面会把"弱兜底"标记挂在一个根本不参与合并的维度上，
// 而真正的弱兜底级别（决定哪些实例标低置信）在页面上毫无标记。
func TestWeakestDimensionIsInChain(t *testing.T) {
	weak := WeakestDimension()
	found := false
	for _, lv := range DimensionChain() {
		if lv == weak {
			found = true
			break
		}
	}
	if !found {
		t.Errorf("WeakestDimension()=%q 不在回退链里 —— 页面的「弱兜底」标注会挂错地方", weak)
	}
	// 弱兜底必须是链条的**最后一级**：它之所以叫"弱兜底"，
	// 是因为前面的级别都没命中才轮到它。
	chain := DimensionChain()
	if chain[len(chain)-1] != weak {
		t.Errorf("弱兜底应是链条的最后一级，链条是 %v，得到 %q", chain, weak)
	}
}

// TestLowConfidenceUsesWeakestDimension 断言「低置信」判定用的是同一个常量。
//
// 判定处若写死字面量 "namespace"，WeakestDimension() 就只是个装饰 ——
// 页面显示的"弱兜底"与实际标低置信的级别可以不是同一个，而两边看起来都对。
//
// 判据只在 engine.go 里出现两处（单候选 / 多候选），且都写成
// `level == weakestLevel`。这里断言：engine.go 里**不存在**写死的
// `== "namespace"` 比较 —— 那种写法会让常量与判定脱钩。
func TestLowConfidenceUsesWeakestDimension(t *testing.T) {
	src := readEngineFile(t)
	if strings.Contains(src, `== "namespace"`) {
		t.Error("低置信判定不应写死 \"namespace\" 字面量：\n" +
			"WeakestDimension() 与页面标注都取自 weakestLevel 常量，" +
			"判定处写死字面量后两者可以不一致，而页面显示与判定看起来都对")
	}
	if n := strings.Count(src, "== weakestLevel"); n != 2 {
		t.Errorf("低置信判定应恰好有 2 处（单候选 / 多候选各一处），发现 %d 处：\n"+
			"少一处意味着某种路径下实例不会被标低置信，而弱兜底合并恰恰是最该提醒人的", n)
	}
}
