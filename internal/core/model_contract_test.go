package core

// 模型建议（PRD 05 #18 / US-801~809）的**接线**断言。
//
// 这一域的失效形态全是"看起来能配、实际不生效"，而且每一处都不报错：
//
//	路由注册了       → handler 里的落地没实现   → 点采纳得到 200、目标表一行没变
//	AdoptionFor 判了 → 采纳入口没复判           → 页面上按钮亮着，后端放行或拒绝各说各话
//	生成器写完了     → Service 装配时传 nil      → 生成按钮永远置灰，像"模型服务没配"
//	评估集统计写了   → 页面上另开一个接口        → 两个区块的数分叉
//
// 本项目没有真连库测试（#19 待做），只能断言"关键调用确实出现了"。
// 断言看着笨，挡住的正是"写完了没通电"。

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestModelRoutesAreRegistered 断言八条路由都挂上了。
//
// 少了任何一条，症状是前端的某个按钮 404 —— 而 404 会被当成"后端还没做"，
// 于是有人去重写一遍已经存在的实现。
func TestModelRoutesAreRegistered(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "server.go"), "func (s *Server) routes(")
	want := []string{
		`"GET /api/v1/model/suggestions"`,
		`"POST /api/v1/model/suggestions/{id}/accept"`,
		`"POST /api/v1/model/suggestions/{id}/reject"`,
		`"POST /api/v1/model/generate"`,
		`"GET /api/v1/model/eval-cases"`,
		`"POST /api/v1/model/eval-cases/seed"`,
		`"PUT /api/v1/model/eval-cases/{ticketID}"`,
	}
	for _, w := range want {
		if !strings.Contains(body, w) {
			t.Errorf("routes() 里缺少 %s —— 前端那条路径会 404", w)
		}
	}
	// eval-stats 不该单独开接口：统计跟着列表一起下发。
	// 单开一个的话，列表刷新与统计刷新的时机不同，
	// 页面会出现"列表已更新、一致率还是上一批的数"。
	if strings.Contains(body, `"/api/v1/model/eval-stats"`) {
		t.Error("eval-stats 不应单独注册：统计必须跟 eval-cases 一起下发，" +
			"否则页面上列表与一致率会各自刷新、数对不上")
	}
}

// TestAcceptActuallyAppliesSuggestion 断言采纳**真的把 payload 写进目标表**。
//
// 这是全项目最容易做成安慰剂的地方：只把建议的 status 改成 accepted 而
// 不碰目标表，接口测试全绿、页面上按钮变成"已采纳"、一致率也涨了 ——
// 而配置一行都没变。
func TestAcceptActuallyAppliesSuggestion(t *testing.T) {
	accept := funcBody(t, readCoreFile(t, "model_api.go"), "func (s *Server) handleAcceptSuggestion(")
	if !strings.Contains(accept, "s.applySuggestion(") {
		t.Fatal("handleAcceptSuggestion 必须调用 applySuggestion：\n" +
			"只改建议表而不落地的实现，会让「采纳」变成一次安慰剂点击")
	}
	// 落地必须在标 accepted **之前**：反过来的话，落地失败会留下一条
	// "已采纳但没生效"的建议 —— 它看起来和成功的一模一样。
	applyIdx := strings.Index(accept, "s.applySuggestion(")
	decideIdx := strings.Index(accept, "Decide(")
	if applyIdx < 0 || decideIdx < 0 || applyIdx > decideIdx {
		t.Error("必须先落地（applySuggestion）再标 accepted（Decide）：\n" +
			"顺序反了会在落地失败时留下一条「已采纳但配置没变」的建议")
	}
	// 纪律判定必须**每次采纳都重判**，不能用页面下发的结论。
	if !strings.Contains(accept, "AdoptionOneClick") {
		t.Error("采纳入口必须自己复判 AdoptionFor 的结论（比对 sg.Adoption）：\n" +
			"一致率随处置累积变化，用缓存结论会让按钮与后端判据分叉")
	}
}

// TestApplySuggestionCoversExactlyTheAutoAppliableKinds 断言落地的出口清单
// 与 model.AutoAppliable 是**同一个集合**。
//
// 两边不一致就是"按钮亮着、点了 400"：AutoAppliable 放行的类型没有落地分支，
// 或有落地分支的类型被 AutoAppliable 判成不可自动。
func TestApplySuggestionCoversExactlyTheAutoAppliableKinds(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "model_api.go"), "func (s *Server) applySuggestion(")
	if !strings.Contains(body, "model.KindPlaybookDraft:") {
		t.Error("applySuggestion 缺少 KindPlaybookDraft 的落地分支")
	}
	if !strings.Contains(body, "UpsertPlaybookFromSuggestion(") {
		t.Error("applySuggestion 必须真的写入 playbook")
	}
	// ADR 0003：旧类别/分支目标表已删除，模型输出空间改造后置，必须明确拒绝而不是静默成功
	for _, k := range []string{"KindRuleMapping", "KindBranchCondition"} {
		if !strings.Contains(body, k) {
			t.Errorf("applySuggestion 必须显式处理 %s（后置拒绝）", k)
		}
	}
	if !strings.Contains(body, "return \"\", errors.New(") {
		t.Error("applySuggestion 的兜底分支必须返回错误")
	}
}

// TestPlaybookAdoptionGoesThroughValidation 断言采纳落地**复用** ValidatePlaybook。
//
// 另写一份校验的话，管理页能拦住的坏值（空正文、非法正则、不支持的
// depends_on）从采纳这条路就漏进去了 —— 而症状是"手册存进去了、
// 运行时永远不加载"（读路径对非法正则是静默返回 nil）。
func TestPlaybookAdoptionGoesThroughValidation(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "../rca/playbook_admin.go"),
		"func (s *Service) UpsertPlaybookFromSuggestion(")
	if !strings.Contains(body, "s.UpsertPlaybook(") {
		t.Fatal("UpsertPlaybookFromSuggestion 必须复用 s.UpsertPlaybook（它内部走 ValidatePlaybook）：\n" +
			"各写一份校验必然漂移，而漂移的方向是「采纳这条路更宽松」")
	}
	// 采纳来源必须能从 updated_by 看出来（评估模型质量要用它）。
	if !strings.Contains(body, "model:") {
		t.Error("采纳落地必须把来源写进 updated_by（前缀 model:）：\n" +
			"不记的话，事后看到一份写得奇怪的手册无从判断是人写的还是模型写的")
	}
}

// TestModelServiceIsWiredWithGenerator 断言 Service 装配时真的传了生成器。
//
// 漏传（或传 nil）的表现是生成按钮永远置灰、提示"未配置模型服务"——
// 与"HOLMES_URL 确实没配"完全同形，没人会怀疑是装配漏了。
func TestModelServiceIsWiredWithGenerator(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "server.go"), "func New(")
	if !strings.Contains(body, "model.New(pool, newModelGenerator())") {
		t.Fatal("New 里必须用 model.New(pool, newModelGenerator()) 装配：\n" +
			"漏了生成器（或传 nil）时，页面上的生成按钮永远置灰，" +
			"而原因看起来是「模型服务没配」")
	}
}

// TestGeneratorContractReturnsErrorWhenUnconfigured 断言适配器在未配置时**报错**。
//
// model.runGenerate 拿到空串会报"模型返回空内容"，
// 而真相是"模型服务根本没配" —— 排查方向会被带到模型那边去。
func TestGeneratorContractReturnsErrorWhenUnconfigured(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "model_gen.go"), "func (g *holmesGenerator) Generate(")
	if !strings.Contains(body, "return \"\", fmt.Errorf(") {
		t.Error("Generate 未配置时必须返回 error（不是空串）：\n" +
			"返回空串会让调用方报「模型返回空内容」，把排查方向带偏")
	}
	// newModelGenerator 未配置时必须返回 nil（让 CanGenerate 提前为 false）。
	ctor := funcBody(t, readCoreFile(t, "model_gen.go"), "func newModelGenerator(")
	if !strings.Contains(ctor, "return nil") {
		t.Error("newModelGenerator 在 HOLMES_URL 为空时必须返回 nil：" +
			"否则页面没法提前知道服务不可用，只能等用户点了才报 503")
	}
}

// TestEvalStatsRidesWithTheList 断言统计确实跟列表一起下发。
//
// 页面上的两个区块（case 列表 + 一致率）在同一次请求里拿数据，
// 分开取会出现"列表已刷新、一致率还是旧的"。
func TestEvalStatsRidesWithTheList(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "model_eval_api.go"), "func (s *Server) handleListEvalCases(")
	for _, want := range []string{"Stats(", "\"cases\"", "\"stats\"", "\"labels\""} {
		if !strings.Contains(body, want) {
			t.Errorf("handleListEvalCases 的响应里必须有 %s：\n"+
				"标签清单由后端下发是刻意的 —— 前端写死一份的话，"+
				"后端加标签时页面会少一项，而「少一个标签」看不出来", want)
		}
	}
	// 统计失败不能让列表也挂：列表是页面主体。
	if !strings.Contains(body, "stats = model.EvalStats{") {
		t.Error("统计查询失败时必须降级成空 EvalStats 而不是整体报错：" +
			"列表是这一页的主体，统计只是它旁边的一行说明")
	}
}

// TestKindListComesFromBackend 断言页面可选的类型清单由后端下发。
//
// 前端写死一份清单的话，后端加一类建议时页面会说"没有这个类型"，
// 而它看起来像"没翻译"。
func TestKindListComesFromBackend(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "model_api.go"), "func (s *Server) handleListSuggestions(")
	if !strings.Contains(body, "kindList()") {
		t.Error("handleListSuggestions 必须下发 kindList()：" +
			"前端写死类型清单的话，后端加类型时页面会缺一项")
	}
	if !strings.Contains(body, "\"generate_ready\"") {
		t.Error("必须下发 generate_ready —— 不可用时页面把生成按钮置灰并说明原因，" +
			"而不是让用户点了报 503（那会让人以为服务坏了）")
	}
}

// TestEvalSeedNeverOverwritesLabels 断言导出候选**不覆盖已有标注**。
//
// 覆盖的话每跑一次导出就把人标的标签清空，而页面上看不出区别
// （case 还在、只是标签没了）—— 标注者的工作静默丢失。
func TestEvalSeedNeverOverwritesLabels(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "../model/eval.go"), "func (e *EvalStore) SeedReplay(")
	if !strings.Contains(body, "ON CONFLICT (ticket_id) DO NOTHING") {
		t.Error("SeedReplay 必须 ON CONFLICT DO NOTHING：" +
			"覆盖的话每跑一次导出就清空一次人工标注，而页面上看不出区别")
	}
}

// TestDisambiguationCandidatesAreWindowed 断言消歧候选卡了时间窗，且判据与引擎同口径。
//
// 不卡时间窗的症状：同一个 merge_key 上早先开过、至今仍 open 的实例
// 也会被摆到模型面前当候选 —— 模型没有"现在几点"的概念，只会照着候选挑，
// 于是把「上午的抖」与「下午的故障」并成一次。
func TestDisambiguationCandidatesAreWindowed(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "model_inputs.go"), "func (s *Server) disambiguationInput(")
	for _, want := range []string{
		"disambiguationWindowFor(",
		"make_interval(secs => $2)",
		"i.updated_at >=",
	} {
		if !strings.Contains(body, want) {
			t.Errorf("disambiguationInput 缺 %s："+
				"候选不按时间窗过滤等于把同一个 key 上半年前开的实例也当候选；"+
				"判据必须与引擎 linkable 的 windowFor 一致（20m / 2h）", want)
		}
	}
	// 判据只能有一份实现：窗口由 disambiguationWindowFor 给，
	// 不允许在 SQL 里写死 interval 数字（那会和引擎常量各说各话）。
	for _, bad := range []string{"interval '1 hour'", "interval '2 hours'", "interval '20 minutes'"} {
		if strings.Contains(body, bad) {
			t.Errorf("disambiguationInput 里不能写死 %s："+
				"时间窗必须来自 incident.DefaultWindow / DefaultEventWindow，"+
				"写死数字后引擎改窗这一处不会跟着改", bad)
		}
	}
}

// TestDisambiguationWindowMatchesEngine 断言窗口判据就是引擎那套。
func TestDisambiguationWindowMatchesEngine(t *testing.T) {
	if got := disambiguationWindowFor([]string{"k8s-test Pod 频繁重启"}); got != 20*time.Minute {
		t.Errorf("事件型规则应取 20m，得到 %v", got)
	}
	if got := disambiguationWindowFor([]string{"k8s-test PostgreSQL 写入耗时过高"}); got != 2*time.Hour {
		t.Errorf("状态型规则应取 2h，得到 %v", got)
	}
	// 混合时取短窗（保守侧）：事件告警瞬时，2 小时会把不相干的几次事故凑一起。
	if got := disambiguationWindowFor([]string{"k8s-test PostgreSQL 写入耗时过高", "k8s-test Pod 频繁重启"}); got != 20*time.Minute {
		t.Errorf("混合规则应取 20m，得到 %v", got)
	}
	if got := disambiguationWindowFor(nil); got != 2*time.Hour {
		t.Errorf("无规则时应回退到状态窗 2h，得到 %v", got)
	}
}

// TestModelWriteRoutesReturn410 断言模型建议域下线后的路由边界（ADR 0005）：
// 5 个写入口统一映射到 handleModelDomainGone 并返回 410 + 可读原因；
// 2 个只读 GET 仍保留原 handler（历史建议与评估集可回放对照）。
func TestModelWriteRoutesReturn410(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "server.go"), "func (s *Server) routes(")
	for _, route := range []string{
		`"POST /api/v1/model/suggestions/{id}/accept"`,
		`"POST /api/v1/model/suggestions/{id}/reject"`,
		`"POST /api/v1/model/generate"`,
		`"POST /api/v1/model/eval-cases/seed"`,
		`"PUT /api/v1/model/eval-cases/{ticketID}"`,
	} {
		if !strings.Contains(body, route+", s.handleModelDomainGone") {
			t.Errorf("写入口 %s 必须映射到 handleModelDomainGone（统一 410，不散落各 handler）", route)
		}
	}
	for _, route := range []string{
		`"GET /api/v1/model/suggestions", s.handleListSuggestions`,
		`"GET /api/v1/model/eval-cases", s.handleListEvalCases`,
	} {
		if !strings.Contains(body, route) {
			t.Errorf("只读路由 %s 必须保留（历史数据只读查看）", route)
		}
	}

	s := &Server{}
	rr := httptest.NewRecorder()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/model/generate", nil)
	s.handleModelDomainGone(rr, req)
	if rr.Code != http.StatusGone {
		t.Errorf("handleModelDomainGone 应返回 410 Gone，得到 %d", rr.Code)
	}
	if !strings.Contains(rr.Body.String(), "模型建议域已下线") {
		t.Errorf("410 响应体必须带可读原因，实际：%s", rr.Body.String())
	}
}
