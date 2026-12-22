package core

// 事件型窗口（PRD 02 · US-503）的**接线**断言。
//
// 这一条链有四段，任何一段断掉都**不报错**，只是行为悄悄退回改造前
// （点事件按 2 小时聚合，"上午抖动 + 下午真故障"混成一个实例）：
//
//	alertkind.IsEventRule 判定 → ticket.Ingest 没填 Event → 引擎永远认为不是事件型
//	ticket.IncidentAlert 有 Event → wire 适配器没透传      → 同上，且看起来到处都"有"
//	incident.ResolveAlert 有 Event → Resolve 没塞进 Alert   → 引擎收到零值
//	incident.Alert 有 Event → windowFor 没按它选窗          → 字段是个摆设
//
// 本项目没有真连库测试（#19 待做），所以只能断言"这一行确实在"。
// 断言看着笨，挡住的正是本项目最常见的失效方式：写完了但没通电。

import (
	"strconv"
	"strings"
	"testing"

	"github.com/haobinfei/ops-hub/internal/core/alertkind"
)

// TestIngestFillsEventFlag 断言分诊路径把"是不是事件型"填进了归属请求。
//
// 没有这条：alertkind.IsEventRule 写好了、测试钉得很牢，而 Ingest 从不调用它 ——
// 于是每个告警的 Event 都是 false，事件窗永远不生效。
func TestIngestFillsEventFlag(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "ticket/ingest.go"), "func (s *Store) Ingest(")
	if !strings.Contains(body, "Event: dec.event") {
		t.Error("Ingest 必须把分诊结论里的 Event 填进 IncidentAlert.Event")
	}
	route := funcBody(t, readCoreFile(t, "ticket/ingest.go"), "func (s *Store) route(")
	if !strings.Contains(route, "alertkind.IsEventRule(") && !strings.Contains(route, "meta.IsEvent()") {
		t.Error("route 必须按规则 signal / alertkind.IsEventRule 算出事件型")
	}
}

// TestWireAdapterPassesEventThrough 断言 core 层的适配器透传了 Event。
//
// 适配器是本项目最典型的"静默丢字段"位置：它是两个结构体之间的逐字段抄写，
// 漏抄一个字段编译照样通过，只在运行期表现为"这个功能没生效"。
// #2 的父子关系、#11 的指纹都在这里过一手。
func TestWireAdapterPassesEventThrough(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "incident_wire.go"), "func (a incidentAdapter) Resolve(")
	if !strings.Contains(body, "Event: in.Event") && !strings.Contains(body, "Event:        in.Event") {
		t.Error("incidentAdapter.Resolve 必须把 ticket 的 Event 透传进 incident.ResolveAlert：\n" +
			"漏这一行编译通过、测试全绿，而事件窗永远拿不到标记")
	}
}

// TestStoreResolveKeepsEvent 断言仓储层把 Event 塞进了引擎要的 Alert。
//
// ticket → incident.ResolveAlert → incident.Alert 是两层结构体转换，
// 漏任何一层都是同一个症状（Event 恒为 false），但排查时得逐层看。
func TestStoreResolveKeepsEvent(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "incident/store.go"), "func (s *Store) Resolve(")
	if !strings.Contains(body, "Event: in.Event") && !strings.Contains(body, "Event:    in.Event") {
		t.Error("incident.Store.Resolve 必须把 ResolveAlert.Event 塞进 Alert：\n" +
			"少了它，引擎收到的永远是零值 —— 字段从 ticket 一路传到这里就断了")
	}
}

// TestEnginePicksWindowByEventFlag 断言引擎真的按 Event 选窗，而不是恒定一个窗。
//
// 没有这条：Alert.Event 加好了、一路透传到引擎，而 windowFor 里写的是
// `return e.window()`（改字段时漏改判据）—— 事件窗那块代码永远不执行，
// 而且所有"窗口"相关测试都还是绿的（它们断言的是最终动作）。
func TestEnginePicksWindowByEventFlag(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "incident/engine.go"), "func (e *Engine) linkable(")
	if !strings.Contains(body, "e.windowFor(in)") {
		t.Error("linkable 的时间窗必须走 e.windowFor(in)：\n" +
			"直接调 e.window() 的话，Alert.Event 传得再对也没人看，事件窗永不生效")
	}
	sel := funcBody(t, readCoreFile(t, "incident/engine.go"), "func (e *Engine) windowFor(")
	if !strings.Contains(sel, "in.Event") {
		t.Error("windowFor 必须按 in.Event 分支：\n" +
			"不分的话事件窗与状态窗就是一回事，US-503 没有落点")
	}
	if !strings.Contains(sel, "e.eventWindow()") || !strings.Contains(sel, "e.window()") {
		t.Error("windowFor 的两个分支必须分别返回 eventWindow() 与 window()：\n" +
			"只返回其中一个，另一类告警的窗口就被悄悄改了（这是更隐蔽的一种错）")
	}
}

// TestServerInjectsEventWindow 断言产线把 alertkind.EventWindow 注进了引擎。
//
// 没有这条：引擎用的是 DefaultEventWindow 那个回退值。当前两者数值相同，
// 所以**测不出任何差异** —— 但 faulttree 那边一改（改窗口是有据可查的常规操作），
// 合并侧就与分档侧用上了两个不同的窗口，而两处代码单看都对。
// 这正是"一份判据两处实现"的另一种形态：数值相同不是同源。
func TestServerInjectsEventWindow(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "server.go"), "func New(")
	if !strings.Contains(body, "WithEventWindow(alertkind.EventWindow)") {
		t.Error("组合根必须把 alertkind.EventWindow 注入 incident（WithEventWindow）：\n" +
			"不注入的话合并侧用自己的回退值 —— 数值当前巧合相同，改了 faulttree 那侧就静默分叉，\n" +
			"而窗口对不上正是 US-503 与 US-501 都明确要避免的事")
	}
}

// TestEventWindowIsNotRedefinedInIncident 断言 incident 包**没有**再造一份
// "事件型规则名"判据，也没有另写一个 20 分钟的业务窗口。
//
// incident 包对 faulttree 零依赖是既有设计（可脱离故障树单独测、可回放），
// 所以窗口只能以数据注入。若有人图省事在 incident 里再写一份
// `strings.Contains(rule, "重启")`，就会立刻产生第二套判据：
// faulttree 改了关键词、这里没改，于是"分档认它是重启、聚合却不认"。
func TestEventWindowIsNotRedefinedInIncident(t *testing.T) {
	src := readCoreFile(t, "incident/engine.go")
	for _, bad := range []string{"重启", "CrashLoop", "探针失败"} {
		if strings.Contains(src, bad) {
			// 注释里提这些词是为了说明，剥掉注释后不该再出现。
			if strings.Contains(stripLineComments(src), bad) {
				t.Errorf("incident/engine.go 里出现了规则名关键词 %q（非注释）：\n"+
					"\"哪些规则算事件型\"只能有一处实现（alertkind.IsEventRule）；"+
					"在这里再判一次必然与它漂移", bad)
			}
		}
	}
	// 回退常量必须叫 Default* 并且注释写明"产线会注入"，
	// 防止它被当成权威值直接改（那样两边就真的分叉了）。
	if !strings.Contains(src, "const DefaultEventWindow") {
		t.Error("回退常量必须叫 DefaultEventWindow：名字里的 Default 是提醒" +
			"\"它只在未注入时生效，权威值在 faulttree\"")
	}
}

// TestPolicyPageDoesNotHardcodeWindow 断言策略页**不写死窗口**（既不用兜底数字，
// 也不自己把秒数换算成分钟）。
//
// 后端已改成由 alertkind.EventWindow 派生（现在是 20 分钟）并直接下发中文说法
// （`restart_window_text`），而页面原来写着 `restartWinSec = ref(300)` +
// `d.restart_window_seconds || 300`，渲染时再 `restartWinSec / 60`。
// 这在接口正常时看不出问题，一旦字段缺失或加载失败，页面会显示"5 分钟内"
// 而实际按 20 分钟判 —— 运维照着这个数调规则，越调越偏。
//
// 这是"文案不许替代码撒谎"的直接落点：拿不到就明说拿不到（空串 → 显示
// "事件窗"），不许填一个看起来很合理、但与真实判定不符的数字。
func TestPolicyPageDoesNotHardcodeWindow(t *testing.T) {
	src := readWebFile(t, "../../web/src/views/Alert.vue")
	// 必须先剥掉整行注释再判：这段代码的注释里**本来就要提**旧变量名
	// （交代"原来是 ref(300) + 自己除 60，现已改掉"）。不剥的话，
	// 一句说明历史的正常注释会让测试变红 —— 那是**断言自己的假红**，
	// 会逼着后人删掉有价值的注释来让它变绿。2026-12-10 注入时撞到过。
	code := stripLineComments(src)
	for _, bad := range []string{
		"restartWinSec",          // 整条链路：读秒数 → 自己换算，都会让文案与判定分叉
		"restart_window_seconds", // 前端不该再碰秒数（后端已给 restart_window_text）
	} {
		if strings.Contains(code, bad) {
			t.Errorf("策略页里出现了已废掉的窗口换算 %q：\n"+
				"窗口只有后端知道（由 alertkind.EventWindow 派生），且中文说法由\n"+
				"restart_window_text 下发。前端再拿秒数除 60 就是同一个窗口的第二处\n"+
				"换算 —— 字段缺失时显示\"5 分钟\"而实际按 20 分钟判，文案在替代码撒谎", bad)
		}
	}
	// 渲染必须走后端给的说法，且对"没拿到"有分支 ——
	// 没有分支会出现" 内的重启次数"这种缺主语的说法
	if !strings.Contains(code, `v-if="restartWinText"`) {
		t.Error("渲染窗口时必须用后端下发的 restart_window_text 并判它是否为空：\n" +
			"不判的话，没拿到数据时会渲染出缺主语的句子")
	}
}

// TestWindowTextDerivesFromConstant 断言后端那句"20 分钟"是**算出来的**。
//
// 本条是 bug 注入⑬逼出来的：把 windowText() 改成 `return "5 分钟"`（写死），
// 当时的测试**一条都没红** —— 因为原来只有"前端不写死"的断言，没人管后端。
// 于是"文案撒谎"只是从页面挪到了接口里，页面照样显示 5 分钟、判定照样按 20 分钟。
//
// 判据必须是**行为**而不是源码里有没有出现常量名：写死 "5 分钟" 与
// 由常量拼出来，两者都能让 `strings.Contains(src, "alertkind.EventWindow")` 为真
// （前者只要在别处用一次该常量即可）—— 这正是本项目反复踩到的"grep 型假保护"。
func TestWindowTextDerivesFromConstant(t *testing.T) {
	// 分钟口径：与常量严格一致。
	if got, want := windowText(), strconv.Itoa(int(alertkind.EventWindow.Minutes()))+" 分钟"; got != want {
		t.Errorf("windowText() 应为 %q（由 alertkind.EventWindow 派生），得到 %q：\n"+
			"它是策略页的口径说明，与分档/聚合共用一个常量。写死数字后改窗口时\n"+
			"这里必然漏改 → 页面拿旧窗口解释新行为，运维照着它调规则越调越偏", want, got)
	}
}
