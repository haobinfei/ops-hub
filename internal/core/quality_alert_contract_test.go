package core

// 数据质量阈值告警的源码级断言（US-205）。
//
// 为什么需要这一层：本项目已经栽过两次同一类的坑 ——
// 纯函数写了、单测钉得很牢，但 handler 里**根本没接上**
// （见 subscription_contract_test.go 与 ticket/claimreq_contract_test.go
// 的头注释）。#9 的接线点比 #14 更多、更分散：
//
//	判定 → 量值 → 状态读写 → 通知 → 页面结论
//
// 其中任何一环断掉，症状都是"阈值告警从来没响过"，而**所有单测都是绿的**。
// 本项目还没有真连库/真起 http 的测试（#19 待做），所以到这里为止：
// 断言"关键调用确实出现了"。这些断言很笨，但它们挡住的正是
// "看起来做完了、其实没通电"这一类最难发现的问题。

import (
	"os"
	"strings"
	"testing"
)

// readCoreFile 读 internal/core 下的源文件。
//
// 单测的工作目录就是这个包目录（与 subscription_contract_test.go 同口径），
// 所以直接用相对文件名即可 —— 不用 ../../ 往上爬。
func readCoreFile(t *testing.T, name string) string {
	t.Helper()
	raw, err := os.ReadFile(name)
	if err != nil {
		t.Fatalf("读 %s 失败: %v", name, err)
	}
	return string(raw)
}

// funcBody 取出一个顶层函数的函数体（到下一个 "\nfunc " 为止），并剥掉行注释。
//
// 剥注释是必须的：被断言的代码附近正写着"必须调用 X"这类注释，
// 拿注释判会假阳性 —— 把"写清楚为什么"的人罚一遍。
//
// 目标函数是文件里**最后一个顶层声明**时，"下一个顶层声明"不存在，
// 此时以文件末尾为界。这不是放宽而是把边界说准：最后一个函数本来就没有
// 下界可切，之前直接 Fatal 会让"想在文件末尾加函数来断言"变成必须
// 把函数往中间插 —— 一个与断言目的无关的排版约束。
// 把 `\ntype ` / `\nvar ` 也当作边界（不只看 `\nfunc `），
// 否则末尾的 var/type 声明会被算进上一个函数的函数体里，断言可能命中
// 它们而假阳性。
func funcBody(t *testing.T, src, signature string) string {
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

// TestSweepIsActuallyStarted 断言扫描循环真的挂在 Server.Start 上。
//
// 没有这条：startQualityAlertSweep 写好了但没人调用 ——
// 编译通过、单测全绿、配置接口能用、页面显示一切正常，
// 而**通知永远不会发**。这是最彻底的"静默失效"。
func TestSweepIsActuallyStarted(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "server.go"), "func (s *Server) Start(")
	if !strings.Contains(body, "s.startQualityAlertSweep(ctx)") {
		t.Error("Server.Start 里必须调用 s.startQualityAlertSweep(ctx)：\n" +
			"少了它，判定逻辑再对也不会有人去跑，阈值告警等于不存在")
	}
}

// TestSweepUsesTheSameJudgement 断言扫描走的是 Classify + Decide，
// 而不是在 sweep 里另写一套 if。
//
// 这是本文件里最重要的一条。sweep 里手写
// `if value > p.Threshold { ... }` 看起来更直接，但那样就有两份判据
// （纯函数那份、sweep 这份），而它们迟早会在某个边界上不一致
// （> 与 >=、比值口径、样本门要不要算）。
// 结果就是"页面说超了、通知没发"或者反过来 —— 且两边代码单看都是对的。
func TestSweepUsesTheSameJudgement(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "quality_alert_sweep.go"), "func (s *Server) sweepQualityAlerts(")
	for _, need := range []string{"Classify(p,", "Decide(p, v, prev,"} {
		if !strings.Contains(body, need) {
			t.Errorf("sweepQualityAlerts 必须调用 %s —— 判定只能有一份实现", need)
		}
	}
	// 反向：不允许在这个文件里出现裸的阈值比较。
	for _, banned := range []string{"value > p.Threshold", "value >= p.Threshold", "value < p.Threshold"} {
		if strings.Contains(body, banned) {
			t.Errorf("sweep 里出现了裸的阈值比较 %q：判定必须全部走 Classify，\n"+
				"否则就有了第二份判据，而它迟早会和纯函数那份不一致", banned)
		}
	}
}

// TestSweepMeasuresViaSharedMetrics 断言量值走的是共享的度量口径。
//
// 如果 sweep 自己写一副 SQL 去数"cluster 为空的占比"，那么
// 页面上的 missing_dim_rate 与触发告警的值就是两个数 ——
// 某天有人改了聚合口径（分母从"触发事件"改成"全部事件"），
// 就会出现"页面 25%、阈值 20%、但不告警"这种最难查的不一致。
func TestSweepMeasuresViaSharedMetrics(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "quality_alert_sweep.go"), "func (s *Server) qualityMeasure(")
	if !strings.Contains(body, "s.computeAlertMetrics(") {
		t.Error("qualityMeasure 必须调用 s.computeAlertMetrics —— 显示口径与触发口径要同一个数")
	}
	if strings.Contains(body, "SELECT ") {
		t.Error("qualityMeasure 里不该有裸 SQL：量值只能来自共享的度量函数")
	}
}

// TestSweepPersistsStateBeforeNotifying 断言"先发后落库"的顺序。
//
// 反过来（先落库再发）一旦发送失败，这一轮就永远丢了：
// 状态已经推进成"通知过了"，冷却期会把它挡住，再也不会补发。
// 这个 bug 在生产上的表现是"偶尔漏一条告警" —— 没有日志痕迹，查不出来。
func TestSweepPersistsStateAfterNotify(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "quality_alert_sweep.go"), "func (s *Server) sweepQualityAlerts(")
	notifyAt := strings.Index(body, "s.notifyQuality(")
	saveAt := strings.Index(body, "s.saveQualityState(")
	if notifyAt < 0 || saveAt < 0 {
		t.Fatalf("找不到 notifyQuality(%d) / saveQualityState(%d)", notifyAt, saveAt)
	}
	if notifyAt > saveAt {
		t.Error("必须先发通知、成功后才落库状态：反过来一旦发送失败这轮就永远丢了\n" +
			"（状态已推进到'通知过了'，冷却期会挡住补发）")
	}
}

// TestStateStaysWhenUndecided 断言"未判定时不动状态"这个分支真的存在且**没被写成 ok**。
//
// 把未判定当成 ok 处理的话，样本一少就会发一条假的"已恢复"，
// 下一轮样本回来又报红 —— 值班在同一天收到两种相反的通知。
func TestSweepKeepsStateWhenUndecided(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "quality_alert_sweep.go"), "func (s *Server) sweepQualityAlerts(")
	if !strings.Contains(body, "case QualityActionNone:") {
		t.Fatal("sweep 必须显式处理 QualityActionNone（未判定/无动作），不能只在 notify/recover 上分支")
	}
	// QualityActionNone 分支里不能无条件把状态写成 ok。
	seg := body[strings.Index(body, "case QualityActionNone:"):]
	if next := strings.Index(seg, "case QualityActionRecover:"); next > 0 {
		seg = seg[:next]
	}
	if strings.Contains(seg, "next = QualityStateRow{State: QualityOK") {
		t.Error("QualityActionNone 分支里不能把状态直接置为 ok —— 样本不足时那是拿『不知道』当『好了』，\n" +
			"会发出一条假的恢复通知")
	}
}

// TestQualityConfigDoesNotTouchState 断言配置写入接口**不碰状态表**。
//
// 改阈值时顺手重置状态，会让一条正在告警的问题静默消失
// （状态被清成 ok，而它其实还在超阈值）。这是本功能里最容易被
// "好心"加进去的一行代码 —— 加的人会想"配置变了，状态当然要重算"。
func TestQualityConfigDoesNotTouchState(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "quality_alert_api.go"), "func (s *Server) handlePutQualityPolicies(")
	if strings.Contains(body, "core_quality_alert_state") {
		t.Error("配置接口绝不能碰 core_quality_alert_state：把正在告警的状态清成 ok，\n" +
			"会让一个仍然超阈值的问题在页面上静默消失")
	}
	if !strings.Contains(body, "core_quality_alert_policy") {
		t.Error("配置接口应该写 core_quality_alert_policy")
	}
}

// TestMetricsResponseCarriesQualityVerdict 断言度量接口把派生结论下发了。
//
// 没有它，前端就只能自己拿 value 与 threshold 比 —— 于是又有两份判据。
// 而且前端的阈值是自己写死的（原来是 0.2），配置改成 40% 后
// 页面依然标红，通知却不再发 —— 页面与通知互相矛盾。
func TestMetricsResponseCarriesQualityVerdict(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "alert_metrics.go"), "func (s *Server) handleAlertMetrics(")
	if !strings.Contains(body, "Quality:") {
		t.Error("度量接口必须下发 Quality 派生结论（PRD 02 §0 #11：后端算结论、前端只显示）")
	}
	if !strings.Contains(body, "s.qualityStatusOrEmpty(r)") {
		t.Error("Quality 必须来自 s.qualityStatusOrEmpty(r)，不能在这里现编")
	}
	// 反向：不允许把 Quality 挂到缓存的 AlertMetrics 上。
	if !strings.Contains(readCoreFile(t, "alert_metrics.go"), "type alertMetricsResponse struct") {
		t.Error("需要用 alertMetricsResponse 包一层：把随状态表变化的字段挂进被缓存的 AlertMetrics，\n" +
			"会出现缓存与事实不一致（最多 2 分钟）")
	}
}

// TestQualityVerdictIsComputedInOnePlace 断言页面结论只由 qualityStatus 产出。
//
// 再加一层保险：sweep 与页面必须走**同一个** Classify。
// 若某天有人为了"性能"在页面路径上另写一个简化判断，
// 这个测试会拦住他 —— 而那一刻他会读到上面这段注释。
func TestQualityVerdictIsComputedInOnePlace(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "quality_alert_sweep.go"), "func (s *Server) qualityStatus(")
	if !strings.Contains(body, "Classify(p, value, events)") {
		t.Error("qualityStatus 必须调用同一个 Classify —— 页面与通知的判据只能有一份")
	}
	if !strings.Contains(body, "qualityValueFromMetrics(") {
		t.Error("qualityStatus 必须用 qualityValueFromMetrics 取值（与 sweep 同口径）")
	}
	// 反向：不允许在页面路径上也出现裸的阈值比较。
	//
	// 这一条是 bug 注入补上的：光断言"Classify 被调用了"不够 ——
	// 把结论**覆盖掉**（先调 Classify，紧接着
	// `v.Breaching = value > 0.2`）这个测试依然全绿，
	// 而那正是这个功能最初的病灶（前端硬编码 0.2）在服务端的翻版。
	for _, banned := range []string{"value > 0.2", "value > p.Threshold", "value >= p.Threshold"} {
		if strings.Contains(body, banned) {
			t.Errorf("qualityStatus 里出现了裸的阈值比较 %q：结论只能由 Classify 给出，\n"+
				"否则阈值改了页面不会跟着变 —— 与通知互相矛盾", banned)
		}
	}
}
