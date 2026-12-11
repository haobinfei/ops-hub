package core

// 值班轮换块的**前端契约**断言（PRD 02 · E3 / US-305，实施计划 #7 后半）。
//
// 这一块有两处失效形态，都不报错、不写日志：
//
//	① **「现在该谁 / 下一班是谁」在前端自己算**。前端算要用浏览器时钟与本地
//	   时区，后端算用的是服务端时钟 + 库里的 timestamptz。两者不一致的表现是
//	   "页面上说现在是张三、通知却发给了李四" —— 而这类不一致没有任何报错，
//	   只能靠对时发现。所以页面必须只读后端下发的 current / next。
//
//	② **轮换顺序有两个来源**（表单里的排列顺序、每行带的 idx）。两边不一致时
//	   （拖拽后忘了重排、或只改了一个）没人能回答"到底按哪个轮"，而症状只是
//	   "排给了隔壁那个人" —— 两个人都是合法成员、时间窗也都成立，从页面上
//	   完全看不出来。
//
// 另有一条纪律：跳过的槽位要**显示但标明不排班**。规则表里明明写着"现在
// 该轮到张三"，页面上却是空的，看的人只会以为规则没生效。

import (
	"regexp"
	"strings"
	"testing"
)

// stripVueText 去掉 .vue 里的 `//` 行注释与 `<!-- … -->` 模板注释。
//
// **整文件级断言必须先过这一层。** 反向注入验证时发现：`strings.Contains(vue,
// "UNIT_OPTIONS")` 这类断言会被注释骗过 —— 只要在某处注释里写一句
// 「这里本该用 UNIT_OPTIONS」，真代码删光也照样绿。这与 model_web_contract_test.go
// 里 `stripLineComments` 的教训同源：「出现过某词」不是判据。
func stripVueText(src string) string {
	src = stripLineComments(src)
	// 模板注释可能跨行，用非贪婪匹配整段剥掉。
	re := regexp.MustCompile(`(?s)<!--.*?-->`)
	return re.ReplaceAllString(src, "")
}

// vueFuncBody 取出 .vue 里一个 JS 函数的函数体（到下一个顶层声明为止），并剥掉行注释。
//
// **不能复用 funcBody**：那个按 Go 的 `\nfunc ` / `\ntype ` / `\nvar ` 找边界，
// 在 .vue 里这些标记一个都没有 —— 于是它会一路切到文件末尾，断言退化成
// "整个文件里出现过这个词"。而 `loadShifts()` 被三个函数各调一次，
// 删掉任何一个都照样绿。这正是 model_web_contract_test.go 踩过的那条：
// **「出现过某词」不是判据，要断言结构**。
//
// 边界取"下一行顶格开始的声明"（`<script setup>` 里顶层声明不缩进，
// 模板部分全都缩进），所以带缩进的 `\n  const x = ...` 不会误切。
func vueFuncBody(t *testing.T, src, signature string) string {
	t.Helper()
	start := strings.Index(src, signature)
	if start < 0 {
		t.Fatalf("找不到 %s —— 名字改了的话这个测试必须跟着改，别让它静默失效", signature)
	}
	rest := src[start:]
	end := len(rest)
	for _, marker := range []string{"\nfunction ", "\nasync function ", "\nconst ", "\nuseEsc(", "\n</script>"} {
		if i := strings.Index(rest[1:], marker); i >= 0 && i+1 < end {
			end = i + 1
		}
	}
	return stripLineComments(rest[:end])
}

// 页面不许自己算轮次：只能读后端下发的 current / next。
//
// 具体拦住三件事：
//   - 不许出现 `new Date(...)` 与成员数组下标的组合运算（自己算第几轮）；
//   - 必须真的读 r.current / r.next；
//   - 显示当前值班人那一列必须来自 current，不是从 shifts 里挑一个凑。
func TestRosterPageNeverComputesTheRotation(t *testing.T) {
	vue := stripVueText(readWebFile(t, "../../web/src/views/Alert.vue"))

	for _, field := range []string{"r.current", "r.current.person", "r.next", "r.next.person"} {
		if !strings.Contains(vue, field) {
			t.Errorf("Alert.vue 里没有用到 %s —— 当前/下一班必须读后端下发的值。\n"+
				"前端自己算要用浏览器时钟与本地时区，与后端（服务端时钟 + "+
				"库里的 timestamptz）不一致时会出现「页面说张三、通知发给李四」，"+
				"而这类偏差不会有任何报错", field)
		}
	}
	// 「此刻该谁」那一行不能出现按成员数取模这类自己推轮次的写法。
	// 直接对整段模板做正则：`members` 与取模/下标同时出现在同一个表达式里，
	// 基本只可能是"自己算第几个轮到的"。
	ratio := regexp.MustCompile(`members[^\n]{0,60}(%\s*|\[\s*\d*\s*k\b|Math\.floor)`)
	if m := ratio.FindString(vue); m != "" {
		t.Errorf("Alert.vue 里出现了自己推算轮次的写法：%q\n"+
			"轮次判据只有后端一份（anchor + 间隔 + 下标）—— 前端重推一遍，"+
			"迟早在后端改了轮换口径之后仍然按老口径显示", m)
	}
}

// 跳过日期的槽位必须**显示但标明**，不能凭空留白。
//
// 留白的话，规则表里写着"现在该轮到张三"、页面上却是空的 —— 看的人只会
// 以为规则没生效（或以为页面坏了），而真相是这天被跳过了。
//
// ⚠️ 这里**不查裸 `skipped`**：注入验证时发现那是**假绿**的 —— 状态列里的
// `rosterNowOf(r).skipped` 也含这个词，把「此刻该谁」那一列里的跳过分支删掉
// 之后断言照样命中。必须点名 `r.current.skipped` 这个前缀，而且要断言它
// **真的参与了三元分支**（`? … 跳过 …`），不是只被读了一下。
func TestRosterPageMarksSkippedSlots(t *testing.T) {
	vue := stripVueText(readWebFile(t, "../../web/src/views/Alert.vue"))

	// 「此刻该谁」那一列：必须按 r.current.skipped 分两种说法。
	if m := regexp.MustCompile(`r\.current\.skipped\s*\?[^\n]*跳过`).FindString(vue); m == "" {
		t.Error("Alert.vue 的「此刻该谁」列没有按 r.current.skipped 分支渲染：\n" +
			"被跳过的槽位必须**显示但标明**（如 `r.current.skipped ? '今天被跳过，不排班' : …`）—— " +
			"留白会让人以为规则没生效，而真相是这天被跳过。\n" +
			"注意断言要带 r.current. 前缀：裸 `skipped` 会被状态列里的 " +
			"rosterNowOf(r).skipped 命中，那种断言是假的")
	}
	// 状态列也要能看出"今天被跳过"，而不是与"生效中"混成一个绿点。
	if !strings.Contains(vue, "rosterNowOf(r).skipped") {
		t.Error("Alert.vue 的规则状态列也要区分「今日跳过」与「生效中」：\n" +
			"两种状态都显示成「生效中」的话，规则表里写着该他值班、通知却没发，" +
			"人会以为平台坏了")
	}
	// 「下一班」为空时不能只给一个短横线：得区分"全被跳过"与"没有成员"。
	if !strings.Contains(vue, "后续全被跳过") {
		t.Error("Alert.vue 的「下一班」为空时要说明是哪一种（后续全被跳过 / 没配成员）：\n" +
			"写成一个短横线的话，读的人分不清「没配」与「跳完了」")
	}
}

// 轮换顺序必须**由表单里的排列顺序派生**，不许把 idx 一起发给后端。
//
// 传 idx 就是给了两个判据。后端已经在 normalizeMemberIdx 里把 idx 派生成
// 数组下标（见 oncall_roster_contract_test.go），前端再传一个的话，两者不
// 一致时后端只会以自己派生出来的为准 —— 也就是前端那个 idx 被**静默忽略**。
func TestRosterFormSendsMembersInOrderWithoutIdx(t *testing.T) {
	vue := stripVueText(readWebFile(t, "../../web/src/views/Alert.vue"))
	body := vueFuncBody(t, vue, "async function submitRoster(")
	if !strings.Contains(body, "members") {
		t.Fatal("submitRoster 必须把 members 发给后端")
	}
	// 既拦 `idx: i`，也拦 ES6 简写属性 `idx,` —— 注入验证时第一版只查
	// `idx\s*:` 是**假绿**的：`{ idx, person: ... }` 这种写法里 idx 后跟的是
	// 逗号，正则匹配不到，而它恰恰是最顺手的写法。
	if m := regexp.MustCompile(`(^|[\s{,(])idx\s*[:,}]`).FindString(body); m != "" {
		t.Errorf("submitRoster 不该给成员带 idx（命中 %q）—— 轮换顺序只有「表单里的排列顺序」一个来源。\n"+
			"多传一个 idx 就是第二份判据：不一致时后端会静默忽略它（按自己派生的算），"+
			"而用户看到的是「拖了顺序却没生效」", m)
	}
	// 顺序要能调（上移/下移），否则"排列顺序"这件事在页面上根本无从操作 ——
	// 只能删了重加，而那会丢掉已填的三个渠道。
	for _, fn := range []string{"moveRosterMember(i, -1)", "moveRosterMember(i, 1)"} {
		if !strings.Contains(vue, fn) {
			t.Errorf("Alert.vue 里没有 %s —— 成员顺序调不了，用户只能删了重加（丢掉已填的渠道）", fn)
		}
	}
}

// 周期用「人话单位」，不把秒数暴露给用户。
//
// 让人填 604800 是让人算错；而算错了不会报错 —— 只会得到一个"每个人值
// 19 年"的规则，页面上只是一个很大的数字，不像错误。
//
// ⚠️ 断言必须落在**接线**上，不能只查名字存在。反向注入验证时发现：
// 只要 `const UNIT_OPTIONS = [...]` 这个定义还在，`Contains(vue, "UNIT_OPTIONS")`
// 就命中 —— 把 select 里那句 `v-for="u in UNIT_OPTIONS"` 换成写死的
// `<option>1 周</option>` 之后，**测试照样全绿**，而用户再也选不到「1 天」。
// 与 model_web_contract_test.go 里 `decided` 那次的教训完全同源：
// 「出现过某词」不是判据，要断言**这个词参与了什么**。
func TestRosterPeriodUsesHumanUnits(t *testing.T) {
	vue := stripVueText(readWebFile(t, "../../web/src/views/Alert.vue"))

	// 单位表必须真的驱动那个 select（否则"能选"是假的）。
	if !strings.Contains(vue, `v-for="u in UNIT_OPTIONS"`) {
		t.Error("周期下拉必须由 UNIT_OPTIONS 驱动（`v-for=\"u in UNIT_OPTIONS\"`）：\n" +
			"只定义一份单位表、select 里写死几个 option 的话，改单位表不生效 —— " +
			"而「定义了但没用上」是 grep 名字挡不住的（本测试被反向注入打过回）")
	}
	// 单位表的内容：一份表要覆盖真实排班粒度。
	block := sliceFrom(t, vue, "const UNIT_OPTIONS = [", "\n];")
	if block == "" {
		t.Fatal("找不到 UNIT_OPTIONS 的定义 —— 名字改了要跟着改测试，别让它静默失效")
	}
	for _, label := range []string{"1 周", "1 天", "12 小时", "8 小时"} {
		if !strings.Contains(block, label) {
			t.Errorf("周期单位表里缺 %q —— 真实的排班粒度不止按周（也有按天、按 8/12 小时）", label)
		}
	}
	// 展示侧必须真的调用 unitLabel，而不是把"周"写死在模板里。
	if !strings.Contains(vue, "unitLabel(r.unit_seconds)") {
		t.Error("列表里的周期必须调用 unitLabel(r.unit_seconds) 反算：\n" +
			"模板里写死「周」的话，一条按天轮换的规则会被显示成按周（数值还对不上）")
	}
}

// 保存后必须**立刻重新加载班次表**。
//
// 保存会铺班（后端在同一个事务里做），所以班次表变了。不重载的话页面显示
// 「已保存并铺了 4 班」而下面的班次表还是老的 —— 用户会以为没铺成功，
// 再点一次「续铺」（幂等，不会出问题，但白折腾一次）。
func TestRosterSaveReloadsShifts(t *testing.T) {
	vue := stripVueText(readWebFile(t, "../../web/src/views/Alert.vue"))
	for _, fn := range []string{"async function submitRoster(", "async function applyRoster(", "async function removeRoster("} {
		body := vueFuncBody(t, vue, fn)
		if !strings.Contains(body, "loadShifts()") {
			t.Errorf("%s 之后必须调 loadShifts()：\n"+
				"这三件事都会改动班次表（保存铺班、续铺、删规则清未开始的班），"+
				"不重载的话页面显示的班次是旧的，用户以为没生效", fn)
		}
		if !strings.Contains(body, "loadRosters()") {
			t.Errorf("%s 之后必须调 loadRosters()：规则自己的 slot_count / current / next 也变了", fn)
		}
	}
}

// 删除规则要如实告诉用户**清掉了多少条未开始的班次**。
//
// 删除是个有副作用的动作。静默删掉几十条班次会让人以为只是删了条配置 ——
// 而那些班次原本是排给具体的人的。
func TestRosterDeleteReportsRemovedShifts(t *testing.T) {
	vue := stripVueText(readWebFile(t, "../../web/src/views/Alert.vue"))
	body := vueFuncBody(t, vue, "async function removeRoster(")
	if !strings.Contains(body, "removed_shifts") {
		t.Error("removeRoster 必须读 d.removed_shifts 并提示：\n" +
			"删除会连带清掉未开始的生成班次（几十条是常事），静默删掉会让人以为只是删了条配置")
	}
	if !strings.Contains(body, "confirm(") {
		t.Error("removeRoster 必须有二次确认：删除规则连带清班次，误点的代价不小")
	}
	if !strings.Contains(body, "人工") {
		t.Error("确认文案里要说明「人工排的班次不受影响」：\n" +
			"不说的话用户不敢删（怕把手工调的班也删了），而这条信息只有后端知道")
	}
}

// api.js 的四个方法都要在，且路径与后端注册一致。
func TestRosterApiCallsExist(t *testing.T) {
	js := stripVueText(readWebFile(t, "../../web/src/lib/api.js"))
	for _, need := range []string{
		"oncallRosters:", "saveOncallRoster:", "applyOncallRoster:", "deleteOncallRoster:",
	} {
		if !strings.Contains(js, need) {
			t.Errorf("api.js 里缺 %s —— 页面调不到这个接口（前端会在运行时报 undefined）", need)
		}
	}
	// 路径必须与 server.go 注册的一致。写错的话请求全 404，
	// 而 404 很容易被当成"后端还没做"。
	for _, p := range []string{"/api/v1/oncall-rosters"} {
		if !strings.Contains(js, p) {
			t.Errorf("api.js 里没有 %s —— 与后端注册的路径不一致", p)
		}
	}
	if !strings.Contains(js, "/apply`") {
		t.Error("applyOncallRoster 的路径要拼上 /apply（POST /api/v1/oncall-rosters/{id}/apply）")
	}
}
