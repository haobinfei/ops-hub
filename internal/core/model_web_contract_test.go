package core

// 模型建议页（PRD 05 #18 / M7~M9，US-801~809）的**前端契约**断言。
//
// 这一页有三处失效形态，全都**不报错、不写日志**，只是页面上少了一句人话
// 或者多了一句错话：
//
//	① 一致率无样本时显示 0% —— 读起来像"模型全错"，真相是"还没人处置过"。
//	   本项目在 US-702 已经定过这条口径（无标记显示「暂无标记」），
//	   但它是**纯前端**的判据，后端下发的是 `{rate:0, decided:0}` 这个看起来
//	   完全正常的对象，没有任何东西会提醒页面"这是空样本"。
//	② 采纳方式在前端另算一遍 —— 后端按效果分档判（禁区永不自动），
//	   前端若按 kind 或按一致率自己判，两边会在某个边界上分叉，
//	   症状是"按钮亮着、点下去报 400"或反过来"能采纳却不给按钮"。
//	③ PAGES 的 key 与模板里的 tab 判据漂移 —— 两边都合法，页面**整块空白**，
//	   连"没有数据"的提示都没有（两个 v-if 都不成立）。
//
// 为什么写成 Go 测试去读 .vue/.js：这两个文件是两种语言，没法共享代码，
// 只能在这里把必须一致的那一点钉住。web/ 与本仓库同仓，CI 会一起检出；
// 文件不在就**直接失败**（不是 skip）—— 位置变了要有人来改这个测试。

import (
	"regexp"
	"strings"
	"testing"
)

// TestModelPageIsRegisteredAsDomain 断言模型建议页注册进了域注册表，
// 且**能力与后端判权一致**。
//
// 后端四种写操作（accept / reject / generate / seed / label）全走
// `requireManage` → 校验 `iam:manage`；读操作走 requireIdentity。
// 前端域注册表的 cap 必须是 iam:manage：
//
//	比后端松 → 导航里看得见，点进去连列表都加载不了（列表也要 iam:manage 吗？
//	          不要，但"看得到却点不动任何按钮"更让人困惑）。
//	比后端紧 → 页面在导航里消失，用户以为功能没了。
//
// 这是 web_contract_test.go 头注释里说的那类"最难查的错"，只是换了域。
func TestModelPageIsRegisteredAsDomain(t *testing.T) {
	js := stripLineComments(readWebFile(t, "../../web/src/domains.js"))
	entry := domainEntry(t, js, "model")

	if !strings.Contains(entry, "import('./views/Model.vue')") {
		t.Errorf("model 域必须挂 Model.vue —— 文件写好了但没登记，路由生成不出来，"+
			"页面上没有任何入口，而「文件存在」会让 review 扫过去以为做完了。\n"+
			"该条目实际内容：\n%s", entry)
	}
	if !strings.Contains(entry, "cap: 'iam:manage'") {
		t.Errorf("model 域的 cap 必须是 iam:manage（与 handleAcceptSuggestion 等"+
			"的 requireManage 一致）。该条目实际内容：\n%s", entry)
	}
	if !strings.Contains(entry, "path: '/model'") {
		t.Errorf("model 域的 path 应为 /model，实际：\n%s", entry)
	}
	// 与 api.js 里的调用路径同源（/api/v1/model/*），路径写错的话
	// 导航能进去、请求全 404，而 404 会被当成"后端还没做"。
	if !strings.Contains(entry, "pattern: '/model/:page?'") {
		t.Errorf("model 域需要子页参数（/model/:page?）：它是两子页的页面，"+
			"少了参数就没法深链到评估集。实际：\n%s", entry)
	}
}

// TestModelTabsMatchRegisteredPages 断言模板里的 tab 判据与 PAGES.model 的 key
// 是**同一组值**。
//
// 两边漂移的表现是页面**整块空白**：`pageOf` 找不到就落回第一页，
// 而模板里 `tab === 'suggestions'` 与 `tab === 'eval'` 两个分支都不成立 ——
// 没有报错、没有"暂无数据"、连 StateBlock 都不显示，只有一片白。
// 这是最难被 review 发现的一类：两个文件单看都是对的。
func TestModelTabsMatchRegisteredPages(t *testing.T) {
	mock := stripLineComments(readWebFile(t, "../../web/src/data/mock.js"))
	pages := sliceFrom(t, mock, "  model: [", "\n  ],")

	keys := regexp.MustCompile(`\{\s*k:\s*'([a-z_]+)'`).FindAllStringSubmatch(pages, -1)
	if len(keys) == 0 {
		t.Fatalf("web/src/data/mock.js 里 PAGES.model 解析不出任何子页 —— "+
			"格式变了要改这个测试，别让它静默失效。实际内容：\n%s", pages)
	}

	vue := stripLineComments(readWebFile(t, "../../web/src/views/Model.vue"))
	for _, m := range keys {
		tab := "tab === '" + m[1] + "'"
		if !strings.Contains(vue, tab) {
			t.Errorf("PAGES.model 注册了子页 %q，但 Model.vue 里没有 %s 的分支 ——\n"+
				"两边漂移时页面整块空白（两个分支都不成立，什么提示都不会显示）",
				m[1], tab)
		}
	}
	// 反向：模板里判了一个没注册的 tab = 那条分支永远走不到（死代码）。
	for _, m := range regexp.MustCompile(`tab === '([a-z_]+)'`).FindAllStringSubmatch(vue, -1) {
		found := false
		for _, k := range keys {
			if k[1] == m[1] {
				found = true
			}
		}
		if !found {
			t.Errorf("Model.vue 判了 tab === %q，但 PAGES.model 里没有这个子页 ——"+
				"这条分支永远走不到（子页清单漏登记了？）", m[1])
		}
	}
}

// TestModelPageNeverFakesAnAgreementRate 断言页面在**无样本 / 无值**时不假装有值。
//
// 后端下发的一致率是 `{rate: 0, decided: 0}` —— 一个完全正常的对象。
// 页面直接渲染 rate 就会显示「0%」，而 0% 与「还没有任何已处置记录」是
// 两件完全不同的事：前者说明模型全错，后者说明还没开始跑。
// 本项目在 US-702 定过口径：无样本显示「暂无标记」而不是 0%。
//
// 断言分三层，缺一层都挡不住：
//
//	① 两个一致率函数都**先判 decided** 再碰 rate（判据必须在取数之前）；
//	② 一致率只有这两处渲染（加第三处内联显示时会绕过 ① 的守卫）；
//	③ 两个被守卫的函数确实被模板用上（否则守卫是死代码，页面另有渲染）。
func TestModelPageNeverFakesAnAgreementRate(t *testing.T) {
	vue := stripLineComments(readWebFile(t, "../../web/src/views/Model.vue"))

	// ① 守卫必须是**一个以 decided 为条件的提前返回**，且排在取 rate 之前。
	//
	//    只查「函数体里出现过 decided」是不够的 —— 渲染那行本身
	//    （`${a.accepted}/${a.decided}`）就带着这个词，于是
	//    `if (!a) return '暂无标记'` 这种**挡不住空样本**的写法也能过。
	//    抽出 if 条件里含 decided 且紧接 return 的那一句才是真守卫。
	guardRe := regexp.MustCompile(`if\s*\(([^)]*decided[^)]*)\)\s*return`)
	for _, f := range []struct {
		start, stop, empty, why string
	}{
		{"function agreeText(", "\n}",
			"暂无标记", "建议列表顶部的一致率（配置/通知两档）"},
		{"const evalAgreeText = computed(", "\n});",
			"暂无标注", "评估集的一致率"},
	} {
		body := sliceFrom(t, vue, f.start, f.stop)
		g := guardRe.FindStringSubmatchIndex(body)
		if g == nil {
			t.Errorf("%s 里没有「以 decided 为条件的提前返回」—— 无样本时会把「0%%」显示给用户，\n"+
				"而 0%% 读起来是「模型全错」，真相是「还没人处置过」。\n"+
				"（只判 `!a` 挡不住空样本：后端下发的是 {rate:0, decided:0} 这个**合法对象**）\n"+
				"实际内容：\n%s", f.why, body)
			continue
		}
		if rate := strings.Index(body, ".rate"); rate >= 0 && g[0] > rate {
			t.Errorf("%s 的 decided 守卫必须排在取 rate **之前**（否则 rate=0 已经算出去了）：\n%s",
				f.why, body)
		}
		if !strings.Contains(body, f.empty) {
			t.Errorf("%s 无样本时必须显示「%s」（US-702 定的口径）。实际内容：\n%s",
				f.why, f.empty, body)
		}
	}

	// ② 一致率的渲染只有这两处。加一处内联的 `x.rate * 100` 就绕过了守卫，
	//    而它看起来只是"多显示了个数"。
	if n := strings.Count(vue, ".rate * 100"); n != 2 {
		t.Errorf("页面里有 %d 处直接渲染一致率（应为 2：agreeText 与 evalAgreeText）。\n"+
			"多出来的那处绕过了 decided 守卫 —— 无样本时会显示 0%%，"+
			"而 0%% 与「暂无标记」在用户眼里是相反的结论", n)
	}

	// ③ 守卫过的函数必须真的被模板用上，否则守卫形同不存在。
	for _, want := range []string{"agreeText('config')", "{{ evalAgreeText }}"} {
		if !strings.Contains(vue, want) {
			t.Errorf("模板里没有 %s —— 守卫过的取值函数没被用上，说明页面另有渲染路径", want)
		}
	}

	// 置信度同理：`confidence` 可空（迁移 0054 允许 NULL，模型没给就不写）。
	// 无值时显示 0% 会让"模型很确定是错的"和"模型没给置信度"混成一句。
	if !strings.Contains(vue, "sg.confidence != null") {
		t.Error("置信度必须先判非空再渲染 —— confidence 可空（模型没给就不写），" +
			"直接渲染会把「没给」显示成 0%")
	}
}

// TestModelAdoptionDecisionComesFromBackend 断言「能不能一键采纳」**由后端判并下发**。
//
// 后端按**落地影响**分档判（config / routing / merge / silence / tree），
// 而不是按 kind —— 同一个 verdict_action 下「调阈值」可一键、「加静默」永不自动。
// 前端若按 kind 或按一致率自己算一遍，必然在某个边界上与后端分叉：
//
//	前端松 → 按钮亮着，点下去 403/400（用户以为平台坏了）
//	前端紧 → 该采纳的不给按钮，且没有任何解释（用户以为没权限）
//
// 所以前端只能**读** `sg.adoption`，不能算。
func TestModelAdoptionDecisionComesFromBackend(t *testing.T) {
	vue := stripLineComments(readWebFile(t, "../../web/src/views/Model.vue"))

	// 判据只有一个落点：canAccept 读后端下发的 adoption。
	body := sliceFrom(t, vue, "function canAccept(", "\n}")
	if !strings.Contains(body, "sg.adoption === 'one_click'") {
		t.Errorf("canAccept 必须只读后端下发的 sg.adoption（=== 'one_click'）——\n"+
			"前端自己按 kind 或按一致率判一次，必然在某个边界上与后端分叉。\n实际内容：\n%s",
			body)
	}
	// 采纳方式只有一个判据入口：别处再判一次就是"一份判据两处实现"。
	if n := strings.Count(vue, "=== 'one_click'"); n != 1 {
		t.Errorf("页面里有 %d 处判 one_click（应为 1：canAccept）。\n"+
			"多处判定迟早分叉，症状是「按钮在、点了报错」或「能采纳却看不到按钮」", n)
	}

	// 门槛数字不许出现在前端：这两个数是后端
	// model.OneClickAgreement / model.MinSamples 的口径，
	// 前端写死一份的话，后端调门槛时页面上的说明会说错，
	// 而页面上的说明正是运维用来理解"为什么没有采纳按钮"的唯一来源。
	//
	// 两种写法都要拦：小数字面量（0.8）与散文里的百分比（80%），
	// 以及样本门的常见措辞。只拦 0.8 挡不住顺手写成"需达 80%"的人。
	gate := regexp.MustCompile(`(^|[^0-9.])(0\.8\d*|80\s*%|[≥>=]\s*20|20\s*条)([^0-9]|$)`)
	if m := gate.FindString(vue); m != "" {
		t.Errorf("Model.vue 里出现了门槛字面量 %q：\n"+
			"一致率门槛与样本门是**后端**的口径（model.OneClickAgreement=0.8 / MinSamples=20），"+
			"前端写死一份的话，后端调门槛时页面上的说明会说错 —— "+
			"而那句话正是运维理解「为什么没有采纳按钮」的唯一来源", strings.TrimSpace(m))
	}

	// 没有采纳按钮时**必须说清为什么**（后端下发的 adoption_note）。
	// 不说的话，运维会当成权限问题去找管理员要一个不存在的权限。
	why := sliceFrom(t, vue, "function whyNoButton(", "\n}")
	if !strings.Contains(why, "sg.adoption_note") {
		t.Errorf("whyNoButton 必须用后端下发的 sg.adoption_note：\n"+
			"自己编一句「不能采纳」会让三类完全不同的理由"+
			"（禁区 / 没有落地出口 / 样本不足）看起来是同一个。\n实际内容：\n%s", why)
	}
	if !strings.Contains(vue, "whyNoButton(sg)") {
		t.Error("模板里没有调用 whyNoButton(sg) —— 那串解释要真的显示出来才算数：" +
			"页面上少一个采纳按钮而不给理由，会被当成权限问题")
	}
}

// domainEntry 从域注册表里切出某一个域的条目（靠 key 定位，不靠行号）。
//
// 传进来的 js 必须**已剥注释**：域条目里的注释很长（都在解释"为什么独立成域"），
// 不剥的话下面几条 Contains 会命中注释里的字面量而假阳性 ——
// 把"写清楚为什么"的人罚一遍。
func domainEntry(t *testing.T, js, key string) string {
	t.Helper()
	marker := "key: '" + key + "',"
	i := strings.Index(js, marker)
	if i < 0 {
		t.Fatalf("web/src/domains.js 里找不到 %s —— 域被改名或删了。\n"+
			"改名的同时必须更新这个测试，否则它会静默失效。", marker)
	}
	rest := js[i:]
	// 域对象以 `\n  },` 结束（两空格缩进）。域条目内部没有更深的对象字面量，
	// 所以第一个匹配就是它自己 —— 子页清单来自 PAGES，不内联。
	if j := strings.Index(rest, "\n  },"); j >= 0 {
		return rest[:j]
	}
	return rest
}

// sliceFrom 取 src 中从 start 到其后第一个 stop 之间的一段。
//
// 找不到 start 就**失败**：函数/常量被改名时要有人来改测试，
// 而不是让它悄悄不跑了。
func sliceFrom(t *testing.T, src, start, stop string) string {
	t.Helper()
	i := strings.Index(src, start)
	if i < 0 {
		t.Fatalf("找不到 %q —— 名字改了的话这个测试必须跟着改，别让它静默失效", start)
	}
	rest := src[i:]
	if j := strings.Index(rest, stop); j >= 0 {
		return rest[:j]
	}
	return rest
}
