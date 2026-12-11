// Package model 是「模型建议」的领域模型与**采纳纪律**（PRD 02 · E8 / PRD 05 #18）。
//
// 只装纯逻辑：类型、值域、分级采纳判据、一致率口径、payload 校验。
// 不碰 DB、不碰 HTTP、不碰模型服务 —— 那些在 rca 包（生成与落库）与 core 包（接口）。
//
// 为什么采纳纪律要单独成一个纯函数，而不是散在接口层：
// PRD §六.5 定的规则有三条，而它们要靠**判据**执行、不能靠调用方自觉：
//
//	① 默认影子模式      —— 建议只入库 + 展示，不改变任何行为
//	② 配置类可一键采纳  —— 但要先过两道门：一致率 ≥ 80% 且样本足够
//	③ 永不自动          —— 涉及合并 / 拆分 / **抑制**的决策
//
// ②③ 最容易被写错的方式是"在接口里按 kind 写一个 if"：那样加一个新建议类型时，
// 默认落到 else 分支 —— 而 else 分支的写法决定了它是"默认允许"还是"默认拒绝"。
// 落成纯函数后，判据只有一处，且**默认拒绝**（见 AdoptionFor 的零值语义）。
package model

import (
	"encoding/json"
	"fmt"
	"sort"
	"strings"
)

// Kind 建议类型。取值与迁移 0054 的 CHECK 值域一一对应。
type Kind string

const (
	// KindPlaybookDraft 排查手册初稿（US-801）。按类别/组件生成，人工审核后入库。
	KindPlaybookDraft Kind = "playbook_draft"
	// KindRuleMapping 规则 → 类别映射建议（US-802）。输入规则名/expr/说明，
	// 输出 pattern/class/notify。
	KindRuleMapping Kind = "rule_mapping"
	// KindBranchCondition 分支条件建议（US-803）。基于历史共现建议 AND 门与 metric 条件。
	KindBranchCondition Kind = "branch_condition"
	// KindDisambiguation 多候选消歧（US-804）。给候选与理由，人工确认。
	KindDisambiguation Kind = "disambiguation"
	// KindVerdictAction verdict 转可执行处置建议（US-805）。
	KindVerdictAction Kind = "verdict_action"
	// KindFalsePositive 误报识别（US-806）。结合 RuleNote 与当前指标。
	KindFalsePositive Kind = "false_positive"
	// KindEdgeMining 因果边 / 抑制边挖掘（US-807）。
	KindEdgeMining Kind = "edge_mining"
	// KindCrossIncidentMerge 跨单合并建议（US-809）。
	KindCrossIncidentMerge Kind = "cross_incident_merge"
)

// AllKinds 全部建议类型，**顺序即页面上分组的顺序**。
// 单独导出是为了让「页面能选的类型」与「迁移允许的类型」能对得上：
// 页面写死一份清单，后端加一类时页面会说"没有这个类型"。
func AllKinds() []Kind {
	return []Kind{
		KindPlaybookDraft, KindRuleMapping, KindBranchCondition,
		KindDisambiguation, KindVerdictAction, KindFalsePositive,
		KindEdgeMining, KindCrossIncidentMerge,
	}
}

// ParseKind 解析并校验建议类型。空串与未知值都算错 ——
// 静默接受未知类型的话，那些建议会入库但没有任何页面能显示它们。
func ParseKind(s string) (Kind, error) {
	s = strings.TrimSpace(strings.ToLower(s))
	for _, k := range AllKinds() {
		if string(k) == s {
			return k, nil
		}
	}
	return "", fmt.Errorf("未知的建议类型 %q", s)
}

// Status 建议的生命周期状态。
type Status string

const (
	// StatusPending 等着人看。
	StatusPending Status = "pending"
	// StatusAccepted 已采纳（人工点的，或将来一致率达标后的"一键采纳"）。
	StatusAccepted Status = "accepted"
	// StatusRejected 已驳回。**必须留档**：一致率的分母就是它。
	StatusRejected Status = "rejected"
)

// Effect 描述一条建议**落地后会改变什么**。
//
// 采纳纪律按 effect 判，不按 kind —— 这是本包最关键的一处设计。
// 反例：KindVerdictAction（US-805）同一个 kind 下既有「调阈值」（只改告警规则的
// 阈值，安全）也有「加静默」（会压住告警，正是 PRD 说的"涉及抑制的决策"）。
// 按 kind 判会把这两件事判成同一个级别，而其中一件是明令"永不自动"的。
type Effect string

const (
	// EffectConfig 改配置本身（playbook 正文、规则映射、分支条件）。
	EffectConfig Effect = "config"
	// EffectRouting 改通知路由（通知目标 / 通知方式）。
	EffectRouting Effect = "routing"
	// EffectMerge 改合并 / 拆分判据。
	EffectMerge Effect = "merge"
	// EffectSilence 加 / 改抑制。
	EffectSilence Effect = "silence"
	// EffectTree 改因果边。**与 EffectMerge 同属禁区**：
	// CauseOf / Suppressors 都在合并与建单的热路径上（角色降级、抑制边、可连通路），
	// 改一条边等于改这三处的判据 —— 与 US-603 维度集只读同一口径。
	EffectTree Effect = "tree"
)

// Action 建议落地时实际执行的动作。只在部分 kind 上有意义
// （verdict_action 最典型）。空串 = 该 kind 没有子动作。
type Action string

const (
	// ActionTuneThreshold 调阈值（US-805 的 threshold 结论）。
	ActionTuneThreshold Action = "tune_threshold"
	// ActionAddSilence 加静默 —— **抑制**，永不自动。
	ActionAddSilence Action = "add_silence"
	// ActionChangeNotify 改 notify 方式（ticket/evidence）。
	//
	// ⚠️ 只有两个值：`page` 已在迁移 0039 删除（它与 ticket 在建单层行为完全一样，
	// 代码只读 IsEvidence），fault_rule_map.notify 的 CHECK 也只允许这两个。
	// 这里若还留着 page，模型给的 page 会**过校验入库**、采纳时再被静默回落成
	// evidence —— 页面上写着"改成 page"，实际得到 evidence，且没有任何报错。
	ActionChangeNotify Action = "change_notify"
)

// EffectOf 由「建议类型 + 落地动作」推出它落地后会改变什么。
//
// 这是**唯一**一处做这个映射的地方。散成多处的表现是"同一个 kind 在生成侧
// 标成 config、在采纳侧标成 merge"，而两个地方单看都对。
func EffectOf(kind Kind, action Action) Effect {
	switch kind {
	case KindPlaybookDraft, KindRuleMapping, KindBranchCondition:
		// 这三类改的是配置表本身，且都是 US-801~803 明说的"人工审核后入库"。
		// 它们**不参与**合并判定：playbook 只在 prompt 里，规则映射与分支条件
		// 在各自读路径上按需消费。
		return EffectConfig

	case KindVerdictAction:
		// 同一个 kind 下三种动作，风险完全不同。
		switch action {
		case ActionAddSilence:
			return EffectSilence // 压告警 —— PRD 明令永不自动
		case ActionChangeNotify, ActionTuneThreshold:
			return EffectRouting
		}
		// 动作未知：**归到最严的一档**。归到 config 会让一条 payload 写错
		// 的建议绕过禁区，"默认放行"是最危险的默认值。
		return EffectSilence

	case KindFalsePositive:
		// 误报识别的处置出口就是"压掉这条规则" —— 属抑制。
		return EffectSilence

	case KindDisambiguation, KindCrossIncidentMerge:
		return EffectMerge

	case KindEdgeMining:
		return EffectTree
	}
	// 未登记的类型同样归最严一档。
	return EffectSilence
}

// Adoption 采纳方式。
type Adoption string

const (
	// AdoptionShadow 影子模式：只入库 + 页面展示，**不改行为**（PRD §六.5 阶段一）。
	AdoptionShadow Adoption = "shadow"
	// AdoptionOneClick 允许「一键采纳」—— 仍是人点，只是省打字（阶段二）。
	AdoptionOneClick Adoption = "one_click"
	// AdoptionNever 永不自动：可以看、可以手工照做，但**没有采纳按钮**。
	AdoptionNever Adoption = "never"
)

const (
	// OneClickAgreement 进入阶段二的一致率门槛（PRD §六.5 定的 80%）。
	OneClickAgreement = 0.80
	// MinSamples 样本门。PRD 原文只说"一致率 ≥ 80%"，但 3 条里 3 条采纳
	// 也是 100% —— 那不是证据。与 core_quality_alert 的样本门同一口径
	// （"样本不足时平台根本没在判"，不能把没判的当成判过了）。
	MinSamples = 20
)

// Agreement 一致率统计结果。
type Agreement struct {
	// Rate 采纳数 / 已处置数。Decided == 0 时无意义（见 Decided==0 的判据）。
	Rate float64 `json:"rate"`
	// Accepted / Decided 分子分母，页面要能显示"20 条里采纳了 17 条"。
	Accepted int `json:"accepted"`
	Decided  int `json:"decided"`
}

// Enough 样本是否够格进入阶段二。
func (a Agreement) Enough() bool { return a.Decided >= MinSamples }

// AutoAppliable 这一类建议是否存在**服务端可执行的落地出口**。
//
// 与「纪律允许不允许自动」是两件事，必须分开判：
//   - 纪律：合并/抑制/因果边是禁区（EffectMerge/Silence/Tree）→ 永不自动；
//   - 能力：调阈值/改通知（EffectRouting）本身不危险，但**平台根本不写告警规则文件**
//     （规则由 ConfigMap / 配置仓库管，改动走 PR —— 与「改回退链请走 PR」同一口径）。
//     没有写入口就谈不上"一键落地"，点了只会得到 400。
//
// 只有 EffectConfig（playbook / 规则映射 / 分支条件）真有三条落地路径
// （见 core.applySuggestion）。**这份判据只有这一处**：散成两处的话，
// 一边放行一边没有出口，症状是"页面上按钮亮着，点下去报错"。
func AutoAppliable(kind Kind, action Action) bool {
	return EffectOf(kind, action) == EffectConfig
}

// AdoptionFor 判一条建议的采纳方式。**判据只有这一处。**
//
// 四条规则（PRD §六.5），顺序不能换：
//  1. 落在禁区（合并 / 拆分 / 抑制 / 因果边）→ 永不自动，**与一致率无关**。
//     先判它是因为一致率再高也不能把这个禁区打开 —— 若把一致率判在前面，
//     一个"合并建议 100% 被采纳"的系统会给合并建议开一键采纳，
//     而 PRD 的原话是"误并极难发现，自动化的收益远小于风险"。
//  2. 没有服务端落地出口（EffectRouting）→ 同样永不自动。
//     PRD §六.5 阶段二的原话限定"且是**配置类**建议（映射/分支初稿）"，
//     调阈值/改通知不在其中；而技术上它们也确实没有写入路径。
//  3. 样本不足 → 影子。没跑够 4 周就谈不上一致率。
//  4. 一致率不足 → 影子。
//
// 都过了才是一键采纳。**零值（Agreement{}）落到影子**，即默认不放行。
func AdoptionFor(kind Kind, action Action, a Agreement) Adoption {
	switch EffectOf(kind, action) {
	case EffectMerge, EffectSilence, EffectTree:
		return AdoptionNever
	}
	if !AutoAppliable(kind, action) {
		// 不是禁区，但也没有落地出口 —— 结论同样是"只能人工照做"，
		// 只是理由不同（AdoptionNote 按 effect 分开说）。
		return AdoptionNever
	}
	if !a.Enough() {
		return AdoptionShadow
	}
	if a.Rate < OneClickAgreement {
		return AdoptionShadow
	}
	return AdoptionOneClick
}

// Decision 一条**已处置**（accepted / rejected）的建议，算一致率的最小输入。
//
// 刻意不带 payload：一致率只关心"这一类的建议，人采纳了多少"，
// 带 payload 会让调用方以为口径与内容有关 —— 那会引出"payload 写得好的
// 建议算不算更可信"这类没有答案的问题。
type Decision struct {
	Kind   Kind
	Action Action
	// Accepted 人是否采纳。rejected 时 false。
	Accepted bool
}

// AgreementOf 算**某一类落地影响**的一致率。
//
// 按 Effect 而不是按 Kind 分组，理由见 Effect 的注释：
// 同一个 KindVerdictAction 下，"调阈值"（可一键）与"加静默"（永不自动）
// 必须分开统计，混在一起会把前者拖到后者那一档，或者反过来。
//
// 两条口径，各防一种失真：
//   - 分母只算**已处置**的（accepted + rejected）。把 pending 也算进去的话，
//     一批没人看的建议会把一致率稀释到接近 0，反映的是"人没看"而不是"模型不准"。
//   - **无样本时 Decided = 0**，由调用方显示「暂无标记」。
//     这里刻意不返回 1.0/0.0 这种"看起来像结论"的数：本项目在 US-702
//     已经定过这条口径（无标记显示「暂无标记」而不是 0%/100%）。
func AgreementOf(effect Effect, rows []Decision) Agreement {
	a := Agreement{}
	for _, r := range rows {
		if EffectOf(r.Kind, r.Action) != effect {
			continue
		}
		a.Decided++
		if r.Accepted {
			a.Accepted++
		}
	}
	if a.Decided > 0 {
		a.Rate = float64(a.Accepted) / float64(a.Decided)
	}
	return a
}

// Payload 建议的机器可读内容。一键采纳直接消费它。
//
// 用 map 而不是 any：落库是 jsonb，读出是 map，中间不该有第三份表示。
type Payload map[string]any

// ValidatePayload 校验一条建议的 payload 是否**能被落地**。
//
// 没有这条判据的话，"模型返回了一个字段不全的建议"会在两处静默失效：
// 入库时不报（jsonb 什么都不挑），采纳时也不报（只是写了个空值进去）——
// 页面上那条建议看起来完全正常，点采纳得到 200，而目标表什么也没变。
// 所以校验必须发生在**生成入库时**。
func ValidatePayload(kind Kind, action Action, p Payload) error {
	switch kind {
	case KindPlaybookDraft:
		// US-801 的初稿要能直接喂给 rca.ValidatePlaybook。
		return requireFields(kind, p, "name", "body")

	case KindRuleMapping:
		// US-802 的出口是 faulttree.UpsertRule(pattern, class, notify)。
		if err := requireFields(kind, p, "pattern", "class", "notify"); err != nil {
			return err
		}
		// notify 的值域必须在这里就拦住：写错的话 UpsertRule 的 CHECK 会拒，
		// 而拒绝发生在"采纳"那一刻 —— 用户点了按钮才报错。
		//
		// ⚠️ 只有 ticket / evidence 两个值。`page` 已在迁移 0039 删除
		// （它与 ticket 在建单层行为完全一样），DB 的 CHECK 也只认这两个。
		// 这里若放行 page，模型给 page 的建议会入库、采纳时被静默回落成
		// evidence —— 页面上写着 page、实际得到 evidence，且没有任何报错。
		n := str(p, "notify")
		if n != "ticket" && n != "evidence" {
			return fmt.Errorf("notify 只能是 ticket/evidence，实际 %q（注：page 已于迁移 0039 删除）", n)
		}
		return nil

	case KindBranchCondition:
		// US-803 的出口是 faulttree.UpsertBranch。
		return requireFields(kind, p, "fault_class", "conditions")

	case KindEdgeMining:
		// US-807 的出口是 faulttree.UpsertEdge(from, to)。
		return requireFields(kind, p, "from", "to")

	case KindVerdictAction:
		// US-805：必须有可执行的动作，且动作要在值域内。
		if err := requireFields(kind, p, "action"); err != nil {
			return err
		}
		switch Action(str(p, "action")) {
		case ActionTuneThreshold, ActionAddSilence, ActionChangeNotify:
			return nil
		}
		return fmt.Errorf("verdict_action 的 action 只能是 %s/%s/%s，实际 %q",
			ActionTuneThreshold, ActionAddSilence, ActionChangeNotify, str(p, "action"))

	case KindDisambiguation, KindFalsePositive, KindCrossIncidentMerge:
		// 这三类**没有机器可落地的出口**（PRD 原文：人工确认 / 结合人工判断）。
		// 它们的 payload 只用来在页面上渲染依据，所以只要求非空 ——
		// 要求具体字段会逼着生成侧编造字段。
		if len(p) == 0 {
			return fmt.Errorf("%s 建议的 payload 不能为空（页面要渲染它的依据）", kind)
		}
		return nil
	}
	return fmt.Errorf("未知的建议类型 %q", kind)
}

// ActionOf 从 payload 里取落地动作（只在 verdict_action 上有值）。
//
// 单独抽出来是因为**生成侧与采纳侧必须用同一处取值**：
// 生成侧按 payload["action"] 判过一次 effect，采纳侧若另取一个字段，
// 就会出现"生成时说是改通知（安全）、采纳时按别的字段判成加静默"。
func ActionOf(kind Kind, p Payload) Action {
	if kind != KindVerdictAction {
		return ""
	}
	return Action(str(p, "action"))
}

// Target 建议要改的东西的标识，同时用于同目标去重（迁移 0054 的部分唯一索引）。
//
// 取值按 kind：类别 id / 规则 pattern / 工单 id / 边 "from>to"。
// 由 payload 派生而不是让生成侧另填一份 —— 两份必然漂移，
// 漂移的表现是"同一个类别堆了十条建议，本该被取代的没被取代"。
func Target(kind Kind, p Payload) string {
	switch kind {
	case KindPlaybookDraft:
		// 手册按名字唯一（rca_playbook.name 是 UNIQUE）。
		return str(p, "name")
	case KindRuleMapping:
		return str(p, "pattern")
	case KindBranchCondition:
		return str(p, "fault_class")
	case KindEdgeMining:
		return str(p, "from") + ">" + str(p, "to")
	case KindVerdictAction:
		// 同一张单的同一种动作只该有一条 pending。
		// 用 ticket_id + action 而不是只用 action：否则「给 A 单调阈值」的
		// 建议会被「给 B 单调阈值」的建议取代掉（目标明明不同）。
		tid := str(p, "ticket_id")
		return tid + ":" + str(p, "action")
	case KindDisambiguation, KindCrossIncidentMerge:
		// 消歧是单内的（一张单的多个候选），跨单合并是以某张单为起点。
		return str(p, "ticket_id")
	case KindFalsePositive:
		return str(p, "rule_name")
	}
	return ""
}

// requireFields 逐个检查必填字段非空。
//
// 只检查"存在且是**非空字符串**"：数字与布尔用 0/false 是合法值，
// 用统一的是否为零值判据会把它们误判成缺失。
func requireFields(kind Kind, p Payload, fields ...string) error {
	missing := make([]string, 0, len(fields))
	for _, f := range fields {
		v, ok := p[f]
		if !ok {
			missing = append(missing, f)
			continue
		}
		if s, isStr := v.(string); isStr && strings.TrimSpace(s) == "" {
			missing = append(missing, f)
		}
	}
	if len(missing) == 0 {
		return nil
	}
	// 长文案拆成两段拼接：Go 的自动分号插入会在行尾字面量处断句，
	// 所以 `+` 必须写在第一段的行尾，不能放到下一行开头。
	const tail = "（缺了它采纳时会写进一个空值，而页面看起来一切正常）"
	return fmt.Errorf("%s 建议的 payload 缺必填字段 %s%s",
		kind, strings.Join(missing, "、"), tail)
}

// str 取字符串字段（非字符串返回空串）。
func str(p Payload, k string) string {
	if s, ok := p[k].(string); ok {
		return strings.TrimSpace(s)
	}
	return ""
}

// MarshalPayload / UnmarshalPayload 是 jsonb 进出的唯一通道。
//
// 走这两个函数而不是各处 json.Marshal：map 的键顺序在 JSON 里是稳定的
// （encoding/json 会排序），但**直接写 sql 参数时若传 map 而不是 []byte，
// pgx 会按自己的规则编码**，两份编码在极端情况下不一致（本项目不赌这个）。
func MarshalPayload(p Payload) ([]byte, error) {
	if p == nil {
		p = Payload{}
	}
	return json.Marshal(p)
}

// UnmarshalPayload 解码 jsonb。空输入返回空 Payload（不是 nil）——
// 上层会直接往它里面读字段，nil map 读出来是一样的，但写会 panic。
func UnmarshalPayload(b []byte) (Payload, error) {
	p := Payload{}
	if len(b) == 0 {
		return p, nil
	}
	if err := json.Unmarshal(b, &p); err != nil {
		return p, err
	}
	return p, nil
}

// KindLabel 中文名，给页面用。
//
// 放在这里而不是前端：前端写一份、后端写一份的话，加一类建议时
// 页面会显示出英文枚举值（`cross_incident_merge`），而它看起来像"没翻译"，
// 实际是清单没同步。
func KindLabel(k Kind) string {
	switch k {
	case KindPlaybookDraft:
		return "排查手册初稿"
	case KindRuleMapping:
		return "规则映射建议"
	case KindBranchCondition:
		return "分支条件建议"
	case KindDisambiguation:
		return "多候选消歧"
	case KindVerdictAction:
		return "结论处置建议"
	case KindFalsePositive:
		return "误报识别"
	case KindEdgeMining:
		return "因果边挖掘"
	case KindCrossIncidentMerge:
		return "跨单合并建议"
	}
	return string(k)
}

// AdoptionNote 采纳方式的说明，给页面显示。
//
// 每一种都要说清**为什么**，否则运维看到"这条没有采纳按钮"会当成权限问题。
func AdoptionNote(a Adoption, effect Effect) string {
	switch a {
	case AdoptionNever:
		switch effect {
		case EffectMerge:
			return "涉及合并/拆分判据 —— 误并极难发现，自动化收益远小于风险（PRD §六.5），只能人工照做"
		case EffectSilence:
			return "涉及抑制 —— 压掉告警后「本该响的没响」很难被发现，只能人工照做"
		case EffectTree:
			return "涉及因果边 —— 它同时是合并判定、角色降级、抑制边的输入，只能人工照做"
		case EffectRouting:
			// 这一档**不是**纪律禁区，拒绝的理由是"平台没有写入口"——
			// 说成"没权限"会让人去找管理员要一个不存在的权限。
			return "平台不写告警规则文件（规则由配置仓库管理、改动走 PR），没有一键落地的出口 —— 请按建议手工改规则"
		}
		return "按纪律不允许自动采纳，只能人工照做"
	case AdoptionShadow:
		return fmt.Sprintf("影子模式：只入库展示，不改行为。一致率需达 %.0f%% 且样本 ≥ %d 条才进入「一键采纳」",
			OneClickAgreement*100, MinSamples)
	case AdoptionOneClick:
		return "已过一致率与样本门：可一键采纳（仍是人工点击，只是省打字）"
	}
	return ""
}

// SortedKinds 按中文名排序的类型清单（页面分组用）。
// 单独一个函数是为了让"页面展示顺序"与"存储顺序"解耦。
func SortedKinds() []Kind {
	out := AllKinds()
	sort.SliceStable(out, func(i, j int) bool {
		return KindLabel(out[i]) < KindLabel(out[j])
	})
	return out
}
