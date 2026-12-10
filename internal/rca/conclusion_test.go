package rca

import (
	"strings"
	"testing"
)

// 「只看结论行与候选根因行，不看证据行」是这块的**核心约束**。
//
// 为什么值得一个显眼的测试名：证据行里满地都是指标名
// （kube_pod_container_resource_limits / container_memory_working_set_bytes…），
// 拿它们当关键词源，几乎所有结论都会被判成资源类 —— 那等于豁免了全部复核，
// 而页面上看不出任何异常（只是「待复核」都不再出现，很容易被当成「系统更聪明了」）。
//
// 这里用一条**机制类**结论 + 一条含 resource/capacity 字样的证据行来构造：
// 结论行本身没有任何资源信号，只有证据行有。
func TestClassifyIgnoresEvidenceLines(t *testing.T) {
	text := "**结论**：redis 集群失联导致全站 5xx\n\n" +
		"1. redis cluster_state=0，连接被拒\n" +
		"   证据：kube_pod_container_resource_limits{container=\"redis\"} 与 capacity 水位对照（12:26 由 1→0）\n" +
		"   验证：查 redis 日志确认槽位\n"

	if got := classifyConclusion(text); got.Class == ConclusionResource {
		t.Fatalf("证据行里的 resource/capacity 字样不该被当成结论类型依据，判成了 %v（命中 %q）",
			got.Class, got.Hit)
	}
}

// 同一条结论，把资源信号放进**结论行**——这时才该判成资源类。
// 与上一个测试成对：证明判定确实在按行区分，而不是「有 resource 字样就豁免」。
func TestClassifyReadsConclusionAndCauseLines(t *testing.T) {
	// 信号在结论行
	if got := classifyConclusion("**结论**：入口集群 CPU 使用率过高，需要扩容\n\n1. 别的都正常\n"); got.Class != ConclusionResource {
		t.Errorf("结论行有扩容 → 应为资源类，得到 %v", got.Class)
	}
	// 信号在候选根因行（结论写得抽象）
	if got := classifyConclusion("**结论**：容量不够\n\n1. 磁盘空间不足\n"); got.Class != ConclusionResource {
		t.Errorf("候选根因行有容量信号 → 应为资源类，得到 %v", got.Class)
	}
}

// 关键词表里刻意不收的词，要为它们的**误判方向**留一条防线。
func TestClassifyBannedKeywordsDoNotLeak(t *testing.T) {
	cases := []struct {
		name string
		text string
	}{
		{"磁盘 IO 错误是硬件故障，不是容量问题",
			"**结论**：节点磁盘 IO 错误导致读写超时\n\n1. 磁盘坏道，需摘除节点\n"},
		{"OOM 可能是内存泄漏（机制类），不该豁免",
			"**结论**：内存泄漏导致容器被 OOM 杀掉\n\n1. 堆外内存持续增长未回收\n"},
		{"CPU 空闲但队列积压是机制类",
			"**结论**：CPU 空闲，队列积压源于下游超时\n\n1. 下游 P99 恶化\n"},
	}
	for _, c := range cases {
		if got := classifyConclusion(c.text); got.Class == ConclusionResource {
			t.Errorf("%s：不该判成资源类（命中 %q，文本：%s）", c.name, got.Hit, c.text)
		}
	}
}

// 自由文本 / 老数据没有行结构 → 一律 unknown，不参与豁免。
//
// 「拿证据段里的扩容二字去豁免复核」是往危险方向猜，必须挡住。
func TestClassifyUnstructuredIsUnknown(t *testing.T) {
	for _, text := range []string{
		"",
		"   \n  \n",
		"看起来像是需要扩容，但我不确定具体原因",     // 自由文本（无 **结论** / 编号行）
		"这是一次容量不足导致的事故，建议扩容和排查依赖", // 自由文本里有资源词，但没有结构
	} {
		if got := classifyConclusion(text); got.Class != ConclusionUnknown {
			t.Errorf("无行结构应判 unknown，得到 %v（命中 %q，文本：%q）", got.Class, got.Hit, text)
		}
	}
}

// 有结论行但没有资源信号 → mechanism（要复核），不是 unknown。
// 这俩的区别决定了运维该去改关键词表还是去看模型输出，不能混。
func TestClassifyStructuredWithoutResourceIsMechanism(t *testing.T) {
	text := "**结论**：网关熔断放大错误\n\n1. circuit breaker open\n"
	if got := classifyConclusion(text); got.Class != ConclusionMechanism {
		t.Errorf("有结构但无资源信号应为 mechanism，得到 %v", got.Class)
	}
}

// ConclusionVerdict.Hit 只在资源类时非空 —— 页面上「命中某某词」这句
// 让人能反驳判定，判错了才知道该改哪个词。
func TestClassifyHitOnlyOnResource(t *testing.T) {
	if got := classifyConclusion("**结论**：网关熔断放大错误\n\n1. 无\n"); got.Hit != "" {
		t.Errorf("非资源类不该有命中词，得到 %q", got.Hit)
	}
	got := classifyConclusion("**结论**：磁盘水位高需要扩容\n\n1. 无\n")
	if got.Class != ConclusionResource || got.Hit == "" {
		t.Errorf("资源类必须带回命中词（用于让判定可反驳），得到 %v/%q", got.Class, got.Hit)
	}
}

// exemptReason 的措辞要能防两种误读：
//   - 「这是系统在给结论改口径」→ 必须写明结论未被修改
//   - 「凭什么判的」→ 必须带上命中词
func TestExemptReasonIsAuditable(t *testing.T) {
	got := exemptReason(ConclusionVerdict{Class: ConclusionResource, Hit: "扩容"})
	if got == "" {
		t.Fatal("资源类必须给出豁免理由")
	}
	if !strings.Contains(got, "扩容") {
		t.Errorf("理由要带上判据（命中词），否则人无从反驳判定：%q", got)
	}
	if !strings.Contains(got, "未被修改") && !strings.Contains(got, "未修改") {
		t.Errorf("理由要写明结论本身没被动过，否则会被读成系统改了结论：%q", got)
	}
	// 非资源类不该产出理由（空串写进 review_skip_reason 会被当成「没判过」）
	for _, v := range []ConclusionVerdict{
		{Class: ConclusionMechanism},
		{Class: ConclusionUnknown},
		{},
	} {
		if r := exemptReason(v); r != "" {
			t.Errorf("类 %v 不该有豁免理由，得到 %q", v.Class, r)
		}
	}
}

// 证据字符串里带换行时，续行不能被当成候选根因 —— 这是实测出来的真漏洞。
//
// 渲染格式里证据是缩进的（`   证据：…`），但模型给的 evidence 内容可能本身就是
// 多行文本，渲染出来就是：
//
//	证据：集群容量水位对照如下
//	1. capacity 已达 100%，建议扩容
//
// 第二行会被 reCandidateLine（`^\d+[.、]`）当成一条候选根因。对摘要来说是多出
// 一段不该有的文字；对 classifyConclusion 来说是**拿证据内容匹配关键词** ——
// 证据里满地是 capacity / resource / 指标名，足以把一条机制类结论误豁免。
//
// 结论行本身是机制类（redis 失联），只有证据的续行有资源信号。
func TestClassifyIgnoresEvidenceContinuationLines(t *testing.T) {
	text := "**结论**：redis 集群失联导致全站 5xx\n\n" +
		"1. redis cluster_state=0，连接被拒\n" +
		"   证据：集群容量水位对照如下\n" +
		"   1. capacity 已达 100%，建议扩容\n" +
		"   验证：查 redis 日志\n"

	if got := classifyConclusion(text); got.Class == ConclusionResource {
		t.Fatalf("证据块的续行不该被当成候选根因（命中 %q）—— "+
			"否则拿证据内容去匹配关键词，机制类会被误豁免", got.Hit)
	}
	// 摘要同理：证据续行不该进 root_cause
	brief := condenseAnalysis(text, rootCauseChars)
	if strings.Contains(brief, "capacity") {
		t.Errorf("摘要不该收进证据续行：%q", brief)
	}
}

// 顶格的「证据：」行（老数据 / 手写内容）仍要按前缀剔掉。
// 与缩进规则互补：两条剔行判据都要在。
func TestSplitConclusionDropsTopLevelEvidence(t *testing.T) {
	text := "**结论**：网关熔断\n\n1. circuit open\n\n证据：capacity 100%\n验证：看日志\n"
	parts := splitConclusion(text)
	if len(parts.Causes) != 1 || strings.Contains(strings.Join(parts.Causes, ""), "capacity") {
		t.Errorf("顶格证据/验证行应被剔掉，得到 %#v", parts)
	}
	if got := classifyConclusion(text); got.Class == ConclusionResource {
		t.Errorf("顶格证据行不该进关键词源（命中 %q）", got.Hit)
	}
}

// 证据行**被编了号**时也要剔掉。
//
// 这是按前缀剔行的漏洞：`1. 证据：capacity 100%` 的第一个字符是 `1`，
// reCandidateLine（`^\d+[.、]`）先匹配上、把「证据：…」整段当成了候选根因，
// 于是 capacity 混进关键词源 —— 机制类结论被误豁免，正是最危险的那个方向。
// 老数据和手抄结论里这种编号写法很常见（人喜欢把每条都编号）。
func TestSplitConclusionDropsNumberedEvidenceLines(t *testing.T) {
	text := "**结论**：网关熔断放大错误\n\n1. circuit breaker open\n2. 证据：capacity 已达 100%\n"
	if got := classifyConclusion(text); got.Class == ConclusionResource {
		t.Fatalf("被编号的证据行不该进关键词源（命中 %q）", got.Hit)
	}
	parts := splitConclusion(text)
	if len(parts.Causes) != 1 {
		t.Errorf("只该剩一条候选根因（编号的证据行要剔掉），得到 %#v", parts.Causes)
	}
}

// condenseAnalysis 与 classifyConclusion 必须共用同一套行判据：
// 摘要里能出现的内容，判定也看得到；摘要里被当证据剔掉的行，判定不能拿它去匹配。
//
// 这条防的是「一份判据两处实现」——若两边各写一份「哪一行算结论」，
// 迟早出现摘要对、豁免理由错，而页面上看不出来。
func TestCondenseAndClassifyShareLineRule(t *testing.T) {
	// 证据行里的关键词，两个函数都不该把它当结论
	text := "**结论**：网关熔断放大错误\n\n" +
		"1. circuit breaker open\n" +
		"   证据：capacity 已达 100%（扩容无助于此）\n"

	brief := condenseAnalysis(text, rootCauseChars)
	if strings.Contains(brief, "capacity") {
		t.Errorf("摘要不该把证据行收进来：%q", brief)
	}
	if got := classifyConclusion(text); got.Class == ConclusionResource {
		t.Errorf("判定同样不该看证据行，却判成了资源类（命中 %q）", got.Hit)
	}
}
