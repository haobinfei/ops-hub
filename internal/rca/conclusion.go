package rca

// 已采纳结论的类型判定 —— US-404 的「性能/资源类结论」豁免复核（实施计划 #10）。
//
// ── 为什么要分类型 ────────────────────────────────────────────────
//
// 锚点升级 = 根因类别本身变了（例如从 service 上移到 node）。对已采纳的结论，
// 系统的默认动作是标「结论待复核」，绝不自动覆盖（US-404）。但结论对
// 「根因类别变了」的敏感度不一样：
//
//	资源/容量类（「CPU 打满要扩容」「PG 磁盘水位高」）
//	    处置动作是加资源 / 调配额 / 调阈值，对着**容量基线**做。不管根因类别
//	    是 service 还是 node，容量不够就得加 —— 复核的边际价值低。而且一律标
//	    会稀释这个信号：值班人连看两次「待复核」发现都是资源类，第三次就不看了，
//	    机制类那次也跟着被无视。
//
//	机制类（「redis 集群失联导致级联抖动」「网关熔断放大错误」）
//	    说的是「谁导致谁」。根因类别一变，这条因果链大概率不再成立 —— 必须复核。
//
// 这是**产品口径的取舍**，不是自然规律：它只影响「标不标待复核」，不影响结论
// 本身 —— 结论永远不自动被覆盖，只是不再弹「待复核」这个请求。豁免一定留痕
// （rca_finding.review_skip_reason），静默跳过等于让人分不清「系统判过」与
// 「系统漏了」。
//
// ── 判定依据为什么是结论文本 ──────────────────────────────────────
//
// 手上只有模型给的分析文本，没有结构化的「结论类型」字段（也不该要求模型先分类
// 再分析 —— 那是把我们的展示口径塞进它的推理里）。所以按结论文本里的关键词判。
//
// 关键约束：**只看结论行与候选根因行，不看证据行**。证据行里满地都是指标名
// （kube_pod_container_resource_limits、container_memory_working_set_bytes…），
// 拿它们当关键词源会把几乎所有结论都判成资源类 —— 那等于豁免了全部复核。
// 行提取复用 splitConclusion（与 condenseAnalysis 同一条判据，不另写一份解析）。
//
// ── 判错的方向性（决定了关键词表怎么收）──────────────────────────
//
//	机制类误判成资源类 → 该复核的没标 → 值班人拿着可能过时的结论继续处置（危险）
//	资源类漏判成机制/未知 → 多标一次待复核 → 多看一眼（安全）
//
// 所以：关键词只收**强信号**（明确指向「资源/容量不够」），且识别不出渲染格式
// 时一律返 unknown（老数据、自由文本不参与豁免）。

import "strings"

// ConclusionClass 一条已采纳结论的类型。
type ConclusionClass string

const (
	// ConclusionResource 资源 / 容量类：处置动作是加资源或调阈值。
	ConclusionResource ConclusionClass = "resource"
	// ConclusionMechanism 机制类：结论在说「谁导致谁」，强依赖根因类别。
	ConclusionMechanism ConclusionClass = "mechanism"
	// ConclusionUnknown 判不出来（老数据、自由文本，或模型没给结论）。
	//
	// 处置与 mechanism 一致（照旧标待复核）——「不知道就按需要人看的办」。
	// 单独一个值而不是并进 mechanism，是为了让日志与测试能区分「确实判成
	// 机制类」和「压根没判出来」：这个区别决定了该去改关键词表还是去看模型输出。
	ConclusionUnknown ConclusionClass = "unknown"
)

// resourceKeywords 资源 / 容量类的强信号（统一在小写文本上匹配，中文不受影响）。
//
// 刻意**不收**的词（都是往危险方向误判的）：
//
//	"limit"     —— kube_pod_container_resource_limits 这类指标名里到处是它
//	单词 "disk" —— 「磁盘 IO 错误」「磁盘损坏」是硬件故障，不是容量问题；
//	              只收「磁盘空间」「磁盘水位」这类短语
//	"oom"       —— OOM 既可能是容量不足（该豁免），也可能是内存泄漏（机制类，
//	              不该豁免）。方向不对称，宁可漏判
//	裸 "cpu"    —— 「CPU 空闲但队列积压」是机制类。只收带对象的说法
var resourceKeywords = []string{
	// 动作导向：处置就是「加资源 / 调配额」
	"扩容", "扩副本", "扩盘", "升配", "增加副本",
	// 容量 / 水位 / 配额 / 副本
	"容量不足", "容量不够", "容量耗尽", "容量打满",
	"水位", "磁盘空间", "磁盘满", "配额不足", "配额用尽",
	"副本不足", "副本数不足",
	// 资源 / 内存 / CPU（带对象，避免裸词误判）
	"资源不足", "资源耗尽", "内存不足", "内存打满", "内存耗尽",
	"cpu 打满", "cpu 饱和", "cpu 使用率过高", "cpu 资源不足",
	// 连接 / 队列 / 线程：容量耗尽类。
	//
	// 只收「满了 / 达上限 / 耗尽」这类**容量**说法，不收「积压 / 堆积」——
	// 队列积压的成因通常是下游处理不过来（「CPU 空闲但队列积压，下游 P99 恶化」），
	// 那是机制类，豁免它就正好豁免了最该复核的那一类。判错方向不对称，宁可漏。
	"连接数满", "连接数达上限", "连接池耗尽", "句柄耗尽",
	"线程池满", "线程池打满", "队列已满", "队列容量不足",
	// 带宽 / 限流
	//
	// 「被限流 / 触发限流」不收：时代指向网关侧的行为（机制）。而容器 CPU
	// 被限流（cfs throttled）是明确的资源类信号，所以只留英文 throttl。
	"带宽不足", "带宽打满",
	// 英文（已统一转小写后匹配）
	"increase replicas", "scale up", "capacity", "quota",
	"disk pressure", "diskpressure", "throttl",
}

// ConclusionVerdict 结论文本的分类结果。
type ConclusionVerdict struct {
	Class ConclusionClass
	// Hit 命中的关键词（仅 resource 时非空）。
	//
	// 带上它是因为豁免理由要能被人反驳：页面上写「命中『扩容』所以判为资源类」，
	// 判错了值班人一眼就能看出判据是什么；只写「系统判定无需复核」的话，
	// 人只能猜系统怎么想的，也无从改进关键词表。
	Hit string
}

// classifyConclusion 判定一条分析文本属于哪一类结论。
//
// 输入就是 rca_finding.analysis（渲染后的文本，也可能是自由文本 / 老数据）。
// 判定只用「结论行 + 候选根因行」，证据与验证行已被 splitConclusion 剔掉。
func classifyConclusion(analysis string) ConclusionVerdict {
	parts := splitConclusion(analysis)
	if !parts.Structured {
		// 自由文本 / 老数据：没有行结构，无从区分结论与证据。
		// 不参与豁免 —— 拿证据段里的「扩容」二字去豁免复核，是在往危险方向猜。
		return ConclusionVerdict{Class: ConclusionUnknown}
	}
	// 结论行 + 候选根因行拼起来判：模型可能把类型信息放在结论里（「这是容量问题」），
	// 也可能放在某条候选根因里（结论写得抽象）。两处都看。
	var sb strings.Builder
	sb.WriteString(parts.Conclusion)
	sb.WriteString("\n")
	sb.WriteString(strings.Join(parts.Causes, "\n"))
	text := strings.ToLower(sb.String())

	for _, kw := range resourceKeywords {
		if strings.Contains(text, kw) {
			return ConclusionVerdict{Class: ConclusionResource, Hit: kw}
		}
	}
	// 有结论、且没有资源类信号 → 按机制类（要复核）。
	return ConclusionVerdict{Class: ConclusionMechanism}
}

// exemptReason 判定「无需复核」的中文理由（写进 review_skip_reason + 时间线）。
//
// 只在 Class == resource 时有意义；其它情况返回空串，调用方不应使用
// —— 空串写入列里会被当成「没做过这个判断」。
//
// 措辞里必须带上判据（命中词）与「结论未被覆盖」两点：
//   - 前者让人能反驳判定；
//   - 后者防止值班人读成「系统把结论改了」。
func exemptReason(v ConclusionVerdict) string {
	if v.Class != ConclusionResource {
		return ""
	}
	hit := ""
	if v.Hit != "" {
		hit = "（命中『" + v.Hit + "』）"
	}
	return "已采纳结论属资源/容量类" + hit +
		"，处置动作对着容量基线，不随根因类别变化 —— 不标待复核（结论本身未被修改）"
}
