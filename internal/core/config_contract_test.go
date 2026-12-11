package core

// PRD 05 #17「配置管理页」的接线断言。
//
// 这轮把三块配置从「只能写 SQL」搬上页面，涉及面很宽，而每一段漏掉都不报错：
//
//	写接口漏了校验        → 非法配置存进去，求值时静默 continue（分支永不命中）
//	写接口报 500 而不是 400 → 明明是用户输入问题，却让人去翻日志
//	删除接口不查影响行数   → "删掉了"与"本来就不存在"都回 ok，页面刷新后它还在
//	依赖组件校验用了另一份清单 → 页面写着依赖 MySQL，运行时静默不补
//	维度链在页面上写死     → 后端改了链条，页面继续以权威口吻展示旧顺序
//	死配置没清干净         → 页面还能改 fault_classes.notify，改完什么都不发生
//
// 本项目没有真连库测试（#19 待做），所以断言的是"这一行确实在、且判据只有一处"。

import (
	"strings"
	"testing"
)

// TestBranchSaveValidatesBeforeWrite 断言分支写路径**先校验再落库**。
//
// 没有这条：非法条件（无条件 / 指标缺阈值 / JSON 语法错）会被原样存进
// fault_branches，而读路径 Evaluate 遇到解析失败的分支只会 `continue`
// （不能让一张单的求值炸掉）—— 于是"保存成功、刷新还在、这条分支永远不命中"，
// 与"这次故障确实不是这一类"完全同形。
// 校验必须来自 ParseBranch 本身，不能另写一套"看着差不多"的判据。
func TestBranchSaveValidatesBeforeWrite(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "faulttree/branch.go"), "func ValidateBranch(")
	if !strings.Contains(body, "ParseBranch(") {
		t.Error("ValidateBranch 必须调用 ParseBranch 做校验：\n" +
			"另写一套判据的话，「能存进去的」与「能被求值读懂的」成了两个集合 ——" +
			"差集里的配置就是那种「保存成功但永远不生效」的分支")
	}
	// 写路径必须真的走校验：UpsertBranch 自己不校验而是直接 Exec 的话，
	// 绕过上面那条（ValidateBranch 写得再对也没人调）。
	up := funcBody(t, readCoreFile(t, "faulttree/branch.go"), "func (r *Resolver) UpsertBranch(")
	if !strings.Contains(up, "ValidateBranch(") {
		t.Error("UpsertBranch 必须先 ValidateBranch 再落库：\n" +
			"校验函数写了但写路径不调，等于没有校验 —— 非法分支照样进库，静默不生效")
	}
}

// TestBranchDeleteReportsMissing 断言删除分支能区分「删掉了」与「不存在」。
//
// 没有这条：删除一个不存在的 id 也回 ok，页面提示"已删除"、刷新后行还在，
// 用户会当成权限问题或页面 bug，而真实原因是那行的 id 早就不在了。
func TestBranchDeleteReportsMissing(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "faulttree/branch.go"), "func (r *Resolver) DeleteBranch(")
	if !strings.Contains(body, "DELETE FROM fault_branches") {
		t.Fatal("DeleteBranch 没找到 DELETE 语句，测试要跟着改")
	}
	// 必须返回影响行数：只返回 error 的话，"删了 0 行"与"删成功了"无法区分。
	if !strings.Contains(body, "RowsAffected()") {
		t.Error("DeleteBranch 必须返回受影响行数：\n" +
			"只回 error 时，删一个不存在的 id 也是 nil 错误 —— 表现是「页面提示已删除、" +
			"刷新后行还在」，而调用方没有任何依据能发现这一点")
	}
	// 空 id 必须直接拒：DELETE ... WHERE id='' 影响 0 行且不报错。
	if !strings.Contains(body, `id == ""`) && !strings.Contains(body, "TrimSpace(id)") {
		t.Error("DeleteBranch 必须拦住空 id（路径参数缺失时很容易发生）")
	}
	// handler 必须把 0 行翻成 404，而不是 ok:true。
	api := stripLineComments(readCoreFile(t, "config_api.go"))
	if !strings.Contains(api, "没有这个 id 的分支") {
		t.Error("分支删除接口必须在 0 行时回 404：回 ok:true 会让页面显示「已删除」而列表没变")
	}
	// 手册删除是同一类判据，必须有同样的保护 ——
	// 注入验证时发现：只给分支那条写了断言，把手册的 404 改成 ok:true
	// **没有任何测试变红**。两份代码单看都对，而它们要挡的是同一件事。
	if !strings.Contains(api, "没有这个名字的手册") {
		t.Error("手册删除接口必须在 0 行时回 404：\n" +
			"与分支删除是同一类判据（DeletePlaybook 返回 RowsAffected），" +
			"少一处保护就会出现「手册删了但还在列表里」")
	}
}

// TestPlaybookValidateRejectsUnsupportedComponent 断言依赖组件校验**引用同一份清单**。
//
// 这是本项最容易静默失效的一处：dependencyPlaybooks 里写的是
// `kw, ok := componentKeywords[comp]; if !ok { continue }` ——
// depends_on 里写一个不支持的组件名（如 mysql）时，那一项被**静默跳过**。
// 手册里白纸黑字写着"依赖 MySQL 手册"，运行时一份都不会补，
// 而 prompt 里少了内容这件事从结论里看不出来。
// 校验侧必须引用 componentKeywords 本身，不能另抄一份字符串清单。
func TestPlaybookValidateRejectsUnsupportedComponent(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "../rca/playbook_admin.go"), "func unsupportedComponents(")
	if !strings.Contains(body, "componentKeywords") {
		t.Error("unsupportedComponents 必须查 componentKeywords 本身：\n" +
			"另抄一份清单的话，后端给 componentKeywords 加了新组件、" +
			"校验还按旧清单拒绝它 —— 或者反过来：校验放行了，运行时 continue 跳过。" +
			"两个方向都是静默的")
	}
	// 归一化口径必须与读路径一致：读路径对 depends_on 做的是
	// split(\",\") + ToLower + TrimSpace + 去重，写入侧不一致会出现
	// "存的时候是 Redis、读的时候匹配得上、但校验说它不支持"。
	norm := funcBody(t, readCoreFile(t, "../rca/playbook_admin.go"), "func normalizeComponents(")
	if !strings.Contains(norm, "ToLower(") || !strings.Contains(norm, "TrimSpace(") {
		t.Error("normalizeComponents 必须与读路径同样做 ToLower + TrimSpace：\n" +
			"依赖组件是大小写不敏感的 key，写入侧不规范则「Redis」与「redis」" +
			"在库里是两个值，而运行时只有一个能被识别")
	}
}

// TestPlaybookRegexpIsValidated 断言匹配模式做了正则语法校验。
//
// 没有这条：写错正则在读路径只是 logx.Error + 返回 nil（手册静默不加载），
// 而"手册没加载"与"这次故障恰好没有匹配的手册"完全同形。
func TestPlaybookRegexpIsValidated(t *testing.T) {
	body := funcBody(t, readCoreFile(t, "../rca/playbook_admin.go"), "func validateRegexp(")
	if !strings.Contains(body, "regexp.Compile(") {
		t.Error("validateRegexp 必须真的用 regexp.Compile 编译（不能只查长度/字符集）：\n" +
			"正则语法错误在读路径是静默的（logx.Error 后返回 nil），" +
			"只有写入侧编译一次才能把它变成一条看得见的报错")
	}
	// 校验必须接进 ValidatePlaybook，否则又是"函数写了没人调"。
	v := funcBody(t, readCoreFile(t, "../rca/playbook_admin.go"), "func ValidatePlaybook(")
	if !strings.Contains(v, "validateRegexp(") {
		t.Error("ValidatePlaybook 必须调用 validateRegexp（非空模式时）")
	}
}

// TestPlaybookBodyRequired 断言空正文被拒。
//
// 空正文的手册加载进 prompt 只占位置、稀释注意力，而且它在页面上
// 看起来"存在"（列表里有这一行），完全看不出它其实什么都没贡献。
func TestPlaybookBodyRequired(t *testing.T) {
	v := funcBody(t, readCoreFile(t, "../rca/playbook_admin.go"), "func ValidatePlaybook(")
	if !strings.Contains(v, "Body") {
		t.Error("ValidatePlaybook 必须校验正文非空：\n" +
			"空正文手册会被加载进 prompt 却什么也没说，页面上与有效手册长得一样；" +
			"想停用它应该用「启用」开关")
	}
}

// TestConfigWritesReturn400OnValidation 断言写接口把校验失败报成 400。
//
// 没有这条：校验错误被当成服务端错误报 500，排查方向直接错 ——
// 用户看到"服务器错误"会去翻日志、找运维，而原因就写在响应里（"某个条件为空"）。
func TestConfigWritesReturn400OnValidation(t *testing.T) {
	src := stripLineComments(readCoreFile(t, "config_api.go"))
	// 三个写接口（分支 / 手册）都必须在 save 失败时报 400。
	// 断言的是"存在 writeErr(..., StatusBadRequest, err.Error())"这个形态。
	if n := strings.Count(src, "http.StatusBadRequest, err.Error()"); n < 2 {
		t.Errorf("分支与手册的保存失败都应报 400 并带上原因（找到 %d 处）：\n"+
			"校验失败是用户输入问题，报 500 会让人去翻日志找服务端故障；"+
			"而 err.Error() 里写着到底是哪个条件不合法", n)
	}
}

// TestDimensionChainHasSingleSource 断言维度回退链只有一处定义。
//
// 没有这条：接口里直接写 `[]string{\"cluster\",\"node\",...}` 也能跑，
// 但那样删掉 incident.DimensionChain 时**没有任何测试变红** ——
// 接口照常返回一份看起来对的链条，而它已经和合并算法脱钩了。
// 页面会继续以权威口吻展示一个不再被使用的顺序。
func TestDimensionChainHasSingleSource(t *testing.T) {
	src := stripLineComments(readCoreFile(t, "config_api.go"))
	if !strings.Contains(src, "incident.DimensionChain()") {
		t.Error("维度链接口必须取自 incident.DimensionChain()：" +
			"在接口里写死字面量的话，它会在合并算法改动后继续返回旧顺序")
	}
	if !strings.Contains(src, "incident.WeakestDimension()") {
		t.Error("弱兜底级别必须取自 incident.WeakestDimension()：" +
			"写死 \"namespace\" 的话，它不再来自「哪些实例标低置信」的那个判据")
	}
	// 说明文案也必须来自 incident 包：接口层自己写一份 map 的话，
	// 那些 key 就是链条的第二份抄写 —— 链条加一级，页面会漏掉它的说明；
	// 删一级，接口还留着一个永远不会显示 key。两个方向都不报错。
	if !strings.Contains(src, "incident.DimensionNotes()") {
		t.Error("维度说明必须取自 incident.DimensionNotes()：" +
			"在接口里手写 map 的话，key 集合会与 levels 漂移（多一条没人看 / 少一条没人补）")
	}
	// 接口不能自己复述链条内容（那是第二份实现）。
	for _, lv := range []string{`"cluster"`, `"node"`, `"service"`} {
		if strings.Contains(src, lv) {
			t.Errorf("config_api.go 不应出现维度字面量 %s —— 链条内容只属于 incident 包", lv)
		}
	}
}

// TestDimensionChainIsReadOnly 断言配置页**不提供**维度链的写入口。
//
// 这不是"还没做"：链条在合并判定热路径上（MergeKey/dimOverlap/anchorLevel），
// 运行期改它等于绕过测试覆盖。与冷却期、重启分档阈值同一个口径
// （PRD 05 §三：写死在代码里，改它走 PR）。断言 editable=false 是为了防止
// 后来人"顺手"加一个 PUT —— 那会把一条明确的设计决定悄悄推翻。
func TestDimensionChainIsReadOnly(t *testing.T) {
	src := stripLineComments(readCoreFile(t, "config_api.go"))
	if !strings.Contains(src, `"editable":      false`) && !strings.Contains(src, `"editable": false`) {
		t.Error("维度链接口必须显式声明 editable=false：\n" +
			"链条在合并热路径上，页面若提供写入口，改动会绕过全部既有回放测试")
	}
	if strings.Contains(src, `PUT /api/v1/config/dimensions`) {
		t.Error("不应存在维度链的写接口")
	}
}

// TestDimensionChainIsNotDuplicatedInIncident 断言 incident 包内部也只有一处链条定义。
//
// 起因：engine.go 原来除了 levels 还有一个 levelOrderDims 字符串常量
// （\"cluster,node,service,namespace\"），零引用、零测试 —— 正是"同一件事两份写法"
// 的典型：改 levels 的人不会想到还要改它，而它看起来像权威值。
// 这轮删掉它，并钉住这个坑不再长回来。
func TestDimensionChainIsNotDuplicatedInIncident(t *testing.T) {
	code := stripLineComments(readCoreFile(t, "incident/engine.go"))
	if n := strings.Count(code, "cluster,node,service,namespace"); n > 0 {
		t.Errorf("incident 包不应再出现逗号拼接的链条字面量（发现 %d 处）：\n"+
			"那是 levels 的第二份抄写，改一处忘一处时它看起来仍像权威值", n)
	}
	if n := strings.Count(code, "levels = []string{"); n != 1 {
		t.Errorf("levels 必须恰好定义一次，发现 %d 次", n)
	}
}

// TestClassNotifyIsGoneFromCode 断言死配置 fault_classes.notify 已从代码里移除。
//
// 迁移 0039 早就把它标成死配置（加了 COMMENT、值域收口），但结构体一直在
// 读写它：/fault-tree 把它当"可配项"下发，页面能改，而改完不参与任何判定 ——
// 「看起来能配、实际不生效」正是本项目反复出现的静默失效。
// 列本身保留（滚动发布期删列有窗口），所以断言的是**代码里不再出现**。
func TestClassNotifyIsGoneFromCode(t *testing.T) {
	src := stripLineComments(readCoreFile(t, "faulttree/faulttree.go"))
	// FaultClass 结构体不得再有 Notify 字段。
	if strings.Contains(src, "Notify        string `json:\"notify\"`") ||
		strings.Contains(src, "Notify string `json:\"notify\"`") {
		t.Error("FaultClass 不应再有 Notify 字段（US-604）：\n" +
			"它是死配置（判定只用 fault_rule_map.notify）——" +
			"留在结构体里就会被当成可配项下发到页面")
	}
	// reload 的 SELECT / Scan 不得再读它。
	reload := funcBody(t, src, "func (r *Resolver) reload(")
	if strings.Contains(reload, "&c.Notify") {
		t.Error("reload 不应再 Scan fault_classes.notify（死配置）")
	}
	// SELECT 的列清单也不许把它加回来。
	//
	// 这条是注入验证时补的：只断言 Scan 侧不含 `&c.Notify` 时，
	// 把 notify 加回 SELECT（列数 8、Scan 目标 7）**测试全绿**。
	// 那种错在运行期是 pgx 的 "number of field descriptions must equal
	// number of destinations"，而 reload 根本没有脱库测试覆盖 ——
	// 也就是说这个错误只会在线上第一次查询时暴露。
	if strings.Contains(reload, "action, notify, description") {
		t.Error("reload 的 SELECT 不应再列出 fault_classes.notify（死配置）：\n" +
			"加回来会让列数与 Scan 目标数不匹配，而 reload 没有脱库测试覆盖 ——" +
			"错误只在线上第一次查询时出现")
	}
	// UpsertClass 不得再写它。
	up := funcBody(t, src, "func (r *Resolver) UpsertClass(")
	if strings.Contains(up, "c.Notify") {
		t.Error("UpsertClass 不应再写 fault_classes.notify（死配置）")
	}
	// INSERT 的列清单同样不许它回来。
	if strings.Contains(up, "action, notify, description") {
		t.Error("UpsertClass 的 INSERT 不应再列出 fault_classes.notify（死配置）")
	}
}

// TestConfigFrontendRendersAllThree 断言前端页确实渲染了三块配置。
//
// 后端接口通了而页面没入口，等于没做（US-601~603 的原文都是
// 「作为运维，我在页面上…」）。这里查三个关键词，任何一个缺失都说明
// 那一块只有接口、没有界面。
func TestConfigFrontendRendersAllThree(t *testing.T) {
	vue := stripLineComments(readWebFile(t, "../../web/src/views/Config.vue"))
	for _, want := range []struct{ kw, why string }{
		{"branches", "分支（US-601）页面上没有"},
		{"playbooks", "排查手册（US-602）页面上没有"},
		{"dimensions", "维度回退链（US-603）页面上没有"},
	} {
		if !strings.Contains(vue, want.kw) {
			t.Errorf("配置页缺少 %s：%s", want.kw, want.why)
		}
	}
}

// TestConfigPageIsRegisteredAsDomain 断言配置页注册进了域注册表。
//
// 没有这条：view 文件写好了但 domains.js 里没登记，路由生成不出来 ——
// 页面上没有任何入口，而"文件存在"会让 review 一眼扫过去以为做完了。
func TestConfigPageIsRegisteredAsDomain(t *testing.T) {
	src := stripLineComments(readWebFile(t, "../../web/src/domains.js"))
	if !strings.Contains(src, "Config.vue") {
		t.Error("domains.js 必须注册配置页（view: () => import('./views/Config.vue')）：" +
			"路由由域名册表生成，没登记就等于页面上没有入口")
	}
	if !strings.Contains(src, "config") {
		t.Error("domains.js 里必须有 config 域（路径 /config）")
	}
}
